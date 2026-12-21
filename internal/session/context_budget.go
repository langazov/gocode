package session

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/llm"
)

// PrunedToolOutput stands in for a tool result that was cleared from the
// model's view. Same wording as upstream's toModelMessage.
const PrunedToolOutput = "[Old tool result content cleared]"

// imageTokenEstimate is what one attached image is assumed to cost. Its
// base64 payload says nothing about that: a 1 MB screenshot is a megabyte of
// text in the row and somewhere around a thousand tokens to the model.
const imageTokenEstimate = 1500

// Pruning thresholds, from packages/opencode/src/session/compaction.ts
// (PRUNE_PROTECT, PRUNE_MINIMUM): the newest 40k tokens of tool output are
// never touched, and a prune that would free less than 20k is not worth the
// cache miss it causes.
const (
	pruneProtectTokens = 40_000
	pruneMinimumTokens = 20_000
)

// pruneProtectedTools are never cleared: a loaded skill is instructions, not a
// result, and the model is still following it.
var pruneProtectedTools = map[string]bool{"skill": true}

// estimateRequestTokens sizes the next request for the compaction check.
//
// The best number available is the one the provider reported: the last
// settled step's usage is an exact count of everything up to it — system
// prompt, tool schemas, the whole history — in the model's own tokenizer.
// Only what was added since has to be guessed. The previous estimate guessed
// all of it, as stored-JSON bytes over four, which is wrong in both
// directions: it counts an image's base64 as text (compacting sessions that
// had plenty of room) and undercounts dense code and non-Latin text (letting
// others overflow before the check fired).
func estimateRequestTokens(history []StoredMessage, system []string, tools []llm.ToolDefinition) int {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Type != TypeAssistant {
			continue
		}
		assistant, err := DecodeAssistant(history[i].Data)
		if err != nil || assistant.Tokens == nil {
			// A step that failed or was interrupted reported no usage; the
			// one before it still did.
			continue
		}
		measured := assistant.Tokens.Input + assistant.Tokens.Cache.Read + assistant.Tokens.Cache.Write +
			assistant.Tokens.Output + assistant.Tokens.Reasoning
		if measured <= 0 {
			continue
		}
		total := measured
		// The step's own tool results arrived after its usage was counted.
		for _, part := range assistant.Content {
			total += toolResultTokens(part)
		}
		for _, later := range history[i+1:] {
			total += messageTokens(later)
		}
		// Outputs cleared since that measurement are no longer sent.
		if measuredAt := assistant.Time.Completed; measuredAt > 0 {
			for _, earlier := range history[:i] {
				if earlier.Type != TypeAssistant || !bytes.Contains(earlier.Data, []byte(`"pruned"`)) {
					continue
				}
				decoded, err := DecodeAssistant(earlier.Data)
				if err != nil {
					continue
				}
				for _, part := range decoded.Content {
					if part.Time != nil && part.Time.Pruned >= measuredAt && part.State != nil {
						total -= estimateTokenBytes(len(part.State.Output))
					}
				}
			}
		}
		if total < 0 {
			total = 0
		}
		return total
	}

	// No usage on record (a first step, or a provider that reports none):
	// estimate everything.
	total := 0
	for _, message := range history {
		total += messageTokens(message)
	}
	for _, block := range system {
		total += estimateTokens(block)
	}
	if len(tools) > 0 {
		if encoded, err := json.Marshal(tools); err == nil {
			total += estimateTokenBytes(len(encoded))
		}
	}
	return total
}

// messageTokens estimates one stored message as the model will see it: its
// JSON over four, corrected for the two cases where the row and the request
// differ widely.
func messageTokens(message StoredMessage) int {
	total := estimateTokenBytes(len(message.Data))
	switch message.Type {
	case TypeUser:
		if !bytes.Contains(message.Data, []byte(`"files"`)) {
			return total
		}
		var user UserMessage
		if err := json.Unmarshal(message.Data, &user); err != nil {
			return total
		}
		for _, file := range user.Files {
			total -= estimateTokenBytes(len(file.URI))
			total += imageTokenEstimate
		}
	case TypeAssistant:
		if !bytes.Contains(message.Data, []byte(`"pruned"`)) {
			return total
		}
		assistant, err := DecodeAssistant(message.Data)
		if err != nil {
			return total
		}
		for _, part := range assistant.Content {
			if part.Time != nil && part.Time.Pruned > 0 && part.State != nil {
				total -= estimateTokenBytes(len(part.State.Output))
			}
		}
	}
	if total < 0 {
		total = 0
	}
	return total
}

// toolResultTokens estimates what a tool part's result adds to a request.
func toolResultTokens(part AssistantContent) int {
	if part.Type != "tool" || part.State == nil {
		return 0
	}
	if part.Time != nil && part.Time.Pruned > 0 {
		return estimateTokens(PrunedToolOutput)
	}
	return estimateTokenBytes(len(part.State.Output) + len(part.State.Error))
}

// pruneToolOutputs clears tool outputs the conversation has moved past, and
// reports whether it cleared any.
//
// It is the cheap answer to a full context, tried before the expensive one. A
// long session's bulk is tool output — file contents, search results, build
// logs — and most of it stopped mattering a few steps after it arrived, while
// the model's own messages around it still carry the thread. Summarizing
// throws all of that away at once, at the cost of a model call; pruning keeps
// every message and drops only the stale payloads. Ports `prune` from
// packages/opencode/src/session/compaction.ts.
func (r *Runner) pruneToolOutputs(ctx context.Context, sessionID string, history []StoredMessage) (bool, error) {
	type target struct{ messageID, callID string }
	var targets []target
	seen := 0
	freed := 0
	turns := 0
scan:
	for i := len(history) - 1; i >= 0; i-- {
		message := history[i]
		switch message.Type {
		case TypeUser:
			turns++
			continue
		case TypeCompaction:
			break scan
		case TypeAssistant:
		default:
			continue
		}
		// The turn in progress and the one before it are left whole.
		if turns < 2 {
			continue
		}
		assistant, err := DecodeAssistant(message.Data)
		if err != nil {
			continue
		}
		for j := len(assistant.Content) - 1; j >= 0; j-- {
			part := assistant.Content[j]
			if part.Type != "tool" || part.State == nil || part.State.Status != ToolCompleted {
				continue
			}
			if pruneProtectedTools[part.Name] || part.ID == "" {
				continue
			}
			if part.Time != nil && part.Time.Pruned > 0 {
				// Everything older was handled by an earlier prune.
				break scan
			}
			size := estimateTokenBytes(len(part.State.Output))
			seen += size
			if seen > pruneProtectTokens {
				freed += size
				targets = append(targets, target{message.ID, part.ID})
			}
		}
	}
	if freed < pruneMinimumTokens {
		return false, nil
	}
	parts := make([]any, 0, len(targets))
	for _, t := range targets {
		parts = append(parts, map[string]any{"assistantMessageID": t.messageID, "callID": t.callID})
	}
	_, err := r.Bus.Publish(ctx, ToolsPruned, map[string]any{
		"sessionID": sessionID,
		"timestamp": nowMillis(),
		"parts":     parts,
	}, event.PublishOptions{})
	if err != nil {
		return false, err
	}
	return true, nil
}
