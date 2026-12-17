package handler

import (
	"net/http"
	"testing"

	"github.com/google/uuid"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Program workflow drain: durable recovery, refused moves and missing targets.

func (f *programWorkflowFixture) settleRunDirectly(t *testing.T, runID string, state string, exit *int, reason string) {
	t.Helper()
	var code any
	if exit != nil {
		code = *exit
	}
	if _, err := testPool.Exec(t.Context(), `
		UPDATE program_run
		SET state = $2, result_exitcode = $3, result_reason = $4, finished_at = now(), updated_at = now()
		WHERE id = $1
	`, runID, state, code, reason); err != nil {
		t.Fatalf("settle run directly: %v", err)
	}
}

func (f *programWorkflowFixture) enterStep(t *testing.T, issueID string) db.ProgramWorkflowEntry {
	t.Helper()
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("enter program step: %d %s", rec.Code, rec.Body.String())
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	return entries[0]
}

// Task 3.1: a Run that settled before its transition was drained is resolved
// by the durable drain, and a target the workflow no longer lists is refused.
func TestProgramWorkflowDrainRecoversAndRefusesUnlistedTargets(t *testing.T) {
	f := newProgramWorkflowFixture(t)

	// A Run that reached a terminal state without its transition being
	// drained — a restart between settlement and the drain — still moves the
	// issue when the drain runs.
	issueID := f.issueInProject(t, "drained issue")
	entry := f.enterStep(t, issueID)
	f.settleRunDirectly(t, uuid.UUID(entry.RunID.Bytes).String(), "succeeded", intPtr(0), "")
	moved, err := f.h.DrainProgramWorkflowTransitions(t.Context())
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if moved != 1 {
		t.Fatalf("drain moved %d entries, want 1", moved)
	}
	if got := f.issueStatus(t, issueID); got != "in_review" {
		t.Fatalf("drained issue status = %q, want in_review", got)
	}

	// A target the workflow no longer lists is refused with the workflow's own
	// rejection, and the entry records it.
	refusedIssue := f.issueInProject(t, "refused issue")
	refusedEntry := f.enterStep(t, refusedIssue)
	f.settleRunDirectly(t, uuid.UUID(refusedEntry.RunID.Bytes).String(), "succeeded", intPtr(0), "")
	if rec := f.setHandoff(t, f.workflowID, "in_progress", f.ownerID, map[string]any{
		"handler": map[string]any{"type": "program", "id": f.progA.ID}, "next_status_key": "blocked",
	}); rec.Code != http.StatusOK {
		t.Fatalf("retarget step: %d %s", rec.Code, rec.Body.String())
	}
	// The entry keeps the binding it was admitted with, so the move it decides
	// is the one it pinned; a status the workflow dropped is refused instead.
	if _, err := testPool.Exec(t.Context(), `UPDATE program_workflow_entry SET next_status_key = 'retired_status' WHERE id = $1`, refusedEntry.ID); err != nil {
		t.Fatalf("pin a dropped target: %v", err)
	}
	if _, err := f.h.DrainProgramWorkflowTransitions(t.Context()); err != nil {
		t.Fatalf("drain refused target: %v", err)
	}
	if got := f.issueStatus(t, refusedIssue); got != "in_progress" {
		t.Fatalf("a refused target moved the issue to %q", got)
	}
	entries := f.entriesFor(t, refusedIssue)
	if len(entries) != 1 || entries[0].Outcome != "failed" || entries[0].Reason != "status_not_in_workflow" {
		t.Fatalf("refused entry = %+v, want an explicit workflow rejection", entries)
	}
}

// Task 3.1: a step that names no target for an outcome records an explicit
// failure and leaves the issue where it is.
func TestProgramWorkflowMissingTargetRecordsExplicitFailure(t *testing.T) {
	f := newProgramWorkflowFixture(t)
	wf := f.createWorkflow(t, "No Back "+uuid.NewString()[:8], []map[string]any{
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "program", "id": f.progA.ID}, "next_status_key": "in_review"},
		{"status_key": "in_review"},
		{"status_key": "blocked"},
	})
	f.setProjectWorkflow(t, f.projectID, wf.ID)

	issueID := f.issueInProject(t, "no back status issue")
	entry := f.enterStep(t, issueID)
	f.settleRunDirectly(t, uuid.UUID(entry.RunID.Bytes).String(), "failed", intPtr(7), "")
	if _, err := f.h.DrainProgramWorkflowTransitions(t.Context()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if got := f.issueStatus(t, issueID); got != "in_progress" {
		t.Fatalf("a missing send-back target moved the issue to %q", got)
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 || entries[0].Outcome != "failed" || entries[0].Reason != "no_back_status" {
		t.Fatalf("entry = %+v, want an explicit no_back_status failure", entries)
	}
}

// Task 3.3: a Run that loses its lease and expires never advances the issue.
func TestProgramWorkflowExpiredRunNeverAdvances(t *testing.T) {
	f := newProgramWorkflowFixture(t)
	issueID := f.issueInProject(t, "expired issue")
	entry := f.enterStep(t, issueID)
	if _, err := testPool.Exec(t.Context(), `
		UPDATE program_run
		SET state = 'running', start_consumed_at = now(), started_at = now(),
		    lease_expires_at = now() - interval '1 minute', execution_deadline_at = now() - interval '1 minute'
		WHERE id = $1
	`, entry.RunID); err != nil {
		t.Fatalf("age the run: %v", err)
	}
	expired, _, err := f.h.RecoverProgramRuns(t.Context())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if expired == 0 {
		t.Fatal("the overdue run was not expired")
	}
	if got := f.issueStatus(t, issueID); got != "in_progress" {
		t.Fatalf("an expired run moved the issue to %q", got)
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 || entries[0].Outcome != "failed" || entries[0].Reason != "expired" {
		t.Fatalf("entry = %+v, want an explicit expired failure", entries)
	}
	runs := f.workflowRuns(t, issueID)
	if len(runs) != 1 || runs[0].State != "expired" || runs[0].ResultExitcode.Valid {
		t.Fatalf("run = %+v, want expired with a null exit code", runs)
	}
}

// Task 2.2: an entry with no single approved directory fails closed.
func TestProgramWorkflowEntryWithoutOneDirectoryFailsClosed(t *testing.T) {
	f := newProgramWorkflowFixture(t)

	// A second local_directory resource makes the binding ambiguous.
	secondDir := t.TempDir()
	refJSON := `{"daemon_id":"` + f.daemonID + `","local_path":"` + secondDir + `","execution_mode":"in_place"}`
	if _, err := testPool.Exec(t.Context(), `
		INSERT INTO project_resource (workspace_id, project_id, resource_type, resource_ref, label)
		VALUES ($1, $2, 'local_directory', $3, 'Second Repo')
	`, f.wsID, f.projectID, refJSON); err != nil {
		t.Fatalf("insert second resource: %v", err)
	}
	issueID := f.issueInProject(t, "ambiguous directory issue")
	rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"})
	if rec.Code != http.StatusOK {
		t.Fatalf("enter step: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, issueID); got != "in_progress" {
		t.Fatalf("a blocked entry changed the status to %q", got)
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 || entries[0].Outcome != "blocked" || entries[0].RunID.Valid {
		t.Fatalf("entry = %+v, want a blocked entry with no run", entries)
	}
	if got := len(f.workflowRuns(t, issueID)); got != 0 {
		t.Fatalf("an ambiguous directory admitted %d runs, want 0", got)
	}

	// A project with no directory at all fails closed the same way.
	if _, err := testPool.Exec(t.Context(), `DELETE FROM project_resource WHERE project_id = $1`, f.projectID); err != nil {
		t.Fatalf("remove resources: %v", err)
	}
	otherIssue := f.issueInProject(t, "no directory issue")
	rec = f.updateIssue(t, otherIssue, f.ownerID, map[string]any{"status": "in_progress"})
	if rec.Code != http.StatusOK {
		t.Fatalf("enter step without a directory: %d %s", rec.Code, rec.Body.String())
	}
	entries = f.entriesFor(t, otherIssue)
	if len(entries) != 1 || entries[0].Outcome != "blocked" {
		t.Fatalf("entry = %+v, want a blocked entry", entries)
	}
	if got := len(f.workflowRuns(t, otherIssue)); got != 0 {
		t.Fatalf("a project without a directory admitted %d runs, want 0", got)
	}
}
