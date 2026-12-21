package session

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/global"
	"github.com/langazov/gocode-go/internal/llm"
)

// DefaultToolConcurrency bounds how many tool calls one turn runs at once.
//
// The TypeScript runtime's FiberSet is unbounded, which is safe on a single
// JS thread. Here each dispatch is a real goroutine that may fork a process,
// so the fan-out is capped.
const DefaultToolConcurrency = 8

// maxPersistedToolOutputBytes is the runner's last-resort cap on a tool
// result before it reaches the bus. Builtins cap themselves (bash at 512 KiB,
// MCP in the adapter at the same figure), but the runner is the one place
// every result passes through regardless of origin — an ACP client terminal,
// a plugin's tool.execute.after hook that grows the output, anything added
// later. What crosses this line is persisted into the event and
// session_message rows, replayed to the model on every subsequent turn, and
// re-rendered on every interface repaint, so an unbounded result is a
// database row and a request body that never stops growing. The figure
// matches the shell tool's own cap: roomy for a real result, small enough
// that no single tool can dominate a session.
const maxPersistedToolOutputBytes = 512 * 1024

// capPersistedOutput truncates a settled tool result to
// maxPersistedToolOutputBytes, cutting on a rune boundary so a multi-byte
// character is never split, and marking the cut so both the model and the
// interface can tell a clipped result from a complete one.
func capPersistedOutput(output string) string {
	if len(output) <= maxPersistedToolOutputBytes {
		return output
	}
	cut := maxPersistedToolOutputBytes
	for cut > 0 && !utf8.RuneStart(output[cut]) {
		cut--
	}
	return output[:cut] + "\n(output truncated at 512 KiB)"
}

// settlement is one finished tool call, handed from a worker goroutine back to
// the turn goroutine. It is the only thing workers ever produce: they never
// publish events or touch the database themselves.
type settlement struct {
	call    llm.ToolCall
	seq     int // stream order of the originating tool call
	output  string
	err     error
	started int64
	ended   int64
}

// toolRequest is the immutable context a worker needs to run one call.
type toolRequest struct {
	call               llm.ToolCall
	seq                int
	sessionID          string
	assistantMessageID string
	agentID            string
	// doomLoop marks a call identical to the ones just before it. See
	// doomloop.go.
	doomLoop bool
}

func (r *Runner) toolConcurrency() int {
	if r.ToolConcurrency > 0 {
		return r.ToolConcurrency
	}
	return DefaultToolConcurrency
}

// settleTool runs exactly one tool call on its own goroutine and reports the
// outcome over out. It always sends exactly one settlement, including on
// cancellation, so the turn loop's inflight count always drains — unless the
// turn has already stopped reading (done closed, after an abandoned turn), in
// which case the settlement is dropped rather than blocking forever;
// failInterruptedTools records it on the next drain.
func (r *Runner) settleTool(ctx context.Context, sem chan struct{}, done <-chan struct{}, req toolRequest, out chan<- settlement) {
	started := nowMillis()
	send := func(s settlement) {
		select {
		case out <- s:
		case <-done:
		}
	}
	// Wait for a slot. A cancelled turn settles immediately rather than
	// queueing behind tools that will themselves be cancelled.
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		send(settlement{call: req.call, seq: req.seq, err: ctx.Err(), started: started, ended: nowMillis()})
		return
	}
	defer func() { <-sem }()

	output, err := r.executeToolRecovered(ctx, req)
	send(settlement{
		call:    req.call,
		seq:     req.seq,
		output:  output,
		err:     err,
		started: started,
		ended:   nowMillis(),
	})
}

// publishSettlement writes one settled tool call to the bus. Called only from
// the turn goroutine, so publishes stay serialized and ordered.
func (r *Runner) publishSettlement(ctx context.Context, sessionID, assistantMessageID string, settled settlement) error {
	provider := map[string]any{"executed": settled.call.ProviderExecuted}
	if settled.err != nil {
		// The error text is persisted and replayed exactly like a result, and
		// it comes from foreign code — an MCP server's failure message can be
		// a whole stack dump. Same cap, same treatment.
		errText := capPersistedOutput(settled.err.Error())
		_, err := r.Bus.Publish(ctx, ToolFailed, map[string]any{
			"sessionID":          sessionID,
			"timestamp":          nowMillis(),
			"assistantMessageID": assistantMessageID,
			"callID":             settled.call.ID,
			"error":              map[string]any{"type": "unknown", "message": errText},
			"provider":           provider,
		}, event.PublishOptions{})
		return err
	}
	_, err := r.Bus.Publish(ctx, ToolSuccess, map[string]any{
		"sessionID":          sessionID,
		"timestamp":          nowMillis(),
		"assistantMessageID": assistantMessageID,
		"callID":             settled.call.ID,
		"output":             capPersistedOutput(settled.output),
		"provider":           provider,
	}, event.PublishOptions{})
	return err
}

// drainDeadline bounds how long an interrupted turn waits for in-flight tools
// to report back before it gives up and lets failInterruptedTools settle the
// leftovers on the next drain. Mirrors the TypeScript processor's 250ms grace
// (packages/opencode/src/session/processor.ts). Enforced by the turn loop's
// abandon watcher in runTurnAttempt: without it, a tool that never consults
// its context (a wedged MCP server, an orphan no kill can reach) held the turn
// — and with it the coordinator entry, and with it the interface's spinner —
// open forever.
const drainDeadline = 250 * time.Millisecond

// executeToolRecovered runs one tool call and turns a panic into the call's
// error. Tools run model-supplied arguments through builtin, MCP and plugin
// code; a panic there settles as a failed tool call the model can read and
// react to, rather than ending the process.
func (r *Runner) executeToolRecovered(ctx context.Context, req toolRequest) (output string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			output, err = "", global.PanicError("tool "+req.call.Name, rec)
		}
	}()
	return r.executeTool(ctx, req.sessionID, req.assistantMessageID, req.agentID, req.call, req.doomLoop)
}
