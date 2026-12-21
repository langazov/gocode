package session

import (
	"encoding/json"
)

// doomLoopThreshold is how many identical tool calls in a row it takes before
// the next one stops to ask. Matches DOOM_LOOP_THRESHOLD in
// packages/opencode/src/session/processor.ts.
const doomLoopThreshold = 3

// A model that is stuck tends to be stuck in one place: it makes a call, does
// not like or does not understand the result, and makes the same call again.
// Nothing in the loop notices, because each step is individually fine, and
// with no step limit set the turn runs until the context or the budget gives
// out.
//
// The guard is the upstream one — the doom_loop permission, asked when a call
// repeats the previous ones exactly — with one difference. Upstream compares
// against the parts of the *current* assistant message only, so it catches
// three identical calls made in one step and misses the usual shape, one call
// per step. Here the comparison runs across steps, back to the newest user
// message.

// toolCallSignature identifies a call by its tool and exact input.
// encoding/json writes map keys in sorted order, so equal inputs encode
// equally.
func toolCallSignature(name string, input map[string]any) string {
	encoded, err := json.Marshal(input)
	if err != nil {
		return name + "\x00?"
	}
	return name + "\x00" + string(encoded)
}

// trailingToolCalls returns the signatures of the tool calls the history ends
// with, oldest first: every call since the newest message that is not an
// assistant step. Anything the user (or a steer, or a compaction) said in
// between is new information, and a call repeated after it is not a loop.
func trailingToolCalls(history []StoredMessage) []string {
	start := len(history)
	for start > 0 && history[start-1].Type == TypeAssistant {
		start--
	}
	var calls []string
	for _, message := range history[start:] {
		assistant, err := DecodeAssistant(message.Data)
		if err != nil {
			continue
		}
		for _, part := range assistant.Content {
			if part.Type != "tool" || part.State == nil {
				continue
			}
			calls = append(calls, toolCallSignature(part.Name, part.State.Input))
		}
	}
	return calls
}

// repeatsRecentCalls reports whether a call with this signature would be the
// doomLoopThreshold-th identical call in a row.
func repeatsRecentCalls(recent []string, signature string) bool {
	need := doomLoopThreshold - 1
	if len(recent) < need {
		return false
	}
	for _, previous := range recent[len(recent)-need:] {
		if previous != signature {
			return false
		}
	}
	return true
}
