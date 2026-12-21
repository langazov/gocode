package builtins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/langazov/gocode-go/internal/permission"
	"github.com/langazov/gocode-go/internal/tool"
)

const (
	defaultTimeoutMS = 2 * 60 * 1000
	maxTimeoutMS     = 10 * 60 * 1000
	maxOutputBytes   = 512 * 1024
	// orphanGrace bounds how long Run waits for the pipe once the command
	// itself is gone. See Execute.
	orphanGrace = 2 * time.Second
)

type BashTool struct {
	resolver Resolver
}

func NewBashTool(resolver Resolver) *BashTool {
	return &BashTool{resolver: resolver}
}

func (t *BashTool) Name() string { return "bash" }

func (t *BashTool) Description() string {
	return strings.Join([]string{
		"Run a shell command and return its combined stdout and stderr, with the exit status when it is not zero.",
		"",
		"Usage:",
		"- Use it to run programs: builds, tests, linters, git, package managers. Do not use it for what a dedicated tool does: read instead of cat/head/tail, grep instead of grep/rg, glob instead of find/ls, edit or write instead of sed/echo redirection.",
		"- Each call starts a fresh shell in the working directory: cd, environment variables and shell functions do not carry over. Use the workdir parameter, or chain with && in one command.",
		"- Chain dependent commands with &&; make independent commands as separate calls in the same response so they run in parallel.",
		"- Quote paths that contain spaces.",
		"- Commands must be non-interactive: there is no terminal to answer a prompt. Pass flags such as --yes, and never start an editor or a pager (use git --no-pager, or pipe to cat).",
		"- The default timeout is 2 minutes and the maximum 10; pass timeout in milliseconds for a slow build or test run. Do not start servers or other processes that never exit without putting them in the background and redirecting their output.",
		"- Long output is cut off and the complete output saved to a file named in the result; search that file rather than re-running the command. Prefer quiet flags, or filter with tail or grep, when you only need the outcome.",
		"- A command that reaches outside the working directory asks the user for permission first.",
		"- Do not commit, push, or rewrite git history unless the user asked for it.",
	}, "\n")
}

func (t *BashTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "Shell command string to execute",
			},
			"workdir": map[string]any{
				"type":        "string",
				"description": "Working directory. Defaults to the project root; relative paths resolve from it.",
			},
			"timeout": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("Timeout in milliseconds. Defaults to %d and may not exceed %d.", defaultTimeoutMS, maxTimeoutMS),
			},
		},
		"required": []string{"command"},
	}
}

func (t *BashTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	command := stringArg(input, "command")
	if command == "" {
		return "", fmt.Errorf("bash: command is required")
	}
	timeoutMS := intArg(input, "timeout", defaultTimeoutMS)
	if timeoutMS <= 0 {
		timeoutMS = defaultTimeoutMS
	}
	if timeoutMS > maxTimeoutMS {
		return "", fmt.Errorf("bash: timeout may not exceed %d", maxTimeoutMS)
	}
	workdir := t.resolver.Root
	if requested := stringArg(input, "workdir"); requested != "" {
		resolved, err := t.resolver.ResolveCtx(ctx, requested)
		if err != nil {
			return "", err
		}
		workdir = resolved
	}

	if env := tool.EnvFor(ctx); env != nil && env.Terminal != nil {
		return runInClientTerminal(ctx, env.Terminal, command, workdir, timeoutMS)
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd.exe", "/c", command)
	} else {
		cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", command)
	}
	cmd.Dir = workdir
	// The context kills the shell, but a command like `server &` leaves the
	// real worker alive holding a copy of our stdout pipe — and Run cannot
	// return until every writer closes it. That turns a user's double-escape
	// into an uninterruptible turn: the context is cancelled, the shell is
	// dead, and the run still parks on the orphan until it exits on its own.
	// WaitDelay cuts the wait and reports ErrWaitDelay, which reads below as
	// "command still running" rather than a silent hang. The killed shell's
	// own exit races with the orphan's pipe, so the grace is not zero.
	cmd.WaitDelay = orphanGrace
	isolateProcessTree(cmd)

	// Stdout and stderr share one writer value, so os/exec feeds both through
	// a single pipe and the writer needs no lock.
	output := &cappedBuffer{limit: maxOutputBytes}
	cmd.Stdout = output
	cmd.Stderr = output
	err := cmd.Run()
	timedOut := runCtx.Err() == context.DeadlineExceeded
	// ErrWaitDelay means the command was cancelled (a timeout, or the turn
	// being interrupted) and an orphan held the pipe for the whole grace.
	// timedOut above only recognizes the deadline, so consult the error too.
	orphaned := errors.Is(err, exec.ErrWaitDelay)

	text := output.String()
	truncated := output.truncated
	if timedOut || orphaned {
		return text, fmt.Errorf("bash: command timed out after %dms", timeoutMS)
	}
	if err != nil {
		exitCode := 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
		if text == "" {
			text = err.Error()
		}
		if truncated {
			text += "\n(output truncated)"
		}
		return text, fmt.Errorf("bash: command exited with code %d", exitCode)
	}
	if truncated {
		text += "\n(output truncated)"
	}
	if text == "" {
		return "(no output)", nil
	}
	return text, nil
}

// runInClientTerminal runs the command in the client's terminal instead of a
// local process, and reports it in the same shape the local path does: the
// output, then an error for a timeout or a non-zero exit. The client owns the
// timeout mechanics (kill, then collect what was printed), per the "Building
// a Timeout" recipe in agentclientprotocol.com/protocol/v1/terminals.
func runInClientTerminal(ctx context.Context, terminal tool.ClientTerminal, command, workdir string, timeoutMS int) (string, error) {
	exec, _ := tool.ExecFrom(ctx)
	result, err := terminal.Run(ctx, tool.TerminalRequest{
		SessionID:   exec.SessionID,
		CallID:      exec.CallID,
		Command:     command,
		Cwd:         workdir,
		Timeout:     time.Duration(timeoutMS) * time.Millisecond,
		OutputLimit: maxOutputBytes,
	})
	if err != nil {
		return "", fmt.Errorf("bash: %w", err)
	}
	text := result.Output
	if result.Truncated {
		text += "\n(output truncated)"
	}
	if result.TimedOut {
		return text, fmt.Errorf("bash: command timed out after %dms", timeoutMS)
	}
	if result.ExitCode == nil && result.Signal != "" {
		return text, fmt.Errorf("bash: command terminated by signal %s", result.Signal)
	}
	if result.ExitCode != nil && *result.ExitCode != 0 {
		return text, fmt.Errorf("bash: command exited with code %d", *result.ExitCode)
	}
	if text == "" {
		return "(no output)", nil
	}
	return text, nil
}

// ExtraPermissions implements tool.PermissionScoped: the directories this
// command would reach outside the working directory, and the paths inside it
// the command would modify.
//
// Both exist for the same reason — a rule about the file tools is not a rule
// about the shell unless the shell is held to it:
//
//   - external_directory: the model that cannot write /tmp/x with the write
//     tool can always run `cat > /tmp/x` instead, which is what happens in
//     practice.
//   - edit: likewise `echo x > file` inside the repo. This is the one that
//     makes plan mode hold, since plan mode's read-only constraint *is*
//     `edit: deny` (cmd/gocode/builtin_agents.go); before it, a plan-mode
//     session could and did rewrite files through the shell. It changes
//     nothing under the default ruleset, where `edit` is allowed anyway —
//     only where a rule already restricts editing does the shell start being
//     held to it too.
func (t *BashTool) ExtraPermissions(input map[string]any) []tool.ExtraPermission {
	command := stringArg(input, "command")
	if command == "" {
		return nil
	}
	var out []tool.ExtraPermission
	if directories := ScanExternalPaths(command, t.resolver.Root); len(directories) > 0 {
		// The resource is a glob over the directory, matching
		// LocationMutation.externalDirectoryPermission, so approving once covers
		// the directory, its subdirectories and everything in them rather than
		// the single file the command happened to name. Wildcard `*` compiles to
		// `.*`, which crosses separators, so `/srv/data/*` also covers
		// `/srv/data/a/b.txt`.
		//
		// Save mirrors Resources: the TypeScript store persists the same glob it
		// asked about, which is what makes "allow always" cover the directory
		// tree instead of re-asking for each new file in it.
		resources := make([]string, 0, len(directories))
		for _, dir := range directories {
			resources = append(resources, filepath.ToSlash(filepath.Join(dir, "*")))
		}
		out = append(out, tool.ExtraPermission{
			Action:    permission.ExternalDirectoryAction,
			Resources: resources,
			Save:      resources,
			// The command and the readable directories, so the prompt says
			// what is about to run and where it reaches — the resources are
			// globs, which a person answers about the directory, not the
			// pattern.
			Metadata: map[string]any{
				"command":     command,
				"directories": directories,
			},
		})
	}
	if writes := ScanWrites(command, t.resolver.Root); len(writes) > 0 {
		// Save is "*" rather than the paths, matching what write/edit/
		// apply_patch persist (permissionSave in session/runner.go): the
		// question a user answers is "may you edit files", and saving the
		// path would mean re-asking for the next one.
		out = append(out, tool.ExtraPermission{
			Action:    "edit",
			Resources: writes,
			Save:      []string{"*"},
		})
	}
	return out
}

// cappedBuffer keeps the first limit bytes written to it and discards the
// rest, while still reporting every write as complete.
//
// The cap has to be applied as the output arrives. Buffering everything and
// truncating afterwards — what this used to do — means `yes`, or a `cat` of a
// large file, grows the buffer for the whole timeout: gigabytes held for
// minutes, to keep 512 KiB of it. Reporting the write as complete matters
// too: a short write would make os/exec stop copying and the child would
// block, or die of SIGPIPE, instead of running to its own end.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.limit - c.buf.Len(); room >= len(p) {
		c.buf.Write(p)
	} else {
		if room > 0 {
			c.buf.Write(p[:room])
		}
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }
