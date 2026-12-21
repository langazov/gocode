package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/langazov/gocode-go/internal/llm"
)

const signedThinkingStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Compare both."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQBCg"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"b3BhcXVl"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Done."}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`

// The signature arrives in its own delta, and a redacted block arrives whole.
// Both have to come out of the stream, or the blocks cannot be sent back.
func TestStreamCarriesThinkingSignatures(t *testing.T) {
	client := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(signedThinkingStream))
	})
	var ends []llm.StreamEvent
	err := client.Stream(context.Background(), llm.Request{
		ProviderID: "anthropic", ModelID: "m",
		Messages: []llm.Message{llm.UserText("msg_sig", "hi")},
	}, func(event llm.StreamEvent) {
		if event.Type == llm.EventReasoningEnd {
			ends = append(ends, event)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ends) != 2 {
		t.Fatalf("expected 2 reasoning-end events, got %d", len(ends))
	}
	if ends[0].Signature != "EqQBCg" || ends[0].Redacted != "" {
		t.Errorf("thinking block end = %+v", ends[0])
	}
	if ends[1].Redacted != "b3BhcXVl" || ends[1].Signature != "" {
		t.Errorf("redacted block end = %+v", ends[1])
	}
}

func assistantBlocks(t *testing.T, request llm.Request) []map[string]any {
	t.Helper()
	converted, err := convertRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range converted.Messages {
		if message.Role != "assistant" {
			continue
		}
		encoded, err := json.Marshal(message.Content)
		if err != nil {
			t.Fatal(err)
		}
		var blocks []map[string]any
		if err := json.Unmarshal(encoded, &blocks); err != nil {
			t.Fatal(err)
		}
		return blocks
	}
	t.Fatal("no assistant message in the converted request")
	return nil
}

func thinkingHistory(providerID string) llm.Request {
	return llm.Request{
		ProviderID: providerID,
		ModelID:    "m",
		Messages: []llm.Message{
			llm.UserText("msg_u", "go"),
			{ID: "msg_a", Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Type: llm.PartReasoning, Text: "signed thought", Signature: "sig-a"},
				{Type: llm.PartReasoning, Redacted: "blob"},
				{Type: llm.PartReasoning, Text: "", Signature: "sig-empty"},
				{Type: llm.PartReasoning, Text: "unsigned thought"},
				{Type: llm.PartText, Text: "answer"},
			}},
			llm.UserText("msg_u2", "more"),
		},
	}
}

// A block goes back exactly as it came, or not at all.
func TestThinkingBlocksAreSentBackWhole(t *testing.T) {
	blocks := assistantBlocks(t, thinkingHistory("anthropic"))
	if len(blocks) != 4 {
		t.Fatalf("expected 4 blocks (the unsigned one dropped), got %d: %v", len(blocks), blocks)
	}
	if blocks[0]["type"] != "thinking" || blocks[0]["thinking"] != "signed thought" || blocks[0]["signature"] != "sig-a" {
		t.Errorf("signed block = %v", blocks[0])
	}
	if blocks[1]["type"] != "redacted_thinking" || blocks[1]["data"] != "blob" {
		t.Errorf("redacted block = %v", blocks[1])
	}
	// Empty text, still signed: the "thinking" key has to be present.
	if thinking, ok := blocks[2]["thinking"]; !ok || thinking != "" || blocks[2]["signature"] != "sig-empty" {
		t.Errorf("empty signed block = %v", blocks[2])
	}
	if blocks[3]["type"] != "text" {
		t.Errorf("last block = %v", blocks[3])
	}
}

// Services that only borrow the wire format get their unsigned thinking back,
// as before.
func TestUnsignedThinkingIsKeptForCompatibleProviders(t *testing.T) {
	blocks := assistantBlocks(t, thinkingHistory("some-compatible-host"))
	found := false
	for _, block := range blocks {
		if block["type"] == "thinking" && block["thinking"] == "unsigned thought" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the unsigned block was dropped: %v", blocks)
	}
}

const prefixMismatchBody = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: thinking block is bound to a different conversation"}}`

// recordingServer answers the first request with the prefix-mismatch 400 and
// every later one with a normal stream, keeping the bodies it was sent.
func recordingServer(t *testing.T) (*Client, func() []map[string]any, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	var betas []string
	client := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		mu.Lock()
		bodies = append(bodies, body)
		betas = append(betas, r.Header.Get("anthropic-beta"))
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(prefixMismatchBody))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(signedThinkingStream))
	})
	return client, func() []map[string]any {
			mu.Lock()
			defer mu.Unlock()
			return append([]map[string]any(nil), bodies...)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), betas...)
		}
}

func countThinking(body map[string]any) int {
	count := 0
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		content, _ := message["content"].([]any)
		for _, rawBlock := range content {
			block, _ := rawBlock.(map[string]any)
			if kind, _ := block["type"].(string); strings.Contains(kind, "thinking") {
				count++
			}
		}
	}
	return count
}

// With thinking on, a conversation whose stored thinking no longer matches
// its prefix is recovered by asking the API to drop the stale blocks — and
// keeps asking, since they stay in the history.
func TestPrefixMismatchIsRecoveredWithDropBlock(t *testing.T) {
	client, bodies, betas := recordingServer(t)
	request := thinkingHistory("anthropic")
	request.Messages[0].ID = "msg_conv_drop"
	request.Reasoning = map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 2048}}

	for i := 0; i < 2; i++ {
		if err := client.Stream(context.Background(), request, func(llm.StreamEvent) {}); err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
	}
	sent := bodies()
	if len(sent) != 3 {
		t.Fatalf("expected the refused request, its retry, and one more; got %d requests", len(sent))
	}
	binding := func(body map[string]any) any {
		thinking, _ := body["thinking"].(map[string]any)
		blockBinding, _ := thinking["block_binding"].(map[string]any)
		return blockBinding["prefix_mismatch_behavior"]
	}
	if binding(sent[0]) != nil {
		t.Error("the setting must not be sent until a conversation needs it")
	}
	for i := 1; i < 3; i++ {
		if binding(sent[i]) != "drop_block" {
			t.Errorf("request %d did not ask to drop stale blocks: %v", i, sent[i]["thinking"])
		}
		if !strings.Contains(betas()[i], bindingControlsBeta) {
			t.Errorf("request %d is missing the beta header: %q", i, betas()[i])
		}
	}
}

// With thinking off the setting is itself an error, so the blocks are removed.
func TestPrefixMismatchWithoutThinkingStripsTheBlocks(t *testing.T) {
	client, bodies, _ := recordingServer(t)
	request := thinkingHistory("anthropic")
	request.Messages[0].ID = "msg_conv_strip"
	if err := client.Stream(context.Background(), request, func(llm.StreamEvent) {}); err != nil {
		t.Fatal(err)
	}
	sent := bodies()
	if len(sent) != 2 {
		t.Fatalf("expected one retry, got %d requests", len(sent))
	}
	if countThinking(sent[0]) == 0 {
		t.Fatal("the first request should have carried the thinking blocks")
	}
	if countThinking(sent[1]) != 0 {
		t.Errorf("the retry still carries %d thinking blocks", countThinking(sent[1]))
	}
	if _, has := sent[1]["thinking"]; has {
		t.Error("thinking must stay off on the retry")
	}
}

// Any other 400 is the request's real answer and is not retried.
func TestOtherBadRequestsAreNotRetried(t *testing.T) {
	calls := 0
	client := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: must be positive"}}`))
	})
	err := client.Stream(context.Background(), thinkingHistory("anthropic"), func(llm.StreamEvent) {})
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}
