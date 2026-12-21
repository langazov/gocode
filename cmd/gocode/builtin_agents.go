package main

import (
	"path/filepath"

	"github.com/langazov/gocode-go/internal/agent"
	"github.com/langazov/gocode-go/internal/permission"
	"github.com/langazov/gocode-go/internal/session"
)

// registerPlanAgent adds the primary agent plan mode runs under, mirroring
// agent.ts's `plan`.
//
// Without it, plan_exit's counterpart plan_enter pins an agent id no registry
// entry answers to, and AgentRulesProvider.Configured falls through to
// permission.MissingAgentPermissions — deny-all — so the session survives the
// switch but every subsequent tool call is refused.
//
// The read-only constraint is two-layered, matching upstream: `edit` denied
// here (which covers edit/write/apply_patch, since they share one permission
// action) is the hard stop, and the plan system reminder
// (internal/session/reminders.go) is what tells the model about it — including
// the parts permissions cannot express, like "don't use bash to write files".
//
// userRules is the caller's own `permission` config, merged last so a user can
// still override plan mode's defaults, exactly as agent.ts merges `user` after
// each native agent's rules.
func registerPlanAgent(registry *agent.Registry, defaults, userRules permission.Ruleset, plansDir string) {
	registry.Update(agent.Info{
		ID:          session.PlanAgentID,
		Mode:        "primary",
		Description: "Plan mode. Disallows all edit tools.",
		Permissions: permission.Merge(
			defaults,
			permission.Ruleset{
				{Action: "plan_exit", Resource: "*", Effect: permission.Allow},
				// Planning is a conversation. The plan system reminder tells
				// the model to ask the user clarifying questions, and this is
				// the tool that does it — without this rule every question
				// call came back denied and the model fell back to guessing.
				// Denied in the shared baseline (permission.Defaults) and
				// re-allowed here for the same reason build re-allows it:
				// plan is a primary agent the user is talking to, not a
				// subagent that could park the interface unattended.
				{Action: "question", Resource: "*", Effect: permission.Allow},
			},
			// User rules sit in the middle: they can still shape plan mode —
			// tighten bash, deny webfetch, whatever — but they cannot reach
			// the read-only core below them.
			userRules,
			planReadOnlyRules(plansDir),
		),
	})
}

// planReadOnlyRules is plan mode's core, and it goes last in the merge so
// nothing can override it. permission.Evaluate is last-match-wins, so a rule
// appended here beats the same rule written anywhere earlier — including a
// user's own `"permission": {"edit": "allow"}`, which used to switch plan mode
// off without saying so.
//
// The one thing plan mode may write is a plan, and only in the global plans
// directory (global.PlansDir): outside every repository, so a planning session
// cannot leave anything behind in the working tree. Upstream also allows
// `.opencode/plans/*.md` inside the worktree; this port deliberately does not.
func planReadOnlyRules(plansDir string) permission.Ruleset {
	rules := permission.Ruleset{
		{Action: "edit", Resource: "*", Effect: permission.Deny},
		// The general subagent can edit; delegating to it would be a hole
		// straight through the read-only constraint. explore stays allowed,
		// and any other subagent inherits this deny as a floor it cannot
		// widen (session.DeriveSubagentPermissions).
		{Action: "task", Resource: "general", Effect: permission.Deny},
	}
	if plansDir == "" {
		return rules
	}
	glob := filepath.ToSlash(filepath.Join(plansDir, "*"))
	return append(rules,
		permission.Rule{Action: "edit", Resource: glob, Effect: permission.Allow},
		// The plans directory is outside the worktree by construction, so
		// writing there would otherwise stop to ask every time.
		permission.Rule{Action: permission.ExternalDirectoryAction, Resource: glob, Effect: permission.Allow},
	)
}

// registerBuiltinSubagents adds the agents the task tool can spawn, mirroring
// agent.ts's `general` and `explore`. agent.Registry already filters
// mode == "subagent" out of the user-selectable list, so these never become a
// session's primary agent — they exist only as spawn targets.
//
// Shared by bootStack and `gocode agent list` so both report the same set.
func registerBuiltinSubagents(registry *agent.Registry, defaults permission.Ruleset) {
	registry.Update(agent.Info{
		ID:   "general",
		Mode: "subagent",
		Description: "General-purpose agent for researching complex questions and executing " +
			"multi-step tasks. Use this agent to execute multiple units of work in parallel.",
		// todowrite is denied upstream because the todo list belongs to the
		// parent session. Memories are the same shape of state, only more
		// durable: a subagent spawned for one task must not silently leave
		// standing instructions behind in every future session.
		Permissions: permission.Merge(defaults, permission.Ruleset{
			{Action: "todowrite", Resource: "*", Effect: permission.Deny},
			{Action: "memory_write", Resource: "*", Effect: permission.Deny},
			{Action: "memory_delete", Resource: "*", Effect: permission.Deny},
		}),
	})
	registry.Update(agent.Info{
		ID:     "explore",
		Mode:   "subagent",
		System: explorePrompt,
		Description: "Fast agent specialized for exploring codebases. Use this when you need to " +
			"quickly find files by patterns, search code for keywords, or answer questions about " +
			"the codebase. Specify the desired thoroughness: \"quick\", \"medium\", or \"very thorough\".",
		Permissions: permission.Merge(defaults, permission.Ruleset{
			{Action: "*", Resource: "*", Effect: permission.Deny},
			{Action: "grep", Resource: "*", Effect: permission.Allow},
			{Action: "glob", Resource: "*", Effect: permission.Allow},
			{Action: "read", Resource: "*", Effect: permission.Allow},
			{Action: "bash", Resource: "*", Effect: permission.Allow},
			{Action: "webfetch", Resource: "*", Effect: permission.Allow},
		}),
	})
}

// explorePrompt is the explore subagent's charter. It replaces the base
// prompt, which is written for an agent that changes things.
const explorePrompt = `You are a codebase exploration agent. Another agent has delegated a search or a question to you; it sees only your final message, not the tool calls that led to it.

You are read-only. You have grep, glob, read, bash and webfetch, and no way to change files. Use bash only for commands that read (git log, git show, ls); never for anything that writes, installs, or runs the project.

How to work:
- Start broad and narrow down: glob for candidate files, grep for symbols and strings, then read the specific ranges that matter. Make independent calls in the same response so they run in parallel.
- Try more than one name. Code is rarely called what the question calls it: check synonyms, casing variants, and how neighbouring code refers to it.
- Match the effort to what was asked: "quick" means a few targeted searches; "very thorough" means covering every plausible location and naming convention before concluding.
- Read what you cite. Do not report that something exists, or how it behaves, from a file name or a single matching line.

Your final message is the result. Make it complete and self-contained:
- Answer the question first, then give the evidence.
- Cite every finding as path:line so it can be opened directly. Use paths relative to the working directory.
- Quote the few lines that matter; do not paste whole files.
- Say plainly what you did not find, and where you looked, rather than guessing. Do not propose or make changes unless asked for a recommendation.`
