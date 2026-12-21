package session

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/langazov/gocode-go/internal/tool/builtins"
)

// basePrompt is the charter an agent runs under when it defines no prompt of
// its own — which is every built-in agent. Upstream picks one of several
// per-provider prompts here (packages/opencode/src/session/system.ts's
// `provider()`); this port ships a single one, written for it rather than
// copied, because the upstream texts name tools and behaviors this port does
// not have.
//
// Before this file the built-in agents sent no system prompt at all: the model
// got the tool list, the skills block, and the user's words, and nothing about
// where it was running or how it was expected to work.
//
//go:embed prompt/base.txt
var basePrompt string

// BasePrompt returns the default system prompt, for callers that want to show
// or extend it.
func BasePrompt() string { return basePrompt }

// maxInstructionBytes bounds one instruction file. An AGENTS.md is a page or
// two; something far larger is a mistake, and it would ride on every request.
const maxInstructionBytes = 96 * 1024

// PromptContext is what the runner needs to describe a turn's surroundings to
// the model: where it is running and which standing instructions apply.
// Ports the `environment()` and instruction-file halves of upstream's
// session/system.ts and session/instruction.ts.
//
// Everything it renders is stable for the life of a session unless a file on
// disk changes. That is deliberate. The system prompt is the head of the
// provider's prompt cache, and on models that bind their reasoning to the
// request prefix a system prompt that changes mid-conversation invalidates the
// reasoning already in the history — so nothing here reads the wall clock or
// the working tree's state.
type PromptContext struct {
	// Workdir is the fallback working directory, for a session whose row
	// names none.
	Workdir string
	// ConfigDir and Home locate the global instruction files:
	// <ConfigDir>/AGENTS.md, then <Home>/.claude/CLAUDE.md.
	ConfigDir string
	Home      string
	// Instructions is the config's "instructions" list: files or globs,
	// absolute, ~/-relative, or relative to the working directory.
	Instructions []string
	// MCPInstructions returns each connected MCP server's own usage notes.
	MCPInstructions func() map[string]string

	mu    sync.Mutex
	files map[string]cachedInstruction
}

type cachedInstruction struct {
	modTime time.Time
	size    int64
	text    string
}

// sessionFacts are the per-session inputs to the environment block.
type sessionFacts struct {
	directory string
	created   time.Time
}

// systemPrompt assembles a turn's system prompt, in the order the cache wants
// it — most stable first: the agent's charter (or the base prompt), the
// environment, the instruction files, the skills block, then MCP server notes.
// The plugin transform runs over the result in the caller.
//
// With no PromptContext wired the result is what the runner always sent: the
// agent's own prompt and the skills block.
func (r *Runner) systemPrompt(ctx context.Context, sessionID string, resolved resolvedAgent) []string {
	system := []string{}
	head := resolved.System
	if head == "" && r.Prompt != nil {
		head = basePrompt
	}
	if head != "" {
		system = append(system, strings.TrimSpace(head))
	}
	if r.Prompt != nil {
		facts := r.sessionFacts(ctx, sessionID)
		if facts.directory == "" {
			facts.directory = r.Prompt.Workdir
		}
		system = append(system, environmentBlock(facts, resolved.Model))
		system = append(system, r.Prompt.instructionBlocks(facts.directory)...)
	}
	// The available-skills block rides after the charter: skills are per-boot
	// facts about the environment, not part of any agent's charter.
	// builtins.SkillPrompt renders nothing for a nil or empty registry, so a
	// skills-free boot is unchanged.
	if block := builtins.SkillPrompt(r.Skills); block != "" {
		system = append(system, block)
	}
	if r.Prompt != nil {
		if block := r.Prompt.mcpBlock(); block != "" {
			system = append(system, block)
		}
	}
	return system
}

// sessionFacts reads the session's own directory and creation time. A missing
// row (a test fixture, a session deleted mid-turn) yields the zero value and
// the caller falls back.
func (r *Runner) sessionFacts(ctx context.Context, sessionID string) sessionFacts {
	if r.DB == nil {
		return sessionFacts{}
	}
	var directory string
	var created int64
	err := r.DB.QueryRow(ctx, `SELECT directory, time_created FROM session WHERE id = ?`, sessionID).Scan(&directory, &created)
	if err != nil {
		return sessionFacts{}
	}
	facts := sessionFacts{directory: directory}
	if created > 0 {
		facts.created = time.UnixMilli(created)
	}
	return facts
}

// environmentBlock ports the <env> block of upstream's system.ts.
//
// The date is the session's start, not today's: a prompt that rolled over at
// midnight would change the request prefix under a conversation in progress
// (see PromptContext). The block says so, and the shell can answer `date`.
func environmentBlock(facts sessionFacts, model ModelRef) string {
	lines := []string{
		"Here is some useful information about the environment you are running in:",
		"<env>",
		"  Working directory: " + facts.directory,
		"  Is directory a git repo: " + yesNo(insideGitRepo(facts.directory)),
		"  Platform: " + runtime.GOOS,
	}
	if !facts.created.IsZero() {
		lines = append(lines, "  Session started: "+facts.created.Format("Mon Jan 2 2006")+
			" (run `date` if the current date or time matters)")
	}
	lines = append(lines, "</env>")
	if model.ID != "" {
		lines = append(lines, fmt.Sprintf("You are powered by the model %s/%s.", model.ProviderID, model.ID))
	}
	return strings.Join(lines, "\n")
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

// insideGitRepo reports whether dir or one of its parents holds a .git entry.
func insideGitRepo(dir string) bool {
	return gitRoot(dir) != ""
}

// gitRoot walks up from dir to the nearest directory holding a .git entry (a
// directory in a normal clone, a file in a worktree or submodule).
func gitRoot(dir string) string {
	if dir == "" {
		return ""
	}
	current := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

// projectInstructionNames are tried in order; the first name found anywhere
// between the working directory and the repository root wins, and the others
// are not read. Matches instruction.ts's FILES.
var projectInstructionNames = []string{"AGENTS.md", "CLAUDE.md"}

// instructionPaths resolves the files whose contents ride on the system
// prompt: global first, then the project's, outermost directory first so the
// most specific instructions are read last, then the config's own list.
//
// Divergence from upstream: remote URLs in "instructions" are not fetched. A
// prompt that depends on the network is one that changes, or fails, on its
// own schedule.
func (p *PromptContext) instructionPaths(workdir string) []string {
	var paths []string
	seen := map[string]bool{}
	add := func(path string) {
		path = filepath.Clean(path)
		if seen[path] {
			return
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return
		}
		seen[path] = true
		paths = append(paths, path)
	}

	globals := []string{}
	if p.ConfigDir != "" {
		globals = append(globals, filepath.Join(p.ConfigDir, "AGENTS.md"))
	}
	if p.Home != "" {
		globals = append(globals, filepath.Join(p.Home, ".claude", "CLAUDE.md"))
	}
	for _, candidate := range globals {
		before := len(paths)
		add(candidate)
		if len(paths) > before {
			break
		}
	}

	if workdir != "" {
		// Without a repository there is no principled place to stop climbing,
		// so only the working directory itself is consulted.
		stop := gitRoot(workdir)
		if stop == "" {
			stop = filepath.Clean(workdir)
		}
		var dirs []string
		for current := filepath.Clean(workdir); ; current = filepath.Dir(current) {
			dirs = append(dirs, current)
			if current == stop || filepath.Dir(current) == current {
				break
			}
		}
		for _, name := range projectInstructionNames {
			before := len(paths)
			for i := len(dirs) - 1; i >= 0; i-- {
				add(filepath.Join(dirs[i], name))
			}
			if len(paths) > before {
				break
			}
		}
	}

	for _, entry := range p.Instructions {
		entry = strings.TrimSpace(entry)
		if entry == "" || strings.HasPrefix(entry, "http://") || strings.HasPrefix(entry, "https://") {
			continue
		}
		if strings.HasPrefix(entry, "~/") && p.Home != "" {
			entry = filepath.Join(p.Home, entry[2:])
		}
		if !filepath.IsAbs(entry) {
			if workdir == "" {
				continue
			}
			entry = filepath.Join(workdir, entry)
		}
		matches, err := doublestar.FilepathGlob(entry)
		if err != nil || len(matches) == 0 {
			add(entry)
			continue
		}
		sort.Strings(matches)
		for _, match := range matches {
			add(match)
		}
	}
	return paths
}

// instructionBlocks renders each instruction file as its own system block.
func (p *PromptContext) instructionBlocks(workdir string) []string {
	var blocks []string
	for _, path := range p.instructionPaths(workdir) {
		text := p.read(path)
		if strings.TrimSpace(text) == "" {
			continue
		}
		blocks = append(blocks, "Instructions from: "+path+"\n"+text)
	}
	return blocks
}

// read returns a file's text, re-reading only when it changed on disk: this
// runs on every step of every turn.
func (p *PromptContext) read(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cached, ok := p.files[path]; ok && cached.modTime.Equal(info.ModTime()) && cached.size == info.Size() {
		return cached.text
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text := string(data)
	if len(text) > maxInstructionBytes {
		text = strings.ToValidUTF8(text[:maxInstructionBytes], "") + "\n(truncated)"
	}
	text = strings.TrimSpace(text)
	if p.files == nil {
		p.files = map[string]cachedInstruction{}
	}
	p.files[path] = cachedInstruction{modTime: info.ModTime(), size: info.Size(), text: text}
	return text
}

// mcpBlock renders the usage notes MCP servers sent at initialize. The
// protocol defines the field for exactly this — "can be used by clients to
// improve the LLM's understanding of available tools" — and until now it was
// collected and read by nothing.
func (p *PromptContext) mcpBlock() string {
	if p.MCPInstructions == nil {
		return ""
	}
	instructions := p.MCPInstructions()
	if len(instructions) == 0 {
		return ""
	}
	names := make([]string, 0, len(instructions))
	for name, text := range instructions {
		if strings.TrimSpace(text) != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	lines := []string{"# MCP server instructions", "", "The following MCP servers have provided instructions for how to use their tools:"}
	for _, name := range names {
		lines = append(lines, "", "## "+name, strings.TrimSpace(instructions[name]))
	}
	return strings.Join(lines, "\n")
}
