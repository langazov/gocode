package plugin

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// startHelper starts the test binary as a plugin that misbehaves in the given
// way, and returns the process itself so a test can drive calls directly.
func startHelper(t *testing.T, mode string, stderr io.Writer, onLog func(string)) *Process {
	t.Helper()
	if onLog == nil {
		onLog = func(string) {}
	}
	process, _, err := startProcess(context.Background(), "helper", SpawnConfig{
		Command: []string{os.Args[0], "-test.run=TestHelperPlugin"},
		Dir:     t.TempDir(),
		Env:     []string{helperEnv + "=1", helperModeEnv + "=" + mode},
		Stderr:  stderr,
	}, Input{Directory: t.TempDir()}, nil, onLog)
	if err != nil {
		t.Fatalf("startProcess: %v", err)
	}
	t.Cleanup(func() { _ = process.Close(context.Background()) })
	return process
}

// hostFor installs a started process on a fresh host, the way Spawn's
// instance would be.
func hostFor(t *testing.T, process *Process) (*Host, *[]string) {
	t.Helper()
	host, reports := testHost(t)
	host.Add(&Instance{
		ID:     "helper",
		Spec:   "helper",
		Source: SourceProcess,
		Hooks:  process.hooks(manifest{Hooks: []string{ChatParams.Name()}}),
		closer: process.Close,
		state:  process.State,
	})
	return host, reports
}

// within fails the test unless fn returns inside limit. Every test here is
// about something that used to block forever, so the failure mode being
// guarded against is a hang rather than a wrong value.
func within(t *testing.T, limit time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s did not return within %s", what, limit)
	}
}

// oversized is a request payload well past any pipe buffer, so writing it to
// a plugin that is not reading is guaranteed to block.
func oversized() map[string]any {
	return map[string]any{"text": strings.Repeat("x", 4<<20)}
}

// A plugin that stops reading stdin must not hold a call past its deadline.
// The write used to happen before the deadline was consulted, so the call
// blocked on the full pipe forever and every later call queued behind it.
func TestCallFailsWhenPluginStopsReadingStdin(t *testing.T) {
	process := startHelper(t, "stop-reading", io.Discard, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var err error
	within(t, 10*time.Second, "a call to a plugin that stopped reading", func() {
		err = process.call(ctx, "tool", oversized(), nil)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call = %v, want the deadline error", err)
	}

	// The stream is unusable after an abandoned write, so the plugin is
	// stopped and later calls fail at once instead of queueing.
	if state := process.State(); state != "exited" {
		t.Errorf("State = %q, want exited after the stalled write", state)
	}
	start := time.Now()
	if err := process.call(context.Background(), "tool", nil, nil); err == nil {
		t.Error("a call after the plugin was stopped returned nil")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("a call after the plugin was stopped took %s, want it to fail fast", elapsed)
	}
}

// Close must get through while a write is parked on the plugin's full stdin.
// It used to queue behind that write on the same mutex, which hung exit.
func TestCloseProceedsWhileWriteIsBlocked(t *testing.T) {
	process := startHelper(t, "stop-reading", io.Discard, nil)

	callDone := make(chan error, 1)
	go func() { callDone <- process.call(context.Background(), "tool", oversized(), nil) }()
	// Let the write reach the pipe and fill it.
	time.Sleep(200 * time.Millisecond)

	within(t, 10*time.Second, "Close with a blocked write", func() {
		_ = process.Close(context.Background())
	})
	select {
	case err := <-callDone:
		if err == nil {
			t.Error("the blocked call returned nil after Close")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the blocked call never returned after Close")
	}
}

// A plugin that is alive but answers nothing costs the full timeout on each
// hook only until the breaker opens; after that its hooks fail at once, and
// quietly, until the cooldown lets one probe through.
func TestHungPluginHooksAreSuspended(t *testing.T) {
	process := startHelper(t, "hang-hooks", io.Discard, nil)
	process.CallTimeout = 100 * time.Millisecond
	process.breakerCooldown = 500 * time.Millisecond
	host, reports := hostFor(t, process)

	trigger := func() (time.Duration, error) {
		start := time.Now()
		out := ChatParamsOutput{}
		err := Trigger(context.Background(), host, ChatParams, ChatInput{Agent: "build"}, &out)
		return time.Since(start), err
	}

	for i := 0; i < breakerThreshold; i++ {
		if _, err := trigger(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("trigger %d = %v, want a timeout", i+1, err)
		}
	}
	if len(*reports) != breakerThreshold {
		t.Fatalf("reports = %v, want one per timeout", *reports)
	}
	if last := (*reports)[len(*reports)-1]; !strings.Contains(last, "skipped") {
		t.Errorf("the report that opened the breaker = %q, want it to say hooks are skipped", last)
	}

	// Open: no round trip, no wait, no further report.
	for i := 0; i < 3; i++ {
		elapsed, err := trigger()
		if !errors.Is(err, ErrSuspended) {
			t.Fatalf("trigger while suspended = %v, want ErrSuspended", err)
		}
		if elapsed > 50*time.Millisecond {
			t.Errorf("trigger while suspended took %s, want it to fail fast", elapsed)
		}
	}
	if len(*reports) != breakerThreshold {
		t.Errorf("reports = %v, want suspended hooks left unreported", *reports)
	}

	// After the cooldown one call probes the plugin; still hung, it suspends
	// again on that single timeout.
	time.Sleep(600 * time.Millisecond)
	if _, err := trigger(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe after the cooldown = %v, want a timeout", err)
	}
	if _, err := trigger(); !errors.Is(err, ErrSuspended) {
		t.Fatalf("trigger after a failed probe = %v, want ErrSuspended", err)
	}
}

// A response resets the breaker: one slow call among good ones never
// accumulates into a suspension.
func TestBreakerResetsOnAnswer(t *testing.T) {
	process := &Process{}
	timeout := context.DeadlineExceeded
	_ = process.recordHookResult(timeout)
	_ = process.recordHookResult(nil)
	_ = process.recordHookResult(timeout)
	if err := process.hooksSuspended(); err != nil {
		t.Fatalf("hooksSuspended = %v after non-consecutive timeouts, want nil", err)
	}
	// A cancelled caller is not evidence about the plugin in either direction.
	_ = process.recordHookResult(context.Canceled)
	_ = process.recordHookResult(timeout)
	if err := process.hooksSuspended(); !errors.Is(err, ErrSuspended) {
		t.Fatalf("hooksSuspended = %v after consecutive timeouts, want ErrSuspended", err)
	}
}

// Lines on stdout that are not protocol messages are skipped. One used to end
// the read loop, which reported a live plugin as exited and failed its calls.
func TestStrayStdoutLinesAreSkipped(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	process := startHelper(t, "noisy-stdout", io.Discard, func(message string) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, message)
	})
	host, _ := hostFor(t, process)

	for i := 0; i < 2; i++ {
		out := ChatParamsOutput{}
		if err := Trigger(context.Background(), host, ChatParams, ChatInput{Agent: "build"}, &out); err != nil {
			t.Fatalf("Trigger %d: %v", i+1, err)
		}
		if out.Temperature == nil || *out.Temperature != 0.25 {
			t.Fatalf("Temperature = %v, want the response that followed the stray lines", out.Temperature)
		}
	}
	if state := process.State(); state != "running" {
		t.Errorf("State = %q, want running", state)
	}
	mu.Lock()
	defer mu.Unlock()
	if joined := strings.Join(logs, "\n"); !strings.Contains(joined, "debug: handling a hook") {
		t.Errorf("logs = %q, want the stray line recorded", joined)
	}
}

// A stderr line longer than a Scanner's buffer must not stop the drain: the
// line after it still arrives, and the long one is logged truncated.
func TestLongStderrLineKeepsDraining(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	seen := make(chan struct{})
	var once sync.Once
	startHelper(t, "long-stderr", nil, func(message string) {
		mu.Lock()
		logs = append(logs, message)
		mu.Unlock()
		if strings.Contains(message, "after-long-line") {
			once.Do(func() { close(seen) })
		}
	})

	select {
	case <-seen:
	case <-time.After(10 * time.Second):
		t.Fatal("the line after an overlong stderr line was never drained")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, message := range logs {
		if len(message) > maxLoggedLine+128 {
			t.Errorf("a %d byte stderr line reached the log, want it truncated", len(message))
		}
	}
}
