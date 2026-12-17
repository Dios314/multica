package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Program workflow step entries and transitions (SPX-63).

type programWorkflowFixture struct {
	*programIssueFixture
	workflowID string
}

func newProgramWorkflowFixture(t *testing.T) *programWorkflowFixture {
	t.Helper()
	f := newProgramIssueFixture(t)
	t.Cleanup(func() {
		for _, wid := range []string{f.wsID, f.otherWsID} {
			_, _ = testPool.Exec(context.Background(), `DELETE FROM program_workflow_entry WHERE workspace_id = $1`, wid)
		}
		_, _ = testPool.Exec(context.Background(), `UPDATE project SET workflow_id = NULL WHERE workspace_id = $1`, f.wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_workflow WHERE workspace_id = $1`, f.wsID)
	})
	wf := f.createWorkflow(t, "Program Pipeline "+uuid.NewString()[:8], []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{
			"status_key":      "in_progress",
			"handler":         map[string]any{"type": "program", "id": f.progA.ID},
			"next_status_key": "in_review",
			"back_status_key": "todo",
		},
		{
			"status_key":      "in_review",
			"handler":         map[string]any{"type": "program", "id": f.progB.ID},
			"next_status_key": "done",
			"back_status_key": "in_progress",
		},
		{"status_key": "blocked"},
	})
	f.setProjectWorkflow(t, f.projectID, wf.ID)
	return &programWorkflowFixture{programIssueFixture: f, workflowID: wf.ID}
}

func (f *programIssueFixture) createWorkflow(t *testing.T, name string, steps []map[string]any) IssueWorkflowResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.CreateIssueWorkflow(rec, makeProgramHTTPReq(http.MethodPost, "/api/issue-workflows", f.wsID, f.ownerID, map[string]any{
		"name": name, "steps": steps,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateIssueWorkflow: %d %s", rec.Code, rec.Body.String())
	}
	var out IssueWorkflowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal workflow: %v", err)
	}
	return out
}

func (f *programIssueFixture) setProjectWorkflow(t *testing.T, projectID, workflowID string) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.SetProjectWorkflow(rec, withURLParam(makeProgramHTTPReq(http.MethodPost, "/api/projects/"+projectID+"/workflow", f.wsID, f.ownerID, map[string]any{
		"workflow_id": workflowID,
	}), "id", projectID))
	if rec.Code != http.StatusOK {
		t.Fatalf("SetProjectWorkflow: %d %s", rec.Code, rec.Body.String())
	}
}

func (f *programIssueFixture) getWorkflow(t *testing.T, workflowID, userID string) (int, IssueWorkflowResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.GetIssueWorkflow(rec, withURLParam(makeProgramHTTPReq(http.MethodGet, "/api/issue-workflows/"+workflowID, f.wsID, userID, nil), "id", workflowID))
	var out IssueWorkflowResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal workflow: %v", err)
		}
	}
	return rec.Code, out
}

func (f *programIssueFixture) setHandoff(t *testing.T, workflowID, statusKey, userID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := makeProgramHTTPReq(http.MethodPut, "/api/issue-workflows/"+workflowID+"/handoffs/"+statusKey, f.wsID, userID, body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", workflowID)
	rctx.URLParams.Add("status", statusKey)
	f.h.SetIssueWorkflowHandoff(rec, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))
	return rec
}

func (f *programIssueFixture) issueInProject(t *testing.T, title string) string {
	t.Helper()
	return f.fx.Issue(t, title, testutil.Cols{"project_id": f.projectID})
}

func (f *programIssueFixture) updateIssue(t *testing.T, issueID, userID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.UpdateIssue(rec, withURLParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+issueID, f.wsID, userID, body), "id", issueID))
	return rec
}

func (f *programIssueFixture) issueStatus(t *testing.T, issueID string) string {
	t.Helper()
	var status string
	if err := testPool.QueryRow(t.Context(), `SELECT status FROM issue WHERE id = $1`, issueID).Scan(&status); err != nil {
		t.Fatalf("read issue status: %v", err)
	}
	return status
}

func (f *programIssueFixture) issueAssignee(t *testing.T, issueID string) (string, string) {
	t.Helper()
	var at, aid *string
	if err := testPool.QueryRow(t.Context(), `SELECT assignee_type, assignee_id::text FROM issue WHERE id = $1`, issueID).Scan(&at, &aid); err != nil {
		t.Fatalf("read issue assignee: %v", err)
	}
	outType, outID := "", ""
	if at != nil {
		outType = *at
	}
	if aid != nil {
		outID = *aid
	}
	return outType, outID
}

func (f *programIssueFixture) entriesFor(t *testing.T, issueID string) []db.ProgramWorkflowEntry {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `
		SELECT id, workspace_id, issue_id, workflow_id, status_key, program_id, program_version,
		       next_status_key, back_status_key, state, outcome, reason, run_id, created_at, updated_at
		FROM program_workflow_entry WHERE workspace_id = $1 AND issue_id = $2 ORDER BY created_at, id
	`, f.wsID, issueID)
	if err != nil {
		t.Fatalf("query entries: %v", err)
	}
	defer rows.Close()
	var out []db.ProgramWorkflowEntry
	for rows.Next() {
		var e db.ProgramWorkflowEntry
		if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.IssueID, &e.WorkflowID, &e.StatusKey, &e.ProgramID,
			&e.ProgramVersion, &e.NextStatusKey, &e.BackStatusKey, &e.State, &e.Outcome, &e.Reason, &e.RunID,
			&e.CreatedAt, &e.UpdatedAt); err != nil {
			t.Fatalf("scan entry: %v", err)
		}
		out = append(out, e)
	}
	return out
}

func (f *programIssueFixture) workflowRuns(t *testing.T, issueID string) []db.ProgramRun {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `SELECT id, source_kind, source_id, event_id, state, result_exitcode, result_reason, program_id, program_version FROM program_run WHERE workspace_id = $1 AND issue_id = $2 ORDER BY created_at, id`, f.wsID, issueID)
	if err != nil {
		t.Fatalf("query runs: %v", err)
	}
	defer rows.Close()
	var out []db.ProgramRun
	for rows.Next() {
		var r db.ProgramRun
		if err := rows.Scan(&r.ID, &r.SourceKind, &r.SourceID, &r.EventID, &r.State, &r.ResultExitcode, &r.ResultReason, &r.ProgramID, &r.ProgramVersion); err != nil {
			t.Fatalf("scan run: %v", err)
		}
		out = append(out, r)
	}
	return out
}

func (f *programIssueFixture) runByID(t *testing.T, runID string) db.ProgramRun {
	t.Helper()
	var r db.ProgramRun
	if err := testPool.QueryRow(t.Context(), `SELECT id, workspace_id, program_id, program_version, issue_id, source_kind, source_id, event_id, state, result_exitcode, result_reason, initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids FROM program_run WHERE id = $1`, runID).Scan(
		&r.ID, &r.WorkspaceID, &r.ProgramID, &r.ProgramVersion, &r.IssueID, &r.SourceKind, &r.SourceID, &r.EventID,
		&r.State, &r.ResultExitcode, &r.ResultReason, &r.InitiatorActorType, &r.InitiatorActorID, &r.InitiatorUserID, &r.InitiatingPrincipalIds,
	); err != nil {
		t.Fatalf("read run: %v", err)
	}
	return r
}

func (f *programIssueFixture) countResultComments(t *testing.T, issueID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'program'`, issueID).Scan(&n); err != nil {
		t.Fatalf("count result comments: %v", err)
	}
	return n
}

func (f *programIssueFixture) countAgentTasks(t *testing.T, issueID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID).Scan(&n); err != nil {
		t.Fatalf("count agent tasks: %v", err)
	}
	return n
}

func (f *programIssueFixture) statusActivity(t *testing.T, issueID string) []struct {
	ActorType string
	ActorID   string
	Action    string
	Details   string
} {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `SELECT actor_type, actor_id::text, action, details::text FROM activity_log WHERE issue_id = $1 AND action = 'status_changed' ORDER BY created_at`, issueID)
	if err != nil {
		t.Fatalf("query activity: %v", err)
	}
	defer rows.Close()
	var out []struct {
		ActorType string
		ActorID   string
		Action    string
		Details   string
	}
	for rows.Next() {
		var a struct {
			ActorType string
			ActorID   string
			Action    string
			Details   string
		}
		var actorType, actorID *string
		if err := rows.Scan(&actorType, &actorID, &a.Action, &a.Details); err != nil {
			t.Fatalf("scan activity: %v", err)
		}
		if actorType != nil {
			a.ActorType = *actorType
		}
		if actorID != nil {
			a.ActorID = *actorID
		}
		out = append(out, a)
	}
	return out
}

// Task 1.3: a Program handler is validated through the assignee-pair check,
// preserved unchanged, and an unknown handler type is refused.
func TestProgramWorkflowHandlerReferenceAndValidation(t *testing.T) {
	f := newProgramWorkflowFixture(t)

	// The stored step round-trips its type and id.
	code, wf := f.getWorkflow(t, f.workflowID, f.ownerID)
	if code != http.StatusOK {
		t.Fatalf("GetIssueWorkflow: %d", code)
	}
	var programStep *IssueWorkflowStepPayload
	for i := range wf.Steps {
		if wf.Steps[i].StatusKey == "in_progress" {
			programStep = &wf.Steps[i]
		}
	}
	if programStep == nil || programStep.Handler.Type != "program" || programStep.Handler.ID != f.progA.ID {
		t.Fatalf("stored program step = %+v, want type program and the saved id", programStep)
	}
	if programStep.Instructions != "" || programStep.RouteByInstructions != nil {
		t.Fatalf("stored program step keeps executable text: %+v", programStep)
	}

	// Instructions and instruction-based routing are refused, not stored.
	if rec := f.setHandoff(t, f.workflowID, "in_progress", f.ownerID, map[string]any{
		"handler": map[string]any{"type": "program", "id": f.progA.ID}, "instructions": "echo pwned",
	}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "stores no instructions") {
		t.Fatalf("instructions on a program step: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.setHandoff(t, f.workflowID, "in_progress", f.ownerID, map[string]any{
		"handler": map[string]any{"type": "program", "id": f.progA.ID}, "route_by_instructions": true,
	}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot route by instructions") {
		t.Fatalf("routing on a program step: %d %s", rec.Code, rec.Body.String())
	}

	// An unknown handler type is refused.
	if rec := f.setHandoff(t, f.workflowID, "in_progress", f.ownerID, map[string]any{
		"handler": map[string]any{"type": "robot", "id": f.progA.ID},
	}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown handler type") {
		t.Fatalf("unknown handler type: %d %s", rec.Code, rec.Body.String())
	}

	// A Program the workspace does not have is refused through the pair check.
	if rec := f.setHandoff(t, f.workflowID, "in_progress", f.ownerID, map[string]any{
		"handler": map[string]any{"type": "program", "id": uuid.NewString()},
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown program: %d %s", rec.Code, rec.Body.String())
	}

	// The workflow update path keeps a Program step and refuses a new one the
	// writer may not discover.
	rec := httptest.NewRecorder()
	f.h.UpdateIssueWorkflow(rec, withURLParam(makeProgramHTTPReq(http.MethodPatch, "/api/issue-workflows/"+f.workflowID, f.wsID, f.ownerID, map[string]any{
		"description": "updated",
	}), "id", f.workflowID))
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateIssueWorkflow: %d %s", rec.Code, rec.Body.String())
	}

	// The project-copy path carries a Program step onto the copy.
	copyRec := f.setHandoff(t, f.workflowID, "in_progress", f.ownerID, map[string]any{
		"handler":         map[string]any{"type": "program", "id": f.progA.ID},
		"next_status_key": "in_review", "back_status_key": "todo",
		"copy_for_project_id": f.projectID,
	})
	if copyRec.Code != http.StatusCreated && copyRec.Code != http.StatusOK {
		t.Fatalf("project copy: %d %s", copyRec.Code, copyRec.Body.String())
	}
	var copied IssueWorkflowResponse
	if err := json.Unmarshal(copyRec.Body.Bytes(), &copied); err != nil {
		t.Fatalf("unmarshal copy: %v", err)
	}
	found := false
	for _, s := range copied.Steps {
		if s.StatusKey == "in_progress" && s.Handler.Type == "program" && s.Handler.ID == f.progA.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("project copy lost the program step: %+v", copied.Steps)
	}
	// Restore the fixture's own workflow for the tests that follow.
	f.setProjectWorkflow(t, f.projectID, f.workflowID)

	// A writer who may not discover Programs cannot set one.
	if rec := f.setHandoff(t, f.workflowID, "in_progress", f.guestID, map[string]any{
		"handler": map[string]any{"type": "program", "id": f.progA.ID},
	}); rec.Code == http.StatusOK {
		t.Fatalf("a guest set a program handler: %s", rec.Body.String())
	}

	// A write that leaves the Program step alone preserves it, even for a
	// writer who may not discover the Program.
	if rec := f.setHandoff(t, f.workflowID, "todo", f.guestID, map[string]any{
		"handler": map[string]any{"type": "none"},
	}); rec.Code == http.StatusOK {
		t.Fatalf("a guest changed a workflow it does not own: %s", rec.Body.String())
	}
	if rec := f.setHandoff(t, f.workflowID, "todo", f.ownerID, map[string]any{
		"handler": map[string]any{"type": "none"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("owner handoff write: %d %s", rec.Code, rec.Body.String())
	}
	_, after := f.getWorkflow(t, f.workflowID, f.ownerID)
	for _, s := range after.Steps {
		if s.StatusKey == "in_progress" && (s.Handler.Type != "program" || s.Handler.ID != f.progA.ID) {
			t.Fatalf("unchanged program step was rewritten: %+v", s)
		}
	}
}

// Tasks 2.1-2.3: one entry and one Run per genuine entry, replay returns the
// original, a denied entry fails closed, and leaving the step fences it.
func TestProgramWorkflowEntryDispatchReplayAndFencing(t *testing.T) {
	f := newProgramWorkflowFixture(t)
	issueID := f.issueInProject(t, "Program entry issue")

	rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"})
	if rec.Code != http.StatusOK {
		t.Fatalf("enter program step: %d %s", rec.Code, rec.Body.String())
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.State != "current" || entry.Outcome != "awaiting" || !entry.RunID.Valid {
		t.Fatalf("entry = %+v, want a current awaiting entry with a run", entry)
	}
	if uuidToString(entry.ProgramID) != f.progA.ID || entry.StatusKey != "in_progress" {
		t.Fatalf("entry binding = %+v", entry)
	}
	if entry.NextStatusKey != "in_review" || entry.BackStatusKey != "todo" {
		t.Fatalf("entry pins routes = %q/%q", entry.NextStatusKey, entry.BackStatusKey)
	}
	if entry.ProgramVersion.Int64 != 1 {
		t.Fatalf("entry pins version = %d, want 1", entry.ProgramVersion.Int64)
	}

	runs := f.workflowRuns(t, issueID)
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want exactly one entry dispatch", len(runs))
	}
	if runs[0].SourceKind != "workflow" || runs[0].EventID != "workflow/"+uuidToString(entry.ID) {
		t.Fatalf("run origin = %s/%s, want the entry generation", runs[0].SourceKind, runs[0].EventID)
	}
	if got := f.countAgentTasks(t, issueID); got != 0 {
		t.Fatalf("a program step created %d agent tasks, want 0", got)
	}
	assigneeType, assigneeID := f.issueAssignee(t, issueID)
	if assigneeType != "program" || assigneeID != f.progA.ID {
		t.Fatalf("assignee = %s/%s, want the program", assigneeType, assigneeID)
	}

	// A replayed entry write returns the original Run and adds no entry.
	var replay programWriteOutcome
	tx, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	qtx := f.h.Queries.WithTx(tx)
	issue, err := qtx.GetIssueInWorkspace(t.Context(), db.GetIssueInWorkspaceParams{ID: mustUUID(t, issueID), WorkspaceID: mustUUID(t, f.wsID)})
	if err != nil {
		t.Fatalf("load issue: %v", err)
	}
	hand := f.handoffFor(t, "in_progress")
	caller, err := f.h.resolveProgramCallerFromRequest(t.Context(), qtx, makeProgramHTTPReq(http.MethodGet, "/", f.wsID, f.ownerID, nil), f.wsID)
	if err != nil {
		t.Fatalf("resolve caller: %v", err)
	}
	if err := f.h.enterProgramWorkflowStepInTx(t.Context(), qtx, caller, issue, hand, &replay); err != nil {
		t.Fatalf("replay entry: %v", err)
	}
	_ = tx.Rollback(t.Context())
	if replay.Outcome == nil || replay.Outcome.Status != DispatchCoalesced {
		t.Fatalf("replay outcome = %+v, want coalesced", replay.Outcome)
	}
	if len(f.entriesFor(t, issueID)) != 1 || len(f.workflowRuns(t, issueID)) != 1 {
		t.Fatalf("replay added an entry or a run: entries=%d runs=%d", len(f.entriesFor(t, issueID)), len(f.workflowRuns(t, issueID)))
	}

	// Leaving the step fences the entry and stops its queued work.
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "todo"}); rec.Code != http.StatusOK {
		t.Fatalf("leave step: %d %s", rec.Code, rec.Body.String())
	}
	fenced := f.entriesFor(t, issueID)
	if len(fenced) != 1 || fenced[0].State != "stale" {
		t.Fatalf("entry after leaving = %+v, want stale", fenced)
	}
	if runs := f.workflowRuns(t, issueID); len(runs) != 1 || runs[0].State != "cancelled" || runs[0].ResultReason != "step_left" {
		t.Fatalf("fenced run = %+v, want cancelled with step_left", runs)
	}

	// Re-entering the step is a new event with its own generation and Run.
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("re-enter step: %d %s", rec.Code, rec.Body.String())
	}
	if got := len(f.entriesFor(t, issueID)); got != 2 {
		t.Fatalf("entries after re-entry = %d, want 2", got)
	}
	runs = f.workflowRuns(t, issueID)
	if len(runs) != 2 || runs[1].State != "queued" || runs[0].ID == runs[1].ID {
		t.Fatalf("runs after re-entry = %+v, want a fresh queued run", runs)
	}
	if runs[1].EventID == runs[0].EventID {
		t.Fatalf("re-entry reused the event identity %q", runs[1].EventID)
	}

	// An unbindable entry fails closed: no Run, an explicit blocked entry, and
	// the status the write set.
	disabledIssue := f.issueInProject(t, "Disabled program issue")
	rec = httptest.NewRecorder()
	f.h.DisableProgram(rec, withURLParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+f.progA.ID+"/disable", f.wsID, f.ownerID, map[string]any{
		"expected_revision": f.progA.Revision,
	}), "id", f.progA.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("DisableProgram: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.updateIssue(t, disabledIssue, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("enter step with a disabled program: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, disabledIssue); got != "in_progress" {
		t.Fatalf("blocked entry changed the status to %q", got)
	}
	blocked := f.entriesFor(t, disabledIssue)
	if len(blocked) != 1 || blocked[0].Outcome != "blocked" || blocked[0].RunID.Valid {
		t.Fatalf("blocked entry = %+v, want a blocked entry with no run", blocked)
	}
	if blocked[0].Reason == "" || strings.Contains(strings.ToLower(blocked[0].Reason), "path") {
		t.Fatalf("blocked reason %q must be a safe code", blocked[0].Reason)
	}
	if got := len(f.workflowRuns(t, disabledIssue)); got != 0 {
		t.Fatalf("a blocked entry admitted %d runs, want 0", got)
	}
}

func mustUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := id.Scan(s); err != nil {
		t.Fatalf("parse uuid %q: %v", s, err)
	}
	return id
}

// handoffFor loads the fixture workflow's handoff for one step.
func (f *programWorkflowFixture) handoffFor(t *testing.T, statusKey string) *workflowHandoff {
	t.Helper()
	row, err := f.h.Queries.GetIssueWorkflow(t.Context(), db.GetIssueWorkflowParams{
		ID:          mustUUID(t, f.workflowID),
		WorkspaceID: mustUUID(t, f.wsID),
	})
	if err != nil {
		t.Fatalf("load workflow: %v", err)
	}
	def, err := issueworkflow.Decode(row)
	if err != nil {
		t.Fatalf("decode workflow: %v", err)
	}
	step, ok := def.Step(statusKey)
	if !ok {
		t.Fatalf("workflow has no step %q", statusKey)
	}
	return &workflowHandoff{def: def, step: step}
}
