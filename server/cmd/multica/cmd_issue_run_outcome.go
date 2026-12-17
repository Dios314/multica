package main

import (
	"fmt"
	"io"
	"strings"
)

// issueRunOutcome is what an issue write did about the run it could have
// started: queued, coalesced, deferred or blocked, with a stable reason code.
// Servers before #10845 send none.
type issueRunOutcome struct {
	TargetType string `json:"target_type"`
	TargetID   string `json:"target_id"`
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code"`
}

// issueRunOutcomeNote says why an issue write started no new run, or returns
// "" when there is nothing to say: a run started or the server sent no
// outcome. An agent that assigned or promoted an issue reads this instead of
// assuming its run started.
//
// Under --no-start it reports only a run the flag actually held back. A caller
// that moves an issue into a handoff step with --no-start may not know that
// write was the one meant to start the step's agent. Other outcomes stay
// quiet: the caller asked for no run, and servers before run_suppressed send
// plain deferred for a suppressed run too, which reads like backlog parking.
func issueRunOutcomeNote(o *issueRunOutcome, noStart bool) string {
	if o == nil {
		return ""
	}
	if noStart {
		if o.ReasonCode == "run_suppressed" {
			return "no run started: --no-start suppressed the run this change would have started"
		}
		return ""
	}
	switch o.Status {
	case "", "queued":
		return ""
	case "coalesced":
		return "no new run started: a pending run on this issue already covers it"
	case "deferred":
		if o.ReasonCode == "already_active" {
			return "no new run started: the assignee's active run on this issue covers it"
		}
		return "no run started: the issue is in backlog and runs once it moves to an active status"
	}
	return "no run started: " + blockedRunReason(o.ReasonCode)
}

func blockedRunReason(code string) string {
	text := map[string]string{
		"issue_in_triage":              "the issue is in Triage; accept it first",
		"agent_runtime_required":       "the assignee has no runtime; bind it to one",
		"target_unavailable":           "the assignee is archived or no longer exists",
		"runtime_offline":              "the assignee's runtime is offline",
		"runtime_unusable":             "the assignee's agent CLI cannot run on its runtime",
		"runtime_profile_missing":      "the assignee's runtime is missing a required profile",
		"runtime_access_denied":        "the assignee's owner cannot use its runtime",
		"invocation_not_allowed":       "you may not invoke the assignee",
		"attribution_blocked":          "no responsible person could be resolved for the run",
		"project_access_blocked":       "the run's people cannot access the issue's project",
		"program_not_found":            "the program was not found or is not accessible",
		"program_disabled":             "the program is disabled",
		"program_version_unavailable":  "the program has no runnable version",
		"project_required":             "the issue must belong to a project",
		"project_access_denied":        "the caller cannot access the issue's project",
		"local_directory_required":     "the project has no approved local directory",
		"local_directory_ambiguous":    "the project has multiple local directories",
		"local_directory_not_approved": "the project's local directory is not approved for this program",
		"daemon_offline":               "the bound daemon is offline",
		"daemon_unavailable":           "the bound daemon is unavailable",
		"daemon_access_denied":         "the caller cannot execute on the bound daemon",
		"bash_unsupported":             "the bound daemon does not support Bash execution",
	}[code]
	if text == "" {
		return code
	}
	return fmt.Sprintf("%s (%s)", text, code)
}

// reportIssueRunOutcome prints the note for a single-issue write to w.
func reportIssueRunOutcome(w io.Writer, result map[string]any, noStart bool) {
	if programRunID := strVal(result, "program_run_id"); programRunID != "" {
		fmt.Fprintf(w, "Program run queued: %s.\n", programRunID)
	}
	raw, _ := result["run_outcome"].(map[string]any)
	if raw == nil {
		return
	}
	note := issueRunOutcomeNote(&issueRunOutcome{
		Status:     strVal(raw, "status"),
		ReasonCode: strVal(raw, "reason_code"),
	}, noStart)
	if note != "" {
		fmt.Fprintf(w, "%s%s.\n", strings.ToUpper(note[:1]), note[1:])
	}
}
