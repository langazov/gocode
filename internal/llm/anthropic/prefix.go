package anthropic

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/langazov/gocode-go/internal/llm"
)

// Thinking blocks and the conversation around them.
//
// A thinking block is signed, and on the models with preserved thinking the
// signature also records what came before the block: the system prompt, the
// tool definitions, and every earlier message. Send the block back after any
// of those changed and the API answers 400, "thinking block is bound to a
// different conversation". (platform.claude.com/docs, "Prefix checks on
// thinking blocks".)
//
// This agent keeps its requests append-only where it can — see
// session.PromptContext — but not everywhere: a compaction or a prune rewrites
// earlier turns, plan mode's reminder moves between user messages, an MCP
// server connecting mid-session adds tools, a memory changes the system
// prompt. Each of those is deliberate, and each would otherwise end the
// conversation: the stale blocks stay in the history, so the same request
// fails forever.
//
// The recovery is the documented one. With thinking on, the request is re-sent
// asking the API to drop the blocks that no longer match
// (thinking.block_binding.prefix_mismatch_behavior = "drop_block"); with
// thinking off that setting is itself an error, so the blocks are removed
// here instead. A conversation that needed it once needs it on every later
// request — the stale blocks are still there — so it is remembered.

// bindingControlsBeta enables thinking.block_binding.
const bindingControlsBeta = "thinking-binding-controls-2026-08-01"

// mismatchedConversations remembers conversations whose stored thinking has
// failed the prefix check, keyed by their first message's ID. Process-wide:
// message IDs are unique, and a client value may be rebuilt between turns.
var mismatchedConversations = struct {
	sync.Mutex
	keys map[string]struct{}
}{keys: map[string]struct{}{}}

// maxMismatchedConversations bounds that set. Forgetting an entry costs one
// refused request and a retry, so it is simply cleared when full.
const maxMismatchedConversations = 512

// conversationKey identifies the conversation a request belongs to.
func conversationKey(request llm.Request) string {
	for _, message := range request.Messages {
		if message.ID != "" {
			return message.ID
		}
	}
	return ""
}

func (c *Client) mismatched(key string) bool {
	if key == "" {
		return false
	}
	mismatchedConversations.Lock()
	defer mismatchedConversations.Unlock()
	_, ok := mismatchedConversations.keys[key]
	return ok
}

func (c *Client) noteMismatch(key string) {
	if key == "" {
		return
	}
	mismatchedConversations.Lock()
	defer mismatchedConversations.Unlock()
	if len(mismatchedConversations.keys) >= maxMismatchedConversations {
		mismatchedConversations.keys = map[string]struct{}{}
	}
	mismatchedConversations.keys[key] = struct{}{}
}

// isPrefixMismatch reports the 400 a stale thinking block earns.
func isPrefixMismatch(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.Message), "bound to a different conversation")
}

// dropInvalidThinking rewrites a request so stale thinking no longer fails it.
func dropInvalidThinking(req *Request) {
	if req.Thinking != nil {
		thinking := *req.Thinking
		thinking.BlockBinding = &BlockBinding{PrefixMismatchBehavior: "drop_block"}
		req.Thinking = &thinking
		return
	}
	messages := make([]Message, 0, len(req.Messages))
	for _, message := range req.Messages {
		if message.Role != "assistant" {
			messages = append(messages, message)
			continue
		}
		blocks := make([]ContentBlock, 0, len(message.Content))
		for _, block := range message.Content {
			if block.Type == "thinking" || block.Type == "redacted_thinking" {
				continue
			}
			blocks = append(blocks, block)
		}
		if len(blocks) == 0 {
			continue
		}
		message.Content = blocks
		messages = append(messages, message)
	}
	req.Messages = messages
}

// signsThinking reports whether the provider behind this client signs its
// thinking blocks, and so rejects one sent back without a signature. Anthropic
// does, on its own API and through the cloud platforms. Other services that
// speak this wire format are left as they were: several return thinking with
// no signature and expect it back that way.
func signsThinking(providerID string) bool {
	id := strings.ToLower(providerID)
	return id == "" || strings.Contains(id, "anthropic") || strings.Contains(id, "bedrock") || strings.Contains(id, "vertex")
}

// MarshalJSON keeps the "thinking" key on a thinking block whose text is
// empty. The API returns such blocks — signed, complete, and with nothing to
// show — and wants them back whole; omitempty would send a block with no
// thinking field at all.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	type plain ContentBlock
	if b.Type != "thinking" || b.Thinking != "" {
		return json.Marshal(plain(b))
	}
	return json.Marshal(struct {
		plain
		Thinking string `json:"thinking"`
	}{plain: plain(b)})
}
