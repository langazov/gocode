package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// The process tier: plugins that are separate executables.
//
// This replaces the dynamic `import()` in packages/opencode/src/plugin/index.ts.
// TypeScript can pull an arbitrary module into its own process; a linked Go
// binary cannot, so an external plugin runs beside it and the two speak
// newline-delimited JSON-RPC 2.0 over the plugin's stdin/stdout.
//
// The protocol is deliberately small, because everything it carries has to
// survive being JSON:
//
//	host -> plugin  {"jsonrpc":"2.0","id":1,"method":"initialize",
//	                 "params":{"protocol":1,"input":{...},"options":{...}}}
//	plugin -> host  {"jsonrpc":"2.0","id":1,"result":{"id":"my-plugin",
//	                 "hooks":["chat.params"],"tools":[{...}]}}
//
//	host -> plugin  {"jsonrpc":"2.0","id":2,"method":"hook",
//	                 "params":{"name":"chat.params","input":{...},"output":{...}}}
//	plugin -> host  {"jsonrpc":"2.0","id":2,"result":{"output":{...}}}
//
//	host -> plugin  {"jsonrpc":"2.0","method":"event","params":{"event":{...}}}
//	plugin -> host  {"jsonrpc":"2.0","method":"log","params":{"message":"..."}}
//
// The handshake is what makes this efficient: the plugin declares up front
// which hooks it implements, so the host only pays a round trip for hooks that
// exist. A plugin that registers nothing costs one spawn and nothing else.
//
// The mutate-the-output contract survives the boundary intact. The host sends
// the current output alongside the input and installs whatever comes back, so
// a chain of hooks spanning both tiers threads the same value in load order.

// ProtocolVersion is the wire version the host speaks. A plugin that cannot
// speak it should fail the handshake rather than guess.
const ProtocolVersion = 1

// DefaultHandshakeTimeout bounds `initialize`. A plugin that cannot introduce
// itself promptly must not hold up boot.
const DefaultHandshakeTimeout = 10 * time.Second

// DefaultCallTimeout bounds a hook or tool call made with a context that has
// no deadline of its own. Without it a wedged plugin wedges the turn.
const DefaultCallTimeout = 30 * time.Second

// writeStallGrace is how much longer a request write may stay blocked after
// its call's deadline has passed before the plugin is declared wedged and
// killed. It exists so that a context cancelled in the same instant as a
// healthy write — the user interrupting a turn — does not cost a working
// plugin its life: a healthy plugin takes the bytes within microseconds.
const writeStallGrace = time.Second

// shutdownNotifyTimeout bounds the polite `shutdown` notification in Close. A
// plugin that is not reading cannot receive it, and Close must not wait on a
// courtesy.
const shutdownNotifyTimeout = 500 * time.Millisecond

// Circuit-breaker defaults for hook calls. A plugin that is alive but hung
// answers nothing, so every hook it registered waits out the full call
// timeout — thirty seconds per hook, several hooks per turn — and the agent
// appears frozen. After this many timeouts in a row its hooks are skipped for
// the cooldown instead; the first call after the cooldown probes it again,
// and a single further timeout suspends it again.
const (
	breakerThreshold       = 2
	DefaultBreakerCooldown = 60 * time.Second
)

// ErrSuspended is returned for a hook call skipped because the plugin's
// recent hook calls all timed out. [Trigger] does not report it: the timeout
// that tripped the breaker already was, and repeating it on every hook of
// every turn would bury the log.
var ErrSuspended = errors.New("plugin hooks are suspended after repeated timeouts")

// maxLoggedLine caps how much of one line of plugin output reaches the log.
const maxLoggedLine = 4096

// Process is a running plugin executable and the client half of the protocol.
type Process struct {
	spec string
	cmd  *exec.Cmd

	// writeMu serializes whole messages onto stdin. A write blocks for as
	// long as the plugin does not read, so nothing that must always make
	// progress — closing stdin, killing the process — may take this lock.
	writeMu sync.Mutex
	stdin   io.WriteCloser
	encoder *json.Encoder
	// stdinClosed is set before stdin is closed so a later write fails with a
	// clear error; closeStdin makes the close itself happen once.
	stdinClosed atomic.Bool
	closeStdin  sync.Once

	// reap runs cmd.Wait exactly once, whoever gets there first (Close, or a
	// kill after a stalled write); exited is closed when it returns.
	reap   sync.Once
	exited chan struct{}

	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	// closed is set once the reader has stopped, so a call made afterwards
	// fails immediately instead of blocking on a response that cannot arrive.
	closed bool
	// exitErr records why the reader stopped, to attribute a failed call.
	exitErr error

	done chan struct{}

	// hookTimeouts counts consecutive hook calls that timed out, and
	// suspendedUntil is when hook calls resume once the breaker has tripped.
	// Both are guarded by mu.
	hookTimeouts   int
	suspendedUntil time.Time
	// breakerCooldown overrides [DefaultBreakerCooldown]; tests shorten it.
	breakerCooldown time.Duration

	// CallTimeout overrides [DefaultCallTimeout].
	CallTimeout time.Duration

	// onLog receives the plugin's log notifications and its stderr.
	onLog func(message string)
}

// SpawnConfig describes an executable to launch as a plugin.
type SpawnConfig struct {
	// Command is the executable and its arguments.
	Command []string
	// Dir is the working directory; defaults to the session directory.
	Dir string
	// Env are extra environment variables, as KEY=VALUE.
	Env []string
	// CallTimeout is the per-call timeout from the plugin's manifest, used
	// as a fallback when the config options bag doesn't set "callTimeout".
	// Zero means fall back to DefaultCallTimeout.
	CallTimeout time.Duration
	// Stderr receives the plugin's diagnostic output. When nil it is
	// discarded — never the process's own stderr, which would land on top of
	// the TUI's alternate screen and corrupt the frame.
	Stderr io.Writer
}

// manifest is what a plugin returns from `initialize`.
type manifest struct {
	// ID is the plugin's own identifier, porting `PluginModule.id`.
	ID string `json:"id"`
	// Hooks names the trigger hooks the plugin implements.
	Hooks []string `json:"hooks"`
	// Tools are the tools it contributes.
	Tools []manifestTool `json:"tools"`
}

type manifestTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	Version string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

// Spawn launches a plugin executable, completes the handshake, and returns the
// hooks its manifest declares. The returned [Instance] owns the process: its
// closer shuts it down.
func Spawn(ctx context.Context, spec string, cfg SpawnConfig, in Input, opts Options, onLog func(string)) (*Instance, error) {
	process, declared, err := startProcess(ctx, spec, cfg, in, opts, onLog)
	if err != nil {
		return nil, err
	}
	instance := &Instance{
		ID:     declared.ID,
		Spec:   spec,
		Source: SourceProcess,
		Hooks:  process.hooks(declared),
		closer: process.Close,
		state:  process.State,
	}
	if instance.ID == "" {
		instance.ID = spec
	}
	return instance, nil
}

// startProcess launches the executable and completes the handshake. It is
// Spawn without the [Instance] wrapping, so tests can reach the process.
func startProcess(ctx context.Context, spec string, cfg SpawnConfig, in Input, opts Options, onLog func(string)) (*Process, manifest, error) {
	if len(cfg.Command) == 0 {
		return nil, manifest{}, fmt.Errorf("plugin: %s has no command", spec)
	}
	if onLog == nil {
		onLog = func(string) {}
	}

	// Deliberately not exec.CommandContext: ctx here bounds loading, and it is
	// canceled as soon as loading returns. The process must outlive that — its
	// lifetime is the host's, ended by Close.
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Dir = cfg.Dir
	if cmd.Dir == "" {
		cmd.Dir = in.Directory
	}
	cmd.Env = append(os.Environ(), cfg.Env...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, manifest{}, fmt.Errorf("plugin: %s stdin: %w", spec, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, manifest{}, fmt.Errorf("plugin: %s stdout: %w", spec, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, manifest{}, fmt.Errorf("plugin: %s stderr: %w", spec, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, manifest{}, fmt.Errorf("plugin: %s start: %w", spec, err)
	}

	process := &Process{
		spec:    spec,
		cmd:     cmd,
		stdin:   stdin,
		encoder: json.NewEncoder(stdin),
		pending: map[int64]chan rpcResponse{},
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		onLog:   onLog,
	}
	// A plugin that needs longer than the 30s default for a single tool call
	// — rag-plugin's first index of a large repo is the motivating case —
	// can raise it two ways:
	//   1. "callTimeout" in its config options bag (seconds), which always
	//      takes precedence;
	//   2. "callTimeoutSeconds" in its gocode-plugin.json manifest, used as a
	//      fallback so the plugin ships with a sensible default and the user
	//      doesn't have to set anything by hand.
	// If neither is set, Process.CallTimeout stays zero and the call path
	// falls back to DefaultCallTimeout.
	if v, ok := opts["callTimeout"]; ok {
		switch n := v.(type) {
		case float64: // encoding/json decodes JSON numbers into float64
			if n > 0 {
				process.CallTimeout = time.Duration(n) * time.Second
			}
		case int:
			if n > 0 {
				process.CallTimeout = time.Duration(n) * time.Second
			}
		}
	}
	if process.CallTimeout == 0 && cfg.CallTimeout > 0 {
		process.CallTimeout = cfg.CallTimeout
	}
	go process.drainStderr(stderr, cfg.Stderr)
	go process.read(stdout)

	handshake, cancel := context.WithTimeout(ctx, DefaultHandshakeTimeout)
	defer cancel()
	var declared manifest
	err = process.call(handshake, "initialize", map[string]any{
		"protocol": ProtocolVersion,
		"input":    in,
		"options":  opts,
	}, &declared)
	if err != nil {
		_ = process.Close(context.Background())
		return nil, manifest{}, fmt.Errorf("plugin: %s handshake: %w", spec, err)
	}
	return process, declared, nil
}

// hooks turns a manifest into the same [Hooks] value a native factory returns.
//
// Hook names are not filtered here even though the manifest is untrusted:
// [Host.Add] already drops and reports names outside the catalog, and letting
// one place decide means a process plugin's typo is reported exactly the way a
// native plugin's is.
func (p *Process) hooks(declared manifest) *Hooks {
	hooks := &Hooks{}
	for _, name := range declared.Hooks {
		hooks.entries = append(hooks.entries, entry{name: name, remote: p})
	}
	for _, declaredTool := range declared.Tools {
		if declaredTool.Name == "" {
			continue
		}
		hooks.Tools = append(hooks.Tools, Tool{
			Name:        declaredTool.Name,
			Description: declaredTool.Description,
			Parameters:  declaredTool.Parameters,
			Execute:     p.toolExecutor(declaredTool.Name),
		})
	}
	return hooks
}

// Invoke implements [invoker]: it ships the input and the current output to
// the plugin and installs the mutated output it returns.
//
// Hook calls go through the circuit breaker; tool calls do not, because a
// tool is something the model asked for by name and a slow one (a first RAG
// index) is expected to run long, while a hook is paid on every turn whether
// or not anyone wanted it.
func (p *Process) Invoke(ctx context.Context, hook string, in, out any) error {
	if err := p.hooksSuspended(); err != nil {
		return err
	}
	var result struct {
		Output json.RawMessage `json:"output"`
	}
	err := p.call(ctx, "hook", map[string]any{
		"name":   hook,
		"input":  in,
		"output": out,
	}, &result)
	if err = p.recordHookResult(err); err != nil {
		return err
	}
	// A plugin that read the hook but changed nothing may omit the output.
	// Leaving it alone is the same outcome as echoing it back unchanged, and
	// cheaper.
	if len(result.Output) == 0 || string(result.Output) == "null" {
		return nil
	}
	if err := json.Unmarshal(result.Output, out); err != nil {
		return fmt.Errorf("decode output: %w", err)
	}
	return nil
}

// toolExecutor binds one manifest tool to a `tool` call.
func (p *Process) toolExecutor(name string) func(context.Context, map[string]any, ToolContext) (ToolResult, error) {
	return func(ctx context.Context, args map[string]any, tc ToolContext) (ToolResult, error) {
		var result ToolResult
		err := p.call(ctx, "tool", map[string]any{
			"name":    name,
			"args":    args,
			"context": tc,
		}, &result)
		if err != nil {
			return ToolResult{}, err
		}
		return result, nil
	}
}

// hooksSuspended reports [ErrSuspended] while the breaker is open.
func (p *Process) hooksSuspended() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.suspendedUntil.IsZero() || !time.Now().Before(p.suspendedUntil) {
		return nil
	}
	return ErrSuspended
}

// recordHookResult feeds one hook call's outcome to the breaker and returns
// the error to hand back, annotated when this call is the one that tripped it.
func (p *Process) recordHookResult(err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		p.hookTimeouts++
		if p.hookTimeouts < breakerThreshold {
			return err
		}
		cooldown := p.breakerCooldown
		if cooldown <= 0 {
			cooldown = DefaultBreakerCooldown
		}
		// The count is deliberately left at the threshold: the probe after
		// the cooldown re-trips on a single timeout rather than earning the
		// plugin another full round of them.
		p.suspendedUntil = time.Now().Add(cooldown)
		return fmt.Errorf("%w; %d hook calls in a row timed out, so its hooks are skipped for %s", err, p.hookTimeouts, cooldown)
	case errors.Is(err, context.Canceled):
		// The caller gave up; that says nothing about the plugin either way.
		return err
	default:
		// Any answer, even an error response, proves the plugin is serving.
		p.hookTimeouts = 0
		p.suspendedUntil = time.Time{}
		return err
	}
}

// Notify sends a notification, which expects no reply. It is bounded by the
// call timeout like a request is: a plugin that has stopped reading must not
// hold the caller on a full pipe.
func (p *Process) Notify(method string, params any) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.callTimeout())
	defer cancel()
	return p.send(ctx, rpcRequest{Version: "2.0", Method: method, Params: params})
}

func (p *Process) callTimeout() time.Duration {
	if p.CallTimeout > 0 {
		return p.CallTimeout
	}
	return DefaultCallTimeout
}

// call sends a request and waits for its response.
func (p *Process) call(ctx context.Context, method string, params any, result any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.callTimeout())
		defer cancel()
	}

	id := p.nextID.Add(1)
	reply := make(chan rpcResponse, 1)

	p.mu.Lock()
	if p.closed {
		err := p.exitErr
		p.mu.Unlock()
		if err == nil {
			err = errors.New("plugin process is not running")
		}
		return err
	}
	p.pending[id] = reply
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()

	if err := p.send(ctx, rpcRequest{Version: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return p.exitError()
	case response := <-reply:
		if response.Error != nil {
			return response.Error
		}
		if result == nil || len(response.Result) == 0 {
			return nil
		}
		return json.Unmarshal(response.Result, result)
	}
}

// exitError says why a process that is no longer serving stopped.
func (p *Process) exitError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exitErr != nil {
		return p.exitErr
	}
	return errors.New("plugin process exited")
}

// write puts one message on the plugin's stdin. It blocks for as long as the
// plugin does not read, so callers that have a deadline go through send.
func (p *Process) write(message rpcRequest) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.stdinClosed.Load() {
		return errors.New("plugin process stdin is closed")
	}
	return p.encoder.Encode(message)
}

// writeAsync starts a write and returns where its result will arrive.
func (p *Process) writeAsync(message rpcRequest) <-chan error {
	written := make(chan error, 1)
	go func() { written <- p.write(message) }()
	return written
}

// send writes one message without letting a plugin that has stopped reading
// hold the caller. A pipe write blocks once the pipe is full and no context
// can interrupt it, so the write runs on its own goroutine and this waits for
// whichever comes first: the write, the process ending, or ctx.
//
// A write still blocked a grace period after ctx ended means the plugin is
// not draining its stdin. A half-written message cannot be taken back, so the
// stream is unusable from then on and the plugin is killed — which is also
// what releases the blocked write, and every call queued behind it.
func (p *Process) send(ctx context.Context, message rpcRequest) error {
	written := p.writeAsync(message)
	select {
	case err := <-written:
		return err
	case <-p.done:
		return p.exitError()
	case <-ctx.Done():
	}

	grace := time.NewTimer(writeStallGrace)
	defer grace.Stop()
	select {
	case err := <-written:
		if err != nil {
			return err
		}
		// The message got through after all; the caller's wait for the reply
		// sees the ended context and reports it.
		return nil
	case <-p.done:
		return p.exitError()
	case <-grace.C:
	}
	err := fmt.Errorf("plugin %s stopped reading its stdin and was killed: %w", p.spec, ctx.Err())
	p.kill(err)
	return err
}

// kill stops the process at once and fails everything waiting on it. It takes
// no lock a blocked write could be holding.
func (p *Process) kill(reason error) {
	p.shutdownPending(reason)
	p.shutStdin()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	go p.wait()
}

// shutStdin closes the plugin's stdin once. Closing the pipe is what wakes a
// write blocked on it, so this must not wait for writeMu.
func (p *Process) shutStdin() {
	p.closeStdin.Do(func() {
		p.stdinClosed.Store(true)
		_ = p.stdin.Close()
	})
}

// wait reaps the process, once, and blocks until it has been reaped.
func (p *Process) wait() {
	p.reap.Do(func() {
		_ = p.cmd.Wait()
		close(p.exited)
	})
	<-p.exited
}

// read consumes the plugin's stdout, routing responses to their waiting call
// and notifications to the log.
//
// The stream is read a line at a time rather than through one json.Decoder,
// because a decoder that meets a syntax error is finished for good: a single
// stray line — a debug print, a banner from a wrapper script — used to end
// the loop, which marked a live plugin as exited and left nobody draining its
// stdout, so it later blocked on a full pipe. A line that is not a protocol
// message is logged and skipped; the protocol is one message per line.
func (p *Process) read(stdout io.Reader) {
	reader := bufio.NewReader(stdout)
	var readErr error
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var message rpcResponse
			if decodeErr := json.Unmarshal(trimmed, &message); decodeErr != nil {
				p.onLog(fmt.Sprintf("%s: ignored a stdout line that is not a protocol message: %s", p.spec, truncateLine(trimmed)))
			} else {
				p.handle(message)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = fmt.Errorf("plugin %s: %w", p.spec, err)
			}
			break
		}
	}
	p.shutdownPending(readErr)
}

// truncateLine bounds a line of plugin output for the log.
func truncateLine(line []byte) string {
	if len(line) <= maxLoggedLine {
		return string(line)
	}
	return string(line[:maxLoggedLine]) + "… (truncated)"
}

func (p *Process) handle(message rpcResponse) {
	// A message with a method and no id is a notification from the plugin.
	if message.ID == nil {
		if message.Method == "log" {
			var params struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(message.Params, &params); err == nil && params.Message != "" {
				p.onLog(fmt.Sprintf("%s: %s", p.spec, params.Message))
			}
		}
		return
	}
	// A message with both an id and a method is a request from the plugin.
	// The host serves none yet — a plugin reaches the runtime over the HTTP
	// API it was handed at handshake — so answer rather than leave it hanging.
	if message.Method != "" {
		// Not waited on: this runs on the reader, and a reader stuck writing
		// to a plugin that is not reading would stop draining its stdout.
		p.writeAsync(rpcRequest{Version: "2.0", ID: message.ID, Method: "error", Params: map[string]any{
			"code":    -32601,
			"message": fmt.Sprintf("host does not serve %q", message.Method),
		}})
		return
	}
	p.mu.Lock()
	reply, ok := p.pending[*message.ID]
	p.mu.Unlock()
	if !ok {
		return
	}
	select {
	case reply <- message:
	default:
	}
}

// shutdownPending fails every in-flight call once the plugin's stdout ends.
func (p *Process) shutdownPending(err error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.exitErr = err
	p.mu.Unlock()
	close(p.done)
}

// drainStderr forwards the plugin's stderr until it closes.
//
// It reads with a bufio.Reader rather than a bufio.Scanner: a Scanner gives
// up for good on a line longer than its buffer (64KB by default), and a
// plugin whose stderr is no longer drained blocks on the full pipe the next
// time it logs. An overlong line is forwarded truncated and its remainder is
// read and dropped, so draining never stops while the plugin is alive.
func (p *Process) drainStderr(stderr io.Reader, sink io.Writer) {
	reader := bufio.NewReader(stderr)
	for {
		chunk, more, err := reader.ReadLine()
		if err != nil {
			return
		}
		line := truncateLine(chunk)
		for more && err == nil {
			_, more, err = reader.ReadLine()
		}
		if sink != nil {
			fmt.Fprintf(sink, "%s\n", line)
		} else {
			p.onLog(fmt.Sprintf("%s: %s", p.spec, line))
		}
		if err != nil {
			return
		}
	}
}

// State reports the process's liveness for the status surfaces: "running"
// while the reader loop is alive, "exited" afterwards. A process whose
// transport died cannot answer hooks — any Trigger against it fails at
// p.call's closed check — so that distinction is what "state" means here.
func (p *Process) State() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return "exited"
	}
	return "running"
}

// Close shuts the plugin down: ask politely, close stdin so a well-behaved
// plugin sees EOF, then kill it if it has not exited.
//
// Nothing here waits on writeMu. A plugin that stopped reading leaves a write
// parked on that lock indefinitely, and a Close that queued behind it — as it
// once did, to send `shutdown` and to close stdin — hung process exit.
func (p *Process) Close(ctx context.Context) error {
	polite := time.NewTimer(shutdownNotifyTimeout)
	select {
	case <-p.writeAsync(rpcRequest{Version: "2.0", Method: "shutdown"}):
	case <-polite.C:
	case <-ctx.Done():
	}
	polite.Stop()

	p.shutStdin()

	go p.wait()

	grace := time.NewTimer(2 * time.Second)
	defer grace.Stop()
	select {
	case <-p.exited:
	case <-ctx.Done():
		_ = p.cmd.Process.Kill()
		<-p.exited
	case <-grace.C:
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
	p.shutdownPending(errors.New("plugin process closed"))
	return nil
}
