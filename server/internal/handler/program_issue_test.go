package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

type programIssueFixture struct {
	fx         *testutil.Fixture
	h          *Handler
	wsID       string
	otherWsID  string
	ownerID    string
	memberID   string
	guestID    string
	projectID  string
	resourceID string
	daemonID   string
	dirPath    string
	progA      ProgramDetailResponse
	progB      ProgramDetailResponse
}

func newProgramIssueFixture(t *testing.T) *programIssueFixture {
	t.Helper()
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	wsID := fx.Workspace(t, "Prog Issue WS", "prog-iss-"+uuid.NewString()[:8])
	otherWsID := fx.Workspace(t, "Other Prog WS", "prog-oth-"+uuid.NewString()[:8])
	ownerID := fx.User(t, "Owner", "powner-"+uuid.NewString()+"@example.test")
	memberID := fx.User(t, "Member", "pmember-"+uuid.NewString()+"@example.test")
	guestID := fx.User(t, "Guest", "pguest-"+uuid.NewString()+"@example.test")
	fx.Member(t, wsID, ownerID, "owner")
	fx.Member(t, wsID, memberID, "member")
	fx.Member(t, wsID, guestID, "guest")
	fx.Member(t, otherWsID, ownerID, "owner")
	fx = testutil.New(testPool, wsID, ownerID)

	t.Cleanup(func() {
		for _, wid := range []string{wsID, otherWsID} {
			_, _ = testPool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id = $1`, wid)
			_, _ = testPool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id = $1`, wid)
			_, _ = testPool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id = $1`, wid)
			_, _ = testPool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id = $1`, wid)
			_, _ = testPool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id = $1`, wid)
		}
	})

	h := cloneHandlerWithProgramCodec(newTestProgramCodec(t))
	projectID := fx.Project(t, "Program Project")
	dirPath := t.TempDir()
	daemonID := "daemon-prog-issue-" + uuid.NewString()[:8]

	refJSON, _ := json.Marshal(map[string]any{
		"daemon_id":      daemonID,
		"local_path":     dirPath,
		"execution_mode": "in_place",
	})
	var resourceID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO project_resource (workspace_id, project_id, resource_type, resource_ref, label)
		VALUES ($1, $2, 'local_directory', $3, 'Main Repo')
		RETURNING id::text
	`, wsID, projectID, string(refJSON)).Scan(&resourceID); err != nil {
		t.Fatalf("insert project_resource: %v", err)
	}

	// Register daemon owned by ownerID and shared with memberID.
	rec := httptest.NewRecorder()
	h.RegisterProgramDaemon(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/register", wsID, ownerID, map[string]any{
		"workspace_id":           wsID,
		"daemon_id":              daemonID,
		"bash_supported":         true,
		"visibility":             "private",
		"shared_with":            []string{memberID},
		"authorized_directories": []string{dirPath},
	}), ownerID))
	if rec.Code != http.StatusOK {
		t.Fatalf("RegisterProgramDaemon: %d %s", rec.Code, rec.Body.String())
	}

	createProg := func(name, script string) ProgramDetailResponse {
		r := httptest.NewRecorder()
		h.CreateProgram(r, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, ownerID, map[string]any{
			"name": name, "kind": "bash", "script": script,
		}))
		if r.Code != http.StatusCreated {
			t.Fatalf("CreateProgram(%s): %d %s", name, r.Code, r.Body.String())
		}
		var out ProgramDetailResponse
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal program: %v", err)
		}
		return out
	}

	return &programIssueFixture{
		fx:         fx,
		h:          h,
		wsID:       wsID,
		otherWsID:  otherWsID,
		ownerID:    ownerID,
		memberID:   memberID,
		guestID:    guestID,
		projectID:  projectID,
		resourceID: resourceID,
		daemonID:   daemonID,
		dirPath:    dirPath,
		progA:      createProg("BashA", "echo from-A\n"),
		progB:      createProg("BashB", "echo from-B\n"),
	}
}

func (f *programIssueFixture) countRunsForIssue(t *testing.T, issueID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM program_run WHERE workspace_id = $1 AND issue_id = $2`, f.wsID, issueID).Scan(&n); err != nil {
		t.Fatalf("count program_run: %v", err)
	}
	return n
}

func (f *programIssueFixture) claimRun(t *testing.T, claimReqID string) (int, ClaimProgramRunResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.ClaimProgramRun(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/claim", f.wsID, f.ownerID, map[string]any{
		"daemon_id":        f.daemonID,
		"workspace_ids":    []string{f.wsID},
		"bash_supported":   true,
		"claim_request_id": claimReqID,
	}), f.ownerID))
	var out ClaimProgramRunResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal claim: %v", err)
		}
	}
	return rec.Code, out
}

func (f *programIssueFixture) startRun(t *testing.T, grant ClaimProgramRunResponse) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.StartProgramRun(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/start", f.wsID, f.ownerID, map[string]any{
		"workspace_id": f.wsID,
		"daemon_id":    f.daemonID,
		"claim_id":     grant.ClaimID,
		"lease_token":  grant.LeaseToken,
	}), f.ownerID), "id", grant.RunID))
	return rec
}

func (f *programIssueFixture) submitResult(t *testing.T, grant ClaimProgramRunResponse, stdout, stderr string, exitCode *int, normal bool, abnormalReason string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", f.wsID, f.ownerID, map[string]any{
		"workspace_id":        f.wsID,
		"daemon_id":           f.daemonID,
		"claim_id":            grant.ClaimID,
		"lease_token":         grant.LeaseToken,
		"stdout":              stdout,
		"stderr":              stderr,
		"exitcode":            exitCode,
		"terminated_normally": normal,
		"abnormal_reason":     abnormalReason,
	}), f.ownerID), "id", grant.RunID))
	return rec
}

// Task 1.3: Transactional shared admission — rollback, concurrent replay, conflict, pinned version across edits.
func TestProgramSharedTransactionalAdmissionRollbackReplayAndPinning(t *testing.T) {
	f := newProgramIssueFixture(t)
	ctx := t.Context()

	// Create a plain issue to link runs against.
	issueID := f.fx.Issue(t, "Shared Admission Issue", testutil.Cols{"project_id": f.projectID})
	wsUUID, _ := util.ParseUUID(f.wsID)
	issUUID, _ := util.ParseUUID(issueID)
	projUUID, _ := util.ParseUUID(f.projectID)
	resUUID, _ := util.ParseUUID(f.resourceID)
	progAUUID, _ := util.ParseUUID(f.progA.ID)
	progBUUID, _ := util.ParseUUID(f.progB.ID)
	ownerUUID, _ := util.ParseUUID(f.ownerID)

	// 1. Atomic rollback: admit inside a tx that rolls back -> zero rows persisted.
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	qtx := f.h.Queries.WithTx(tx)
	_, replayed, err := f.h.AdmitProgramRunWithQueries(ctx, qtx, AdmitProgramRunInput{
		WorkspaceID: wsUUID, ProgramID: progAUUID, ProjectID: projUUID, ProjectResourceID: resUUID,
		SourceKind: "issue", SourceID: issueID, EventID: "assign/rolled-back", IssueID: issUUID,
		ActorType: "member", ActorID: ownerUUID, UserID: ownerUUID, Principals: []pgtype.UUID{ownerUUID},
	})
	if err != nil || replayed {
		t.Fatalf("admit before rollback: replayed=%v err=%v", replayed, err)
	}
	_ = tx.Rollback(ctx)
	if got := f.countRunsForIssue(t, issueID); got != 0 {
		t.Fatalf("rolled-back admission leaked %d runs, want 0", got)
	}

	// 2. Concurrent replay on the exact same origin event inside separate transactions yields one Run.
	eventID := "assign/" + uuid.NewString()
	const workers = 6
	var wg sync.WaitGroup
	runIDs := make([]string, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rtx, bErr := testPool.Begin(ctx)
			if bErr != nil {
				errs[idx] = bErr
				return
			}
			defer rtx.Rollback(ctx)
			run, _, aErr := f.h.AdmitProgramRunWithQueries(ctx, f.h.Queries.WithTx(rtx), AdmitProgramRunInput{
				WorkspaceID: wsUUID, ProgramID: progAUUID, ProjectID: projUUID, ProjectResourceID: resUUID,
				SourceKind: "issue", SourceID: issueID, EventID: eventID, IssueID: issUUID,
				ActorType: "member", ActorID: ownerUUID, UserID: ownerUUID, Principals: []pgtype.UUID{ownerUUID},
			})
			if aErr != nil {
				errs[idx] = aErr
				return
			}
			if cErr := rtx.Commit(ctx); cErr != nil {
				errs[idx] = cErr
				return
			}
			runIDs[idx] = uuidToString(run.ID)
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent worker %d failed: %v", i, e)
		}
		if runIDs[i] == "" || runIDs[i] != runIDs[0] {
			t.Fatalf("worker %d got run %q, want %q", i, runIDs[i], runIDs[0])
		}
	}
	if got := f.countRunsForIssue(t, issueID); got != 1 {
		t.Fatalf("concurrent replay created %d runs, want 1", got)
	}

	// 3. Edit Program A script to v2; replaying the same event STILL returns original Run pinned to v1.
	updRec := httptest.NewRecorder()
	f.h.UpdateProgram(updRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+f.progA.ID, f.wsID, f.ownerID, map[string]any{
		"expected_revision": 1, "script": "echo from-A-v2\n",
	}), "id", f.progA.ID))
	if updRec.Code != http.StatusOK {
		t.Fatalf("UpdateProgram v2: %d %s", updRec.Code, updRec.Body.String())
	}
	tx2, _ := testPool.Begin(ctx)
	defer tx2.Rollback(ctx)
	replayedRun, wasReplayed, err := f.h.AdmitProgramRunWithQueries(ctx, f.h.Queries.WithTx(tx2), AdmitProgramRunInput{
		WorkspaceID: wsUUID, ProgramID: progAUUID, ProjectID: projUUID, ProjectResourceID: resUUID,
		SourceKind: "issue", SourceID: issueID, EventID: eventID, IssueID: issUUID,
		ActorType: "member", ActorID: ownerUUID, UserID: ownerUUID, Principals: []pgtype.UUID{ownerUUID},
	})
	if err != nil || !wasReplayed || uuidToString(replayedRun.ID) != runIDs[0] || replayedRun.ProgramVersion != 1 {
		t.Fatalf("replay after v2 edit: run=%s ver=%d replayed=%v err=%v", uuidToString(replayedRun.ID), replayedRun.ProgramVersion, wasReplayed, err)
	}

	// 4. Conflicting target on the same event inside an enclosing tx returns 409 without aborting tx!
	_, _, conflictErr := f.h.AdmitProgramRunWithQueries(ctx, f.h.Queries.WithTx(tx2), AdmitProgramRunInput{
		WorkspaceID: wsUUID, ProgramID: progBUUID, ProjectID: projUUID, ProjectResourceID: resUUID,
		SourceKind: "issue", SourceID: issueID, EventID: eventID, IssueID: issUUID,
		ActorType: "member", ActorID: ownerUUID, UserID: ownerUUID, Principals: []pgtype.UUID{ownerUUID},
	})
	var pe *programHTTPError
	if !errors.As(conflictErr, &pe) || pe.status != http.StatusConflict || pe.code != "event_target_conflict" {
		t.Fatalf("expected 409 event_target_conflict, got %v", conflictErr)
	}
	// Enclosing transaction is still healthy after conflict.
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("enclosing tx should remain committable after replay conflict: %v", err)
	}
}

// Task 1.4 & 2.1: Authority, binding denials, Issue create/update/reassign/clear/no-op/suppress/batch/preview.
func TestProgramIssueAssignmentAuthorityLifecycleBatchAndPreview(t *testing.T) {
	f := newProgramIssueFixture(t)

	// Guest cannot assign a Program (AC05).
	rec := httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.guestID, map[string]any{
		"title": "Guest attempt", "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest assign program: status=%d want 403 (%s)", rec.Code, rec.Body.String())
	}

	// Foreign workspace Program ID is rejected cleanly (concealed 404).
	recForeignProg := httptest.NewRecorder()
	f.h.CreateProgram(recForeignProg, makeProgramHTTPReq(http.MethodPost, "/api/programs", f.otherWsID, f.ownerID, map[string]any{
		"name": "ForeignProg", "kind": "bash", "script": "echo foreign",
	}))
	var foreignProg ProgramDetailResponse
	_ = json.Unmarshal(recForeignProg.Body.Bytes(), &foreignProg)

	rec = httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "Foreign prog attempt", "project_id": f.projectID, "assignee_type": "program", "assignee_id": foreignProg.ID,
	}))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign program assign: status=%d want 404 (%s)", rec.Code, rec.Body.String())
	}

	// Malformed UUID -> 400.
	rec = httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "Malformed id", "project_id": f.projectID, "assignee_type": "program", "assignee_id": "not-a-uuid",
	}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed assignee_id: status=%d want 400", rec.Code)
	}

	// Issue with no project -> 409 and NO Issue created (AC01, AC06).
	rec = httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "No project issue", "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("no-project program assign: status=%d want 409 (%s)", rec.Code, rec.Body.String())
	}

	// Project with 2 local_directory resources (even if 1 is malformed!) -> 409 ambiguous_project_resource (AC06).
	ambigProj := f.fx.Project(t, "Ambig Project")
	ref1, _ := json.Marshal(map[string]any{"daemon_id": f.daemonID, "local_path": f.dirPath, "execution_mode": "in_place"})
	_, _ = testPool.Exec(t.Context(), `INSERT INTO project_resource (workspace_id, project_id, resource_type, resource_ref, label) VALUES ($1, $2, 'local_directory', $3, 'Dir1'), ($1, $2, 'local_directory', '{malformed', 'Dir2')`, f.wsID, ambigProj, string(ref1))
	rec = httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "Ambig dir issue", "project_id": ambigProj, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("ambiguous local_directory assign: status=%d want 409 (%s)", rec.Code, rec.Body.String())
	}

	// Unshared member on a private daemon cannot assign (AC05, AC06).
	unsharedID := f.fx.User(t, "Unshared", "unshared-"+uuid.NewString()+"@example.test")
	f.fx.Member(t, f.wsID, unsharedID, "member")
	rec = httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, unsharedID, map[string]any{
		"title": "Unshared member attempt", "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unshared member assign: status=%d want 403 (%s)", rec.Code, rec.Body.String())
	}

	// Preview create for eligible Program A vs blocked unshared member -> zero runs created!
	prevRec := httptest.NewRecorder()
	f.h.PreviewIssueTrigger(prevRec, makeProgramHTTPReq(http.MethodPost, "/api/issues/preview-trigger", f.wsID, f.memberID, map[string]any{
		"is_create": true, "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("PreviewIssueTrigger create: %d %s", prevRec.Code, prevRec.Body.String())
	}
	var prevResp IssueTriggerPreviewResponse
	_ = json.Unmarshal(prevRec.Body.Bytes(), &prevResp)
	if len(prevResp.Programs) != 1 || prevResp.Programs[0].ProgramID != f.progA.ID || prevResp.TotalCount != 1 {
		t.Fatalf("unexpected create preview: %+v", prevResp)
	}
	prevBlocked := httptest.NewRecorder()
	f.h.PreviewIssueTrigger(prevBlocked, makeProgramHTTPReq(http.MethodPost, "/api/issues/preview-trigger", f.wsID, unsharedID, map[string]any{
		"is_create": true, "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	var prevBlockedResp IssueTriggerPreviewResponse
	_ = json.Unmarshal(prevBlocked.Body.Bytes(), &prevBlockedResp)
	if len(prevBlockedResp.Programs) != 0 || len(prevBlockedResp.Blocked) != 1 || prevBlockedResp.Blocked[0].ReasonCode != ReasonInvocationNotAllowed {
		t.Fatalf("expected blocked preview for unshared member: %+v", prevBlockedResp)
	}

	// AC01: Create assigned to A -> Run 1; unrelated edit / same pair / status-only -> 0 new runs;
	// reassign to B -> Run 2; clear -> 0 new runs; assign A again -> Run 3!
	rec = httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.memberID, map[string]any{
		"title": "AC01 Lifecycle", "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateIssue(A): %d %s", rec.Code, rec.Body.String())
	}
	var created CreateIssueResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.AssigneeType == nil || *created.AssigneeType != "program" || created.AssigneeID == nil || *created.AssigneeID != f.progA.ID {
		t.Fatalf("unexpected created assignee: %+v", created)
	}
	if created.ProgramRunID == nil || *created.ProgramRunID == "" || created.RunOutcome == nil || created.RunOutcome.Status != DispatchQueued {
		t.Fatalf("expected admitted program_run_id on create: %+v", created)
	}
	run1 := *created.ProgramRunID
	if got := f.countRunsForIssue(t, created.ID); got != 1 {
		t.Fatalf("runs after create(A) = %d, want 1", got)
	}

	// Unrelated field edit, status-only change, and same-pair write start NO new Program Run.
	for _, patch := range []map[string]any{
		{"priority": "high"},
		{"status": "in_progress"},
		{"assignee_type": "program", "assignee_id": f.progA.ID},
	} {
		r := httptest.NewRecorder()
		f.h.UpdateIssue(r, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, patch), "id", created.ID))
		if r.Code != http.StatusOK {
			t.Fatalf("UpdateIssue(%v): %d %s", patch, r.Code, r.Body.String())
		}
		var u IssueResponse
		_ = json.Unmarshal(r.Body.Bytes(), &u)
		if u.ProgramRunID != nil {
			t.Fatalf("no-op/unrelated update %v unexpectedly admitted run %s", patch, *u.ProgramRunID)
		}
	}
	if got := f.countRunsForIssue(t, created.ID); got != 1 {
		t.Fatalf("runs after no-op/unrelated updates = %d, want 1", got)
	}

	// Reassign to Program B -> Run 2.
	rec = httptest.NewRecorder()
	f.h.UpdateIssue(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, map[string]any{
		"assignee_type": "program", "assignee_id": f.progB.ID,
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateIssue(B): %d %s", rec.Code, rec.Body.String())
	}
	var updB IssueResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &updB)
	if updB.ProgramRunID == nil || *updB.ProgramRunID == run1 {
		t.Fatalf("expected distinct run for B, got %+v", updB.ProgramRunID)
	}
	run2 := *updB.ProgramRunID

	// Clear assignee -> 0 new runs.
	rec = httptest.NewRecorder()
	f.h.UpdateIssue(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, map[string]any{
		"assignee_type": nil, "assignee_id": nil,
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateIssue(clear): %d %s", rec.Code, rec.Body.String())
	}
	if got := f.countRunsForIssue(t, created.ID); got != 2 {
		t.Fatalf("runs after clear = %d, want 2", got)
	}

	// Assign A again with suppress_run=true -> stores A, admits 0 runs, reports deferred.
	rec = httptest.NewRecorder()
	f.h.UpdateIssue(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, map[string]any{
		"assignee_type": "program", "assignee_id": f.progA.ID, "suppress_run": true,
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateIssue(A, suppress_run): %d %s", rec.Code, rec.Body.String())
	}
	var updSuppressed IssueResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &updSuppressed)
	if updSuppressed.ProgramRunID != nil || updSuppressed.RunOutcome == nil || updSuppressed.RunOutcome.ReasonCode != ReasonRunSuppressed {
		t.Fatalf("expected suppressed deferred outcome, got %+v", updSuppressed.RunOutcome)
	}
	if got := f.countRunsForIssue(t, created.ID); got != 2 {
		t.Fatalf("runs after suppressed assign = %d, want 2", got)
	}

	// Clear then assign A again without suppress_run -> Run 3!
	rec = httptest.NewRecorder()
	f.h.UpdateIssue(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, map[string]any{
		"assignee_type": nil, "assignee_id": nil,
	}), "id", created.ID))
	rec = httptest.NewRecorder()
	f.h.UpdateIssue(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, map[string]any{
		"assignee_type": "program", "assignee_id": f.progA.ID,
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateIssue(A again): %d %s", rec.Code, rec.Body.String())
	}
	var updA2 IssueResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &updA2)
	if updA2.ProgramRunID == nil || *updA2.ProgramRunID == run1 || *updA2.ProgramRunID == run2 {
		t.Fatalf("expected 3rd distinct run, got %+v", updA2.ProgramRunID)
	}
	if got := f.countRunsForIssue(t, created.ID); got != 3 {
		t.Fatalf("runs after A->B->clear->A = %d, want 3", got)
	}

	// Failed assignment to disabled Program leaves existing assignee intact and adds zero runs (AC01).
	disRec := httptest.NewRecorder()
	f.h.DisableProgram(disRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+f.progB.ID+"/disable", f.wsID, f.ownerID, map[string]any{
		"expected_revision": 1,
	}), "id", f.progB.ID))
	if disRec.Code != http.StatusOK {
		t.Fatalf("DisableProgram(B): %d %s", disRec.Code, disRec.Body.String())
	}
	rec = httptest.NewRecorder()
	f.h.UpdateIssue(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.memberID, map[string]any{
		"assignee_type": "program", "assignee_id": f.progB.ID,
	}), "id", created.ID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("assign disabled Program B: status=%d want 409 (%s)", rec.Code, rec.Body.String())
	}
	var currentAssigneeID string
	_ = testPool.QueryRow(t.Context(), `SELECT assignee_id::text FROM issue WHERE id = $1`, created.ID).Scan(&currentAssigneeID)
	if currentAssigneeID != f.progA.ID {
		t.Fatalf("failed assignment mutated assignee to %q, want %q", currentAssigneeID, f.progA.ID)
	}

	// BatchUpdateIssues: one valid issue in f.projectID succeeds & admits Run, one issue without project skips cleanly; dry_run admits zero runs.
	batchGood := f.fx.Issue(t, "Batch Good", testutil.Cols{"project_id": f.projectID})
	batchNoProj := f.fx.Issue(t, "Batch NoProj")

	dryRec := httptest.NewRecorder()
	f.h.BatchUpdateIssues(dryRec, makeProgramHTTPReq(http.MethodPost, "/api/issues/batch-update", f.wsID, f.memberID, map[string]any{
		"issue_ids": []string{batchGood, batchNoProj},
		"dry_run":   true,
		"updates":   map[string]any{"assignee_type": "program", "assignee_id": f.progA.ID},
	}))
	if dryRec.Code != http.StatusOK {
		t.Fatalf("BatchUpdateIssues dry_run: %d %s", dryRec.Code, dryRec.Body.String())
	}
	if f.countRunsForIssue(t, batchGood) != 0 {
		t.Fatalf("dry_run admitted a run!")
	}

	batchRec := httptest.NewRecorder()
	f.h.BatchUpdateIssues(batchRec, makeProgramHTTPReq(http.MethodPost, "/api/issues/batch-update", f.wsID, f.memberID, map[string]any{
		"issue_ids": []string{batchGood, batchNoProj},
		"updates":   map[string]any{"assignee_type": "program", "assignee_id": f.progA.ID},
	}))
	if batchRec.Code != http.StatusOK {
		t.Fatalf("BatchUpdateIssues: %d %s", batchRec.Code, batchRec.Body.String())
	}
	if f.countRunsForIssue(t, batchGood) != 1 || f.countRunsForIssue(t, batchNoProj) != 0 {
		t.Fatalf("batch run counts good=%d noproj=%d, want 1 and 0", f.countRunsForIssue(t, batchGood), f.countRunsForIssue(t, batchNoProj))
	}
}

// Task 2.2: Assignment generation fencing (A -> B -> A), concurrent start/reassignment interleaving (no deadlock!), and scope recheck on project move.
func TestProgramAssignmentFencingInterleavingAndProjectMove(t *testing.T) {
	f := newProgramIssueFixture(t)
	ctx := t.Context()

	// Create assigned to A -> Run 1 (queued).
	rec := httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "Fencing Issue", "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateIssue: %d %s", rec.Code, rec.Body.String())
	}
	var created CreateIssueResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	run1ID := *created.ProgramRunID

	// Claim Run 1 (unstarted) BEFORE reassigning.
	code, grant1 := f.claimRun(t, "claim-fence-1")
	if code != http.StatusOK || grant1.RunID != run1ID {
		t.Fatalf("claimRun(1): code=%d run=%s want %s", code, grant1.RunID, run1ID)
	}

	// Reassign A -> B -> A while grant1 is unstarted.
	for _, target := range []string{f.progB.ID, f.progA.ID} {
		r := httptest.NewRecorder()
		f.h.UpdateIssue(r, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+created.ID, f.wsID, f.ownerID, map[string]any{
			"assignee_type": "program", "assignee_id": target,
		}), "id", created.ID))
		if r.Code != http.StatusOK {
			t.Fatalf("reassign to %s: %d %s", target, r.Code, r.Body.String())
		}
	}

	// Attempt to start obsolete grant1 even though Issue is back on Program A -> MUST be refused!
	startRec := f.startRun(t, grant1)
	if startRec.Code != http.StatusConflict {
		t.Fatalf("starting superseded Run 1 after A->B->A: status=%d want 409 (%s)", startRec.Code, startRec.Body.String())
	}
	var run1State, run1Reason string
	_ = testPool.QueryRow(ctx, `SELECT state, result_reason FROM program_run WHERE id = $1`, run1ID).Scan(&run1State, &run1Reason)
	if run1State != "cancelled" || run1Reason != "assignment_superseded" {
		t.Fatalf("Run 1 state=%q reason=%q, want cancelled/assignment_superseded", run1State, run1Reason)
	}

	// Concurrent interleaving stress test: StartProgramRun vs UpdateIssue reassignment (proves issue -> program_run lock order never deadlocks).
	for iter := range 8 {
		r := httptest.NewRecorder()
		f.h.CreateIssue(r, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
			"title": "Race Issue " + uuid.NewString()[:6], "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
		}))
		if r.Code != http.StatusCreated {
			t.Fatalf("iter %d create: %d %s", iter, r.Code, r.Body.String())
		}
		var ci CreateIssueResponse
		_ = json.Unmarshal(r.Body.Bytes(), &ci)
		cCode, grant := f.claimRun(t, "claim-race-"+uuid.NewString())
		if cCode != http.StatusOK {
			t.Fatalf("iter %d claim: %d", iter, cCode)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = f.startRun(t, grant)
		}()
		go func() {
			defer wg.Done()
			ur := httptest.NewRecorder()
			f.h.UpdateIssue(ur, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+ci.ID, f.wsID, f.ownerID, map[string]any{
				"assignee_type": "program", "assignee_id": f.progB.ID,
			}), "id", ci.ID))
		}()
		wg.Wait()
		// Clean up any queued B run so next iteration claims its own run cleanly.
		_, _ = testPool.Exec(ctx, `UPDATE program_run SET state='cancelled', finished_at=now(), result_reason='test_cleanup', result_published_at=now() WHERE issue_id = $1 AND state IN ('queued','claimed','running')`, ci.ID)
	}

	// Scope recheck on project move: claim & start fail closed when Issue moves to another project.
	otherProj := f.fx.Project(t, "Moved Project")
	r := httptest.NewRecorder()
	f.h.CreateIssue(r, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "Project Move Issue", "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	var movedIssue CreateIssueResponse
	_ = json.Unmarshal(r.Body.Bytes(), &movedIssue)
	// Drain any earlier queued run from fencing test.
	_, _ = testPool.Exec(ctx, `UPDATE program_run SET state='cancelled', finished_at=now(), result_reason='test_cleanup', result_published_at=now() WHERE workspace_id = $1 AND issue_id <> $2 AND state IN ('queued','claimed','running')`, f.wsID, movedIssue.ID)

	cCode, moveGrant := f.claimRun(t, "claim-move-1")
	if cCode != http.StatusOK || moveGrant.RunID != *movedIssue.ProgramRunID {
		t.Fatalf("claim for move test: code=%d run=%s", cCode, moveGrant.RunID)
	}
	// Move Issue to otherProj before StartProgramRun.
	mvRec := httptest.NewRecorder()
	f.h.UpdateIssue(mvRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+movedIssue.ID, f.wsID, f.ownerID, map[string]any{
		"project_id": otherProj,
	}), "id", movedIssue.ID))
	if mvRec.Code != http.StatusOK {
		t.Fatalf("move issue project: %d %s", mvRec.Code, mvRec.Body.String())
	}
	startAfterMove := f.startRun(t, moveGrant)
	if startAfterMove.Code != http.StatusConflict {
		t.Fatalf("start after project move: status=%d want 409 (%s)", startAfterMove.Code, startAfterMove.Body.String())
	}
}

// Tasks 2.3, 2.4, 2.5: Comment mentions, dedup, inert text, edits, /note, idempotency replay, previews, and implicit Agent/Squad routing regressions.
func TestProgramCommentMentionsEditsIdempotencyAndRoutingRegressions(t *testing.T) {
	f := newProgramIssueFixture(t)
	ctx := t.Context()

	// Create an Agent and assign the Issue to that Agent so we prove Program-only
	// mentions NEVER fall through to implicit Agent assignee/thread/conversation routing (AC03, AC15).
	rtID := f.fx.Runtime(t, "BotRT", testutil.Cols{"visibility": "public", "owner_id": f.memberID})
	agentID := f.fx.Agent(t, "AssignedBot", rtID, testutil.Cols{"owner_id": f.memberID})
	if _, err := testPool.Exec(ctx, `INSERT INTO project_member (workspace_id, project_id, user_id, added_by) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, f.wsID, f.projectID, f.guestID, f.ownerID); err != nil {
		t.Fatalf("add guest to project_member: %v", err)
	}
	issueID := f.fx.Issue(t, "Comment Mention Issue", testutil.Cols{
		"project_id":    f.projectID,
		"assignee_type": "agent",
		"assignee_id":   agentID,
	})
	countAgentTasks := func() int {
		var n int
		_ = testPool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID).Scan(&n)
		return n
	}

	// 1. Inert text (/note, plain @BashA, inline code) starts ZERO Runs and ZERO Agent tasks.
	for _, body := range []string{
		"/note [@BashA](mention://program/" + f.progA.ID + ")",
		"Check `[@BashA](mention://program/" + f.progA.ID + ")` without running",
	} {
		rec := httptest.NewRecorder()
		f.h.CreateComment(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.memberID, map[string]any{
			"content": body,
		}), "id", issueID))
		if rec.Code != http.StatusCreated {
			t.Fatalf("CreateComment inert(%q): %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if f.countRunsForIssue(t, issueID) != 0 {
		t.Fatalf("inert comments admitted %d Program runs, want 0", f.countRunsForIssue(t, issueID))
	}
	// Clean up the ordinary non-/note comment's implicit agent task (from the code-span comment).
	_, _ = testPool.Exec(ctx, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)

	// 2. Guest mentioning a Program is refused with 403 (AC05).
	guestRec := httptest.NewRecorder()
	f.h.CreateComment(guestRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.guestID, map[string]any{
		"content": "Guest asks [@BashA](mention://program/" + f.progA.ID + ")",
	}), "id", issueID))
	if guestRec.Code != http.StatusForbidden {
		t.Fatalf("guest program mention: status=%d want 403 (%s)", guestRec.Code, guestRec.Body.String())
	}

	// 3. PreviewCommentTriggers for duplicate case-variant mention + foreign blocked target -> zero Runs created, suppresses implicit Agent!
	foreignUUID := uuid.NewString()
	mentionContent := "Run [@BashA](mention://program/" + strings.ToUpper(f.progA.ID) + ") and [@BashA](mention://program/" + f.progA.ID + ") plus [@Ghost](mention://program/" + foreignUUID + ")"
	prevRec := httptest.NewRecorder()
	f.h.PreviewCommentTriggers(prevRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments/trigger-preview", f.wsID, f.memberID, map[string]any{
		"content": mentionContent,
	}), "id", issueID))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("PreviewCommentTriggers: %d %s", prevRec.Code, prevRec.Body.String())
	}
	var cPrev CommentTriggerPreviewResponse
	_ = json.Unmarshal(prevRec.Body.Bytes(), &cPrev)
	if len(cPrev.Agents) != 0 || len(cPrev.Programs) != 1 || cPrev.Programs[0].ID != f.progA.ID || len(cPrev.Blocked) != 1 || cPrev.Blocked[0].TargetID != foreignUUID {
		t.Fatalf("unexpected comment trigger preview: %+v", cPrev)
	}
	if f.countRunsForIssue(t, issueID) != 0 {
		t.Fatalf("preview admitted Program run!")
	}

	// 4. Post comment with Idempotency-Key containing duplicate A + blocked foreign target ->
	//    exactly 1 Run for A, 1 blocked outcome for foreign, ZERO Agent tasks, assignee unchanged!
	postReq := withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.memberID, map[string]any{
		"content": mentionContent,
	}), "id", issueID)
	postReq.Header.Set("Idempotency-Key", "idem-prog-comment-1")
	postRec := httptest.NewRecorder()
	f.h.CreateComment(postRec, postReq)
	if postRec.Code != http.StatusCreated {
		t.Fatalf("CreateComment(program mention): %d %s", postRec.Code, postRec.Body.String())
	}
	var createdComment CommentResponse
	_ = json.Unmarshal(postRec.Body.Bytes(), &createdComment)
	if len(createdComment.TriggerOutcomes) != 2 {
		t.Fatalf("expected 2 trigger_outcomes (1 queued, 1 blocked), got %+v", createdComment.TriggerOutcomes)
	}
	if createdComment.TriggerOutcomes[0].TargetType != "program" || createdComment.TriggerOutcomes[0].Status != DispatchQueued || createdComment.TriggerOutcomes[0].ProgramRunID == nil {
		t.Fatalf("unexpected outcome[0]: %+v", createdComment.TriggerOutcomes[0])
	}
	if createdComment.TriggerOutcomes[1].Status != DispatchBlocked {
		t.Fatalf("unexpected outcome[1]: %+v", createdComment.TriggerOutcomes[1])
	}
	firstMentionRunID := *createdComment.TriggerOutcomes[0].ProgramRunID
	if f.countRunsForIssue(t, issueID) != 1 || countAgentTasks() != 0 {
		t.Fatalf("after Program-only mention: runs=%d (want 1) agent_tasks=%d (want 0)", f.countRunsForIssue(t, issueID), countAgentTasks())
	}

	// 5. Edit comment retaining A and adding B -> invokes ONLY B (Run 2), NOT A again!
	edit1Rec := httptest.NewRecorder()
	f.h.UpdateComment(edit1Rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/comments/"+createdComment.ID, f.wsID, f.memberID, map[string]any{
		"content": "Retain [@BashA](mention://program/" + f.progA.ID + ") and add [@BashB](mention://program/" + f.progB.ID + ")",
	}), "commentId", createdComment.ID))
	if edit1Rec.Code != http.StatusOK {
		t.Fatalf("UpdateComment(add B): %d %s", edit1Rec.Code, edit1Rec.Body.String())
	}
	var edited1 CommentResponse
	_ = json.Unmarshal(edit1Rec.Body.Bytes(), &edited1)
	if len(edited1.TriggerOutcomes) != 1 || edited1.TriggerOutcomes[0].TargetID != f.progB.ID || edited1.TriggerOutcomes[0].Status != DispatchQueued {
		t.Fatalf("expected only newly added Program B outcome, got %+v", edited1.TriggerOutcomes)
	}
	if f.countRunsForIssue(t, issueID) != 2 || countAgentTasks() != 0 {
		t.Fatalf("after edit adding B: runs=%d (want 2) agent_tasks=%d (want 0)", f.countRunsForIssue(t, issueID), countAgentTasks())
	}

	// 6. Replay original Idempotency-Key AFTER edit + script change -> returns original revision-1 Run without re-parsing B!
	updProgRec := httptest.NewRecorder()
	f.h.UpdateProgram(updProgRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+f.progA.ID, f.wsID, f.ownerID, map[string]any{
		"expected_revision": 1, "script": "echo from-A-v2\n",
	}), "id", f.progA.ID))
	replayReq := withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.memberID, map[string]any{
		"content": mentionContent,
	}), "id", issueID)
	replayReq.Header.Set("Idempotency-Key", "idem-prog-comment-1")
	replayRec := httptest.NewRecorder()
	f.h.CreateComment(replayRec, replayReq)
	if replayRec.Code != http.StatusOK {
		t.Fatalf("Idempotency-Key replay: %d %s", replayRec.Code, replayRec.Body.String())
	}
	var replayedComment CommentResponse
	_ = json.Unmarshal(replayRec.Body.Bytes(), &replayedComment)
	if replayedComment.ID != createdComment.ID || len(replayedComment.TriggerOutcomes) != 1 || *replayedComment.TriggerOutcomes[0].ProgramRunID != firstMentionRunID {
		t.Fatalf("idempotent replay did not return original rev-1 Run: %+v", replayedComment.TriggerOutcomes)
	}
	if f.countRunsForIssue(t, issueID) != 2 {
		t.Fatalf("idempotent replay created extra runs: %d", f.countRunsForIssue(t, issueID))
	}

	// 7. Remove A, then reintroduce A in a subsequent edit -> invokes A once with new version 2!
	rmRec := httptest.NewRecorder()
	f.h.UpdateComment(rmRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/comments/"+createdComment.ID, f.wsID, f.memberID, map[string]any{
		"content": "Keep only [@BashB](mention://program/" + f.progB.ID + ")",
	}), "commentId", createdComment.ID))
	if rmRec.Code != http.StatusOK || f.countRunsForIssue(t, issueID) != 2 {
		t.Fatalf("removing A should not launch anything: code=%d runs=%d", rmRec.Code, f.countRunsForIssue(t, issueID))
	}
	reAddRec := httptest.NewRecorder()
	f.h.UpdateComment(reAddRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/comments/"+createdComment.ID, f.wsID, f.memberID, map[string]any{
		"content": "Reintroduce [@BashA](mention://program/" + f.progA.ID + ") and [@BashB](mention://program/" + f.progB.ID + ")",
	}), "commentId", createdComment.ID))
	if reAddRec.Code != http.StatusOK || f.countRunsForIssue(t, issueID) != 3 {
		t.Fatalf("reintroducing A should launch 1 new run: code=%d runs=%d", reAddRec.Code, f.countRunsForIssue(t, issueID))
	}

	// 8. Mixed mention (@Program + @Agent) starts BOTH independently (AC15).
	mixedRec := httptest.NewRecorder()
	f.h.CreateComment(mixedRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.memberID, map[string]any{
		"content": "Run [@BashA](mention://program/" + f.progA.ID + ") and ask [@AssignedBot](mention://agent/" + agentID + ")",
	}), "id", issueID))
	if mixedRec.Code != http.StatusCreated {
		t.Fatalf("CreateComment(mixed): %d %s", mixedRec.Code, mixedRec.Body.String())
	}
	if f.countRunsForIssue(t, issueID) != 4 || countAgentTasks() != 1 {
		t.Fatalf("mixed mention: runs=%d (want 4) agent_tasks=%d (want 1)", f.countRunsForIssue(t, issueID), countAgentTasks())
	}

	// 9. Delegated agent run with revoked principal is blocked cleanly (AC05).
	revokedUser := f.fx.User(t, "Revoked", "revoked-"+uuid.NewString()+"@example.test")
	delReq := withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.ownerID, map[string]any{
		"content": "Delegated [@BashA](mention://program/" + f.progA.ID + ")",
	}), "id", issueID)
	revokedUUID, _ := util.ParseUUID(revokedUser)
	ownerUUID, _ := util.ParseUUID(f.ownerID)
	delReq = delReq.WithContext(middleware.WithTaskRun(delReq.Context(), middleware.TaskRun{
		RuntimeOwnerID: ownerUUID,
		OriginatorID:   revokedUUID,
	}))
	delRec := httptest.NewRecorder()
	f.h.CreateComment(delRec, delReq)
	if delRec.Code != http.StatusCreated {
		t.Fatalf("delegated comment save: %d %s", delRec.Code, delRec.Body.String())
	}
	var delComment CommentResponse
	_ = json.Unmarshal(delRec.Body.Bytes(), &delComment)
	if len(delComment.TriggerOutcomes) != 1 || delComment.TriggerOutcomes[0].Status != DispatchBlocked || f.countRunsForIssue(t, issueID) != 4 {
		t.Fatalf("delegated revoked principal should be blocked with no new run: outcomes=%+v runs=%d", delComment.TriggerOutcomes, f.countRunsForIssue(t, issueID))
	}
}
