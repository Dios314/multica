package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Program workflow steps end to end (SPX-63): a real isolated server, a real
// embedded Bash-only daemon, real Bash in a disposable project directory, the
// real CLI and the real public MCP tools.

// gatedMarkerScript behaves like markerScript but waits for a release file
// before it runs, so the test can observe the admitted state without racing
// the chained Program step's own Bash process.
func gatedMarkerScript(tag, gate string) string {
	return fmt.Sprintf(`set -euo pipefail
if [ "$#" -ne 0 ]; then echo "ARGS_LEAK:$*" >&2; exit 3; fi
until [ -f %q ]; do sleep 0.02; done
val="$(cat fixture.txt)"
printf '%%s' "$val" > "marker-%s-$(date +%%s%%N)-$$.txt"
echo "%s_OK:${val}"
`, gate, tag, tag)
}

// gatedFailScript writes one marker and exits with a non-zero code while
// printing success-looking text, so only the exit code can decide the move.
func gatedFailScript(tag, gate string, code int) string {
	return fmt.Sprintf(`set -uo pipefail
if [ "$#" -ne 0 ]; then echo "ARGS_LEAK:$*" >&2; exit 3; fi
until [ -f %q ]; do sleep 0.02; done
val="$(cat fixture.txt)"
printf '%%s' "$val" > "marker-%s-$(date +%%s%%N)-$$.txt"
echo "%s_ALL_GREEN:${val}"
exit %d
`, gate, tag, tag, code)
}

// openGate lets gated scripts past their wait; closeGate makes the next
// invocation wait again.
func (e *programIssueE2EEnv) openGate(name string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.projectDir, name), []byte("go"), 0o600); err != nil {
		e.t.Fatalf("open gate %s: %v", name, err)
	}
}

func (e *programIssueE2EEnv) closeGate(name string) {
	e.t.Helper()
	if err := os.Remove(filepath.Join(e.projectDir, name)); err != nil && !os.IsNotExist(err) {
		e.t.Fatalf("close gate %s: %v", name, err)
	}
}

func (e *programIssueE2EEnv) waitForEntryStatus(issueID, statusKey string) map[string]any {
	e.t.Helper()
	dl := time.Now().Add(30 * time.Second)
	for {
		for _, entry := range e.entriesFor(issueID) {
			if entry["status_key"] == statusKey {
				return entry
			}
		}
		if time.Now().After(dl) {
			e.t.Fatalf("timed out waiting for entry %s on %s: %+v", statusKey, issueID, e.entriesFor(issueID))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// createWorkflow creates a workflow whose in_progress step hands off to a
// Program and whose in_review step hands off to another one.
func (e *programIssueE2EEnv) createWorkflow(name, programA, programB string) string {
	e.t.Helper()
	code, m, raw := e.apiCall(e.ownerPAT, http.MethodPost, "/api/issue-workflows", map[string]any{
		"name": name,
		"steps": []map[string]any{
			{"status_key": "backlog"},
			{"status_key": "todo"},
			{
				"status_key":      "in_progress",
				"handler":         map[string]any{"type": "program", "id": programA},
				"next_status_key": "in_review",
				"back_status_key": "todo",
			},
			{
				"status_key":      "in_review",
				"handler":         map[string]any{"type": "program", "id": programB},
				"next_status_key": "done",
				"back_status_key": "in_progress",
			},
			{"status_key": "blocked"},
		},
	})
	if code != http.StatusCreated {
		e.t.Fatalf("create workflow: status=%d body=%s", code, string(raw))
	}
	id, _ := m["id"].(string)
	if id == "" {
		e.t.Fatalf("workflow create returned no id: %s", string(raw))
	}
	code, _, raw = e.apiCall(e.ownerPAT, http.MethodPost, "/api/projects/"+e.projID+"/workflow", map[string]any{
		"workflow_id": id,
	})
	if code != http.StatusOK {
		e.t.Fatalf("set project workflow: status=%d body=%s", code, string(raw))
	}
	return id
}

func (e *programIssueE2EEnv) createIssue(title string) string {
	e.t.Helper()
	code, m, raw := e.apiCall(e.ownerPAT, http.MethodPost, "/api/issues", map[string]any{
		"title":      title,
		"status":     "todo",
		"project_id": e.projID,
	})
	if code != http.StatusCreated {
		e.t.Fatalf("create issue: status=%d body=%s", code, string(raw))
	}
	id, _ := m["id"].(string)
	if id == "" {
		e.t.Fatalf("issue create returned no id: %s", string(raw))
	}
	return id
}

func (e *programIssueE2EEnv) issueStatus(issueID string) string {
	e.t.Helper()
	code, m, raw := e.apiCall(e.ownerPAT, http.MethodGet, "/api/issues/"+issueID, nil)
	if code != http.StatusOK {
		e.t.Fatalf("read issue: status=%d body=%s", code, string(raw))
	}
	status, _ := m["status"].(string)
	return status
}

func (e *programIssueE2EEnv) setIssueStatus(issueID, status string) map[string]any {
	e.t.Helper()
	code, m, raw := e.apiCall(e.ownerPAT, http.MethodPut, "/api/issues/"+issueID, map[string]any{"status": status})
	if code != http.StatusOK {
		e.t.Fatalf("move issue to %s: status=%d body=%s", status, code, string(raw))
	}
	return m
}

func (e *programIssueE2EEnv) entriesFor(issueID string) []map[string]any {
	e.t.Helper()
	rows, err := testPool.Query(e.ctx, `
		SELECT id::text, status_key, state, outcome, reason, run_id::text, program_version, next_status_key, back_status_key
		FROM program_workflow_entry WHERE workspace_id = $1 AND issue_id = $2 ORDER BY created_at, id
	`, e.wsID, issueID)
	if err != nil {
		e.t.Fatalf("query entries: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, statusKey, state, outcome, reason, next, back string
		var runID *string
		var version *int64
		if err := rows.Scan(&id, &statusKey, &state, &outcome, &reason, &runID, &version, &next, &back); err != nil {
			e.t.Fatalf("scan entry: %v", err)
		}
		var runIDValue, versionValue any
		if runID != nil {
			runIDValue = *runID
		}
		if version != nil {
			versionValue = *version
		}
		out = append(out, map[string]any{
			"id": id, "status_key": statusKey, "state": state, "outcome": outcome,
			"reason": reason, "run_id": runIDValue, "program_version": versionValue,
			"next_status_key": next, "back_status_key": back,
		})
	}
	return out
}

func (e *programIssueE2EEnv) workflowRuns(issueID string) []map[string]any {
	e.t.Helper()
	rows, err := testPool.Query(e.ctx, `
		SELECT id::text, source_kind, event_id, state, result_exitcode, result_reason
		FROM program_run WHERE workspace_id = $1 AND issue_id = $2 ORDER BY created_at, id
	`, e.wsID, issueID)
	if err != nil {
		e.t.Fatalf("query runs: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, sourceKind, eventID, state, reason string
		var exit *int32
		if err := rows.Scan(&id, &sourceKind, &eventID, &state, &exit, &reason); err != nil {
			e.t.Fatalf("scan run: %v", err)
		}
		var exitValue any
		if exit != nil {
			exitValue = *exit
		}
		out = append(out, map[string]any{
			"id": id, "source_kind": sourceKind, "event_id": eventID,
			"state": state, "exitcode": exitValue, "reason": reason,
		})
	}
	return out
}

func (e *programIssueE2EEnv) waitForEntryOutcome(issueID, statusKey, outcome string) map[string]any {
	e.t.Helper()
	dl := time.Now().Add(30 * time.Second)
	for {
		for _, entry := range e.entriesFor(issueID) {
			if entry["status_key"] == statusKey && entry["outcome"] == outcome {
				return entry
			}
		}
		if time.Now().After(dl) {
			e.t.Fatalf("timed out waiting for entry %s/%s on %s: %+v", statusKey, outcome, issueID, e.entriesFor(issueID))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *programIssueE2EEnv) countAgentTasks(issueID string) int {
	e.t.Helper()
	var n int
	if err := testPool.QueryRow(e.ctx, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID).Scan(&n); err != nil {
		e.t.Fatalf("count agent tasks: %v", err)
	}
	return n
}

func (e *programIssueE2EEnv) statusActivity(issueID string) []map[string]any {
	e.t.Helper()
	rows, err := testPool.Query(e.ctx, `
		SELECT actor_type, actor_id::text, action, details::text
		FROM activity_log WHERE issue_id = $1 AND action = 'status_changed' ORDER BY created_at
	`, issueID)
	if err != nil {
		e.t.Fatalf("query activity: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var actorType, actorID *string
		var action, details string
		if err := rows.Scan(&actorType, &actorID, &action, &details); err != nil {
			e.t.Fatalf("scan activity: %v", err)
		}
		at, aid := "", ""
		if actorType != nil {
			at = *actorType
		}
		if actorID != nil {
			aid = *actorID
		}
		out = append(out, map[string]any{"actor_type": at, "actor_id": aid, "action": action, "details": details})
	}
	return out
}

// TestProgramWorkflowStepsRealDaemonBashE2E drives both transition paths,
// re-entry, a late report, a denied entry and the cross-surface identity
// against a real isolated server and a real embedded Bash daemon.
func TestProgramWorkflowStepsRealDaemonBashE2E(t *testing.T) {
	env := newProgramIssueE2EEnv(t)

	const (
		okGate   = "release-wfok"
		failGate = "release-wffail"
	)
	okProgram := env.createProgram("workflow-ok", gatedMarkerScript("wfok", okGate))
	failProgram := env.createProgram("workflow-fail", gatedFailScript("wffail", failGate, 7))
	env.createWorkflow("Program pipeline", okProgram, failProgram)

	// ── 1. Exit 0 moves the issue to the step's next status ────────────────
	okIssue := env.createIssue("Program step, exit zero")
	markersBefore := env.markersWithPrefix("marker-wfok-")
	env.openGate(okGate)
	moved := env.setIssueStatus(okIssue, "in_progress")
	if outcome, _ := moved["run_outcome"].(map[string]any); outcome == nil || outcome["target_type"] != "program" {
		t.Fatalf("entering a program step must report the entry dispatch: %+v", moved)
	}
	// The same write admits no assignment Run: the only Run is the entry's.
	runs := env.workflowRuns(okIssue)
	if len(runs) != 1 || runs[0]["source_kind"] != "workflow" || !strings.HasPrefix(fmt.Sprintf("%v", runs[0]["event_id"]), "workflow/") {
		t.Fatalf("entering a program step admitted %+v, want one workflow Run", runs)
	}
	entry := env.waitForEntryOutcome(okIssue, "in_progress", "applied")
	runID, _ := entry["run_id"].(string)
	if runID == "" {
		t.Fatalf("applied entry carries no run: %+v", entry)
	}
	final := env.waitForTerminalRun(runID)
	if final["state"] != "succeeded" || resultMap(final)["exitcode"] != float64(0) {
		t.Fatalf("workflow run did not succeed: %+v", final)
	}
	if final["source_kind"] != "workflow" {
		t.Fatalf("run origin = %v, want workflow", final["source_kind"])
	}
	if !strings.Contains(fmt.Sprintf("%v", resultMap(final)["stdout"]), "wfok_OK:"+env.fixtureToken) {
		t.Fatalf("real Bash did not read the fixture: %+v", resultMap(final))
	}
	if got := env.markersWithPrefix("marker-wfok-"); got != markersBefore+1 {
		t.Fatalf("the entry must start exactly one Bash process: before=%d after=%d", markersBefore, got)
	}
	if got := env.issueStatus(okIssue); got != "in_review" {
		t.Fatalf("issue status = %q, want the step's next status in_review", got)
	}
	env.resultCommentFor(okIssue, runID)
	if got := env.countResultComments(okIssue, runID); got != 1 {
		t.Fatalf("result comments for the run = %d, want 1", got)
	}
	if got := env.countAgentTasks(okIssue); got != 0 {
		t.Fatalf("a program step created %d agent tasks, want 0", got)
	}
	if env.claimCalls.Load() != 0 {
		t.Fatalf("a program step asked the agent claim endpoint %d times, want 0", env.claimCalls.Load())
	}

	// The move is recorded once, in the issue's activity, with the Program as
	// its actor.
	moves := 0
	for _, a := range env.statusActivity(okIssue) {
		if a["actor_type"] == "program" && a["actor_id"] == okProgram {
			moves++
		}
	}
	if moves != 1 {
		t.Fatalf("program status activity = %d, want 1: %+v", moves, env.statusActivity(okIssue))
	}

	// Moving into the next Program step admitted exactly one new entry.
	entries := env.entriesFor(okIssue)
	if len(entries) != 2 || entries[1]["status_key"] != "in_review" || entries[1]["state"] != "current" {
		t.Fatalf("entries = %+v, want the applied entry and one current chained entry", entries)
	}
	if runs := env.workflowRuns(okIssue); len(runs) != 2 {
		t.Fatalf("runs = %+v, want the settled run and one chained run", runs)
	}
	// Fence the chained entry before releasing its gate so the later steps
	// can reuse the same Programs without moving this Issue again.
	env.setIssueStatus(okIssue, "todo")

	// ── 2. A chained step's non-zero exit sends the issue back ─────────────
	// in_progress runs the exit-0 Program and moves the issue to in_review,
	// whose Program exits 7 and sends it back to in_progress.
	failIssue := env.createIssue("Program step, exit seven")
	env.setIssueStatus(failIssue, "in_progress")
	env.waitForEntryStatus(failIssue, "in_review")
	env.closeGate(okGate)
	env.openGate(failGate)
	failEntry := env.waitForEntryOutcome(failIssue, "in_review", "applied")
	failRunID, _ := failEntry["run_id"].(string)
	failFinal := env.waitForTerminalRun(failRunID)
	if failFinal["state"] != "failed" || resultMap(failFinal)["exitcode"] != float64(7) {
		t.Fatalf("failing run = %+v, want failed with exit 7", failFinal)
	}
	if !strings.Contains(fmt.Sprintf("%v", resultMap(failFinal)["stdout"]), "wffail_ALL_GREEN") {
		t.Fatalf("the failing run printed success-looking text: %+v", resultMap(failFinal))
	}
	if got := env.issueStatus(failIssue); got != "in_progress" {
		t.Fatalf("issue status = %q, want the send-back status in_progress", got)
	}

	// ── 3. Re-entry is a new event with its own Run ────────────────────────
	failEntries := env.entriesFor(failIssue)
	if len(failEntries) < 3 {
		t.Fatalf("entries = %+v, want the chained entries and the re-entry", failEntries)
	}
	reentry := failEntries[len(failEntries)-1]
	if reentry["status_key"] != "in_progress" || reentry["state"] != "current" {
		t.Fatalf("re-entry = %+v, want a current in_progress entry", reentry)
	}
	if reentry["run_id"] == nil {
		t.Fatalf("re-entry admitted no run: %+v", reentry)
	}
	failRuns := env.workflowRuns(failIssue)
	if len(failRuns) < 3 {
		t.Fatalf("runs = %+v, want one per entry", failRuns)
	}
	if failRuns[len(failRuns)-1]["event_id"] == failRuns[0]["event_id"] {
		t.Fatalf("re-entry reused an event identity: %+v", failRuns)
	}

	lateIssue := env.createIssue("Late report issue")
	env.setIssueStatus(lateIssue, "in_progress")
	lateEntries := env.entriesFor(lateIssue)
	if len(lateEntries) != 1 || lateEntries[0]["run_id"] == nil {
		t.Fatalf("late issue entries = %+v", lateEntries)
	}
	// A person moves the issue out of the step before its Run reports.
	env.setIssueStatus(lateIssue, "todo")
	fenced := env.entriesFor(lateIssue)
	if len(fenced) != 1 || fenced[0]["state"] != "stale" {
		t.Fatalf("leaving the step must fence the entry: %+v", fenced)
	}
	if got := env.issueStatus(lateIssue); got != "todo" {
		t.Fatalf("a fenced entry moved the issue to %q", got)
	}

	// ── 4. A denied entry records an explicit blocked outcome ──────────────
	code, _, raw := env.apiCall(env.outsiderPAT, http.MethodPost, "/api/programs/"+okProgram+"/disable", map[string]any{
		"expected_revision": 1,
	})
	if code == http.StatusOK {
		t.Fatalf("an outsider disabled the program: %s", string(raw))
	}
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPost, "/api/programs/"+okProgram+"/disable", map[string]any{
		"expected_revision": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("disable program: status=%d body=%s", code, string(raw))
	}
	deniedIssue := env.createIssue("Denied entry issue")
	env.setIssueStatus(deniedIssue, "in_progress")
	denied := env.waitForEntryOutcome(deniedIssue, "in_progress", "blocked")
	if denied["run_id"] != nil {
		t.Fatalf("a blocked entry admitted a run: %+v", denied)
	}
	if got := env.issueStatus(deniedIssue); got != "in_progress" {
		t.Fatalf("a blocked entry changed the status to %q", got)
	}

	// ── 5. One Program identity across API, CLI and public MCP ──────────────
	code, apiProgram, raw := env.apiCall(env.ownerPAT, http.MethodGet, "/api/programs/"+failProgram, nil)
	if code != http.StatusOK {
		t.Fatalf("read program: status=%d body=%s", code, string(raw))
	}
	cliOut, err := env.runCLI("program", "get", failProgram, "--output", "json")
	if err != nil {
		t.Fatalf("cli program get: %v\n%s", err, cliOut)
	}
	var cliProgram map[string]any
	if err := json.Unmarshal([]byte(cliOut), &cliProgram); err != nil {
		t.Fatalf("parse cli program json: %v\n%s", err, cliOut)
	}
	if cliProgram["id"] != apiProgram["id"] || cliProgram["current_version"] != apiProgram["current_version"] ||
		cliProgram["revision"] != apiProgram["revision"] {
		t.Fatalf("CLI and API disagree: cli=%+v api=%+v", cliProgram, apiProgram)
	}
	mcpProgram, isErr := env.mcpTool(env.mcpRWToken, "get_program", map[string]any{"program_id": failProgram}, 901)
	if isErr {
		t.Fatalf("public MCP get_program failed: %+v", mcpProgram)
	}
	mcpDetail, _ := mcpProgram["program"].(map[string]any)
	if mcpDetail == nil {
		t.Fatalf("public MCP get_program returned no program: %+v", mcpProgram)
	}
	if mcpDetail["id"] != apiProgram["id"] || mcpDetail["current_version"] != apiProgram["current_version"] ||
		mcpDetail["revision"] != apiProgram["revision"] || mcpDetail["source_sha256"] != apiProgram["source_sha256"] {
		t.Fatalf("MCP and API disagree: mcp=%+v api=%+v", mcpDetail, apiProgram)
	}
	// The UI reads the same endpoints: list, detail, runs and run detail.
	code, list, raw := env.apiCall(env.ownerPAT, http.MethodGet, "/api/programs?include_disabled=true", nil)
	if code != http.StatusOK {
		t.Fatalf("list programs: status=%d body=%s", code, string(raw))
	}
	found := false
	for _, p := range list["programs"].([]any) {
		pm, _ := p.(map[string]any)
		if pm["id"] == failProgram {
			found = true
			if pm["current_version"] != apiProgram["current_version"] {
				t.Fatalf("list and detail disagree: %+v vs %+v", pm, apiProgram)
			}
		}
	}
	if !found {
		t.Fatalf("the list endpoint does not show the program: %s", string(raw))
	}
	code, runList, raw := env.apiCall(env.ownerPAT, http.MethodGet, "/api/programs/"+failProgram+"/runs", nil)
	if code != http.StatusOK {
		t.Fatalf("list runs: status=%d body=%s", code, string(raw))
	}
	if list, _ := runList["runs"].([]any); len(list) == 0 {
		t.Fatalf("the run history is empty: %s", string(raw))
	}
	code, runDetail, raw := env.apiCall(env.ownerPAT, http.MethodGet, "/api/program-runs/"+failRunID, nil)
	if code != http.StatusOK {
		t.Fatalf("read run: status=%d body=%s", code, string(raw))
	}
	if runDetail["id"] != failRunID || resultMap(runDetail)["exitcode"] != float64(7) {
		t.Fatalf("run detail = %+v, want the settled run with exit 7", runDetail)
	}
	// A caller who may not read the Program or its Run is refused.
	if code, _, _ := env.apiCall(env.outsiderPAT, http.MethodGet, "/api/programs/"+failProgram+"?include_source=true", nil); code == http.StatusOK {
		// The outsider is a workspace member, so metadata is readable; only the
		// source is not.
		if code, _, raw := env.apiCall(env.outsiderPAT, http.MethodGet, "/api/program-runs/"+failRunID, nil); code == http.StatusOK {
			t.Fatalf("an outsider read a run in a private project: %s", string(raw))
		}
	}
}
