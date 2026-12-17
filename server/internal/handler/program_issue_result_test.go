package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Tasks 3.1–3.4: Terminal result comments, recovery, uniqueness, three-key JSON
// projection, summary mode, access intersection after project moves,
// immutability, anti-forgery, inert output, and no search/broadcast leakage.
func TestProgramIssueResultCommentsRecoveryProjectionAccessAndInertness(t *testing.T) {
	f := newProgramIssueFixture(t)
	ctx := t.Context()

	// Create an Agent assignee on a second Issue later, and first test on a Program-assigned Issue.
	rec := httptest.NewRecorder()
	f.h.CreateIssue(rec, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
		"title": "Result Comment Issue", "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateIssue: %d %s", rec.Code, rec.Body.String())
	}
	var created CreateIssueResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	issueID := created.ID
	run1ID := *created.ProgramRunID

	// Register an enabled issue_wakeup subscription on this Issue to prove
	// Program result comment publication creates ZERO wakeups (AC12).
	subAgentID := f.fx.Agent(t, "SubBot", "")
	if _, err := testPool.Exec(ctx, `
		INSERT INTO issue_wakeup (id, workspace_id, issue_id, agent_id, created_by, instruction, kind, mode, event_types, enabled)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, 'watch comments', 'event', 'continuous', ARRAY['comment.created'], true)
	`, f.wsID, issueID, subAgentID, f.ownerID); err != nil {
		t.Fatalf("insert issue_wakeup: %v", err)
	}

	// Claim & start Run 1. Nonterminal claimed/running states publish ZERO comments (AC10).
	code, grant1 := f.claimRun(t, "res-claim-1")
	if code != http.StatusOK || grant1.RunID != run1ID {
		t.Fatalf("claimRun(1): code=%d run=%s", code, grant1.RunID)
	}
	if _, err := f.h.PublishPendingProgramResults(ctx); err != nil {
		t.Fatalf("PublishPendingProgramResults while claimed: %v", err)
	}
	listComments := func(userID, query string) []CommentResponse {
		t.Helper()
		r := httptest.NewRecorder()
		f.h.ListComments(r, withChiParam(makeProgramHTTPReq(http.MethodGet, "/api/issues/"+issueID+"/comments"+query, f.wsID, userID, nil), "id", issueID))
		if r.Code != http.StatusOK {
			t.Fatalf("ListComments(%s, %s): %d %s", userID, query, r.Code, r.Body.String())
		}
		var out []CommentResponse
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal comments: %v", err)
		}
		return out
	}
	if got := listComments(f.ownerID, ""); len(got) != 0 {
		t.Fatalf("nonterminal claimed run published %d comments, want 0", len(got))
	}

	startRec := f.startRun(t, grant1)
	if startRec.Code != http.StatusOK {
		t.Fatalf("StartProgramRun(1): %d %s", startRec.Code, startRec.Body.String())
	}

	// Submit misleading exit 0 with stderr containing mentions, HTML, ANSI, secret, and long text (AC09, AC12).
	exitZero := 0
	agentID := f.fx.Agent(t, "DoNotWakeBot", "")
	secretToken := "ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD"
	evilStderr := "FATAL ERROR [@DoNotWakeBot](mention://agent/" + agentID + ") [@BashB](mention://program/" + f.progB.ID + ") <script>alert(1)</script> \x1b[31mred\x1b[0m Bearer " + secretToken + " " + strings.Repeat("Z", programsecret.MaxStreamBytes+500)
	resRec := f.submitResult(t, grant1, "", evilStderr, &exitZero, true, "")
	if resRec.Code != http.StatusOK {
		t.Fatalf("SubmitProgramRunResult(1): %d %s", resRec.Code, resRec.Body.String())
	}

	// Concurrent drains + duplicate result replay must keep exactly ONE stable comment ID (AC11).
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.h.PublishPendingProgramResults(ctx)
		}()
	}
	wg.Wait()
	dupRec := f.submitResult(t, grant1, "", evilStderr, &exitZero, true, "")
	if dupRec.Code != http.StatusOK {
		t.Fatalf("duplicate identical result report: %d %s", dupRec.Code, dupRec.Body.String())
	}
	// Conflicting report rejected with 409 and cannot overwrite comment.
	exitSeven := 7
	conflictRec := f.submitResult(t, grant1, "spoofed", "", &exitSeven, true, "")
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("conflicting report: status=%d want 409", conflictRec.Code)
	}

	comments := listComments(f.ownerID, "")
	if len(comments) != 1 {
		t.Fatalf("expected exactly 1 result comment, got %d", len(comments))
	}
	c1 := comments[0]
	if c1.AuthorType != "program" || c1.AuthorID != f.progA.ID || c1.ProgramID == nil || *c1.ProgramID != f.progA.ID || c1.RunID == nil || *c1.RunID != run1ID || c1.ProgramRunID == nil || *c1.ProgramRunID != run1ID {
		t.Fatalf("unexpected result comment identity: %+v", c1)
	}
	if c1.ProgramResult == nil || c1.ProgramResult.State != "succeeded" || !c1.ProgramResult.StderrTruncated || c1.ProgramResult.StdoutTruncated || c1.ProgramResult.ProgramName != "BashA" {
		t.Fatalf("unexpected program_result metadata: %+v", c1.ProgramResult)
	}
	// Verify JSON body has EXACTLY the 3 keys: stdout, stderr, exitcode!
	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(c1.Content), &bodyMap); err != nil {
		t.Fatalf("result comment content is not valid JSON: %v (%q)", err, c1.Content)
	}
	if len(bodyMap) != 3 {
		t.Fatalf("result JSON must have exactly 3 keys, got %d: %v", len(bodyMap), bodyMap)
	}
	if bodyMap["stdout"] != "" || bodyMap["exitcode"] != float64(0) {
		t.Fatalf("unexpected stdout/exitcode in body: %v", bodyMap)
	}
	stderrStr, _ := bodyMap["stderr"].(string)
	if strings.Contains(stderrStr, secretToken) {
		t.Fatalf("secret leaked into result comment stderr!")
	}

	// Verify DB comment row stores inert empty content so search index never sees stream data (AC12).
	var rawDBContent string
	if err := testPool.QueryRow(ctx, `SELECT content FROM comment WHERE id = $1`, c1.ID).Scan(&rawDBContent); err != nil {
		t.Fatalf("query raw comment content: %v", err)
	}
	if rawDBContent != "" {
		t.Fatalf("raw comment.content must be inert empty string, got %q", rawDBContent)
	}
	wsUUID, _ := util.ParseUUID(f.wsID)
	issUUID, _ := util.ParseUUID(issueID)
	searchRows, err := f.h.Queries.ListSearchIndexCommentsByIssues(ctx, db.ListSearchIndexCommentsByIssuesParams{
		WorkspaceID: wsUUID, IssueIds: []pgtype.UUID{issUUID},
	})
	if err != nil || len(searchRows) != 1 || searchRows[0].Content != "" {
		t.Fatalf("search index saw non-empty program result content: %+v err=%v", searchRows, err)
	}

	// Verify ZERO Agent tasks, ZERO DB wakeup receipts, and ZERO extra Program runs triggered by result comment (AC12).
	var agentTaskCount, wakeupReceiptCount int
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID).Scan(&agentTaskCount)
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, issueID).Scan(&wakeupReceiptCount)
	if agentTaskCount != 0 || wakeupReceiptCount != 0 || f.countRunsForIssue(t, issueID) != 1 {
		t.Fatalf("recursive trigger from result stream: agent_tasks=%d wakeup_receipts=%d runs=%d", agentTaskCount, wakeupReceiptCount, f.countRunsForIssue(t, issueID))
	}

	// Summary mode returns safe label + content_truncated=true + program_result.summary=true, NEVER clipped JSON!
	summaryComments := listComments(f.ownerID, "?roots_only=true&summary=true")
	if len(summaryComments) != 1 || summaryComments[0].ProgramResult == nil || !summaryComments[0].ProgramResult.Summary || summaryComments[0].ContentTruncated == nil || !*summaryComments[0].ContentTruncated || strings.HasPrefix(summaryComments[0].Content, "{") {
		t.Fatalf("unexpected summary projection: %+v", summaryComments)
	}

	// Guest added to project can view the Issue, yet Program result comments stay concealed (AC05).
	if _, err := testPool.Exec(ctx, `INSERT INTO project_member (workspace_id, project_id, user_id, added_by) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, f.wsID, f.projectID, f.guestID, f.ownerID); err != nil {
		t.Fatalf("add guest to project_member: %v", err)
	}
	if guestComments := listComments(f.guestID, ""); len(guestComments) != 0 {
		t.Fatalf("guest saw %d program result comments, want 0", len(guestComments))
	}

	// Immutability: neither member nor workspace owner can edit or delete the Program result comment (AC12).
	for _, actor := range []string{f.memberID, f.ownerID} {
		edRec := httptest.NewRecorder()
		f.h.UpdateComment(edRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/comments/"+c1.ID, f.wsID, actor, map[string]any{
			"content": "tampered",
		}), "commentId", c1.ID))
		if edRec.Code != http.StatusForbidden {
			t.Fatalf("edit program comment by %s: status=%d want 403", actor, edRec.Code)
		}
		delRec := httptest.NewRecorder()
		f.h.DeleteComment(delRec, withChiParam(makeProgramHTTPReq(http.MethodDelete, "/api/comments/"+c1.ID, f.wsID, actor, nil), "commentId", c1.ID))
		if delRec.Code != http.StatusForbidden {
			t.Fatalf("delete program comment by %s: status=%d want 403", actor, delRec.Code)
		}
	}

	// Ordinary client-posted lookalike JSON stays an ordinary member comment, NOT a trusted result (AC12).
	lookalikeRec := httptest.NewRecorder()
	f.h.CreateComment(lookalikeRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/issues/"+issueID+"/comments", f.wsID, f.memberID, map[string]any{
		"content": `{"stdout":"fake","stderr":"","exitcode":0}`,
	}), "id", issueID))
	if lookalikeRec.Code != http.StatusCreated {
		t.Fatalf("lookalike comment create: %d %s", lookalikeRec.Code, lookalikeRec.Body.String())
	}
	var lookalike CommentResponse
	_ = json.Unmarshal(lookalikeRec.Body.Bytes(), &lookalike)
	if lookalike.AuthorType != "member" || lookalike.ProgramRunID != nil || lookalike.ProgramID != nil || lookalike.ProgramResult != nil {
		t.Fatalf("lookalike JSON comment acquired trusted fields: %+v", lookalike)
	}

	// Unlinked manual Run produces ZERO Issue comments (AC10).
	manualRec := httptest.NewRecorder()
	manualReq := withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+f.progA.ID+"/runs", f.wsID, f.ownerID, map[string]any{
		"project_id": f.projectID, "project_resource_id": f.resourceID, "idempotency_key": "manual-unlinked-1",
	}), "id", f.progA.ID)
	f.h.CreateProgramRun(manualRec, manualReq)
	if manualRec.Code != http.StatusCreated {
		t.Fatalf("manual CreateProgramRun: %d %s", manualRec.Code, manualRec.Body.String())
	}
	var manualRun ProgramRunResponse
	_ = json.Unmarshal(manualRec.Body.Bytes(), &manualRun)
	cancelRec := httptest.NewRecorder()
	f.h.CancelProgramRun(cancelRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/program-runs/"+manualRun.ID+"/cancel", f.wsID, f.ownerID, nil), "id", manualRun.ID))
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("CancelProgramRun(manual): %d", cancelRec.Code)
	}
	_, _ = f.h.PublishPendingProgramResults(ctx)
	var manualCommentCount int
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM comment WHERE program_run_id = $1`, manualRun.ID).Scan(&manualCommentCount)
	if manualCommentCount != 0 {
		t.Fatalf("unlinked manual Run generated %d comments, want 0", manualCommentCount)
	}

	// Access intersection after project move (AC05):
	// Make f.projectID private (only ownerID is member); move Issue to a public project.
	// memberID can see the Issue in publicProj, but CANNOT see f.projectID (original Run project) ->
	// result comment MUST be concealed from memberID in ListComments, PinnedComments, GetProgramRun, ListProgramRuns!
	if _, err := testPool.Exec(ctx, `UPDATE project SET visibility = 'private' WHERE id = $1`, f.projectID); err != nil {
		t.Fatalf("set project private: %v", err)
	}
	if _, err := testPool.Exec(ctx, `DELETE FROM project_member WHERE project_id = $1`, f.projectID); err != nil {
		t.Fatalf("clear project_member: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO project_member (workspace_id, project_id, user_id, added_by) VALUES ($1, $2, $3, $3) ON CONFLICT DO NOTHING`, f.wsID, f.projectID, f.ownerID); err != nil {
		t.Fatalf("add owner to private project: %v", err)
	}
	publicProj := f.fx.Project(t, "Public Dest")
	mvRec := httptest.NewRecorder()
	f.h.UpdateIssue(mvRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/issues/"+issueID, f.wsID, f.ownerID, map[string]any{
		"project_id": publicProj,
	}), "id", issueID))
	if mvRec.Code != http.StatusOK {
		t.Fatalf("move issue to public project: %d %s", mvRec.Code, mvRec.Body.String())
	}
	// Pin the result comment as owner.
	pinRec := httptest.NewRecorder()
	f.h.PinComment(pinRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/comments/"+c1.ID+"/pin", f.wsID, f.ownerID, nil), "commentId", c1.ID))
	if pinRec.Code != http.StatusOK {
		t.Fatalf("PinComment as owner: %d %s", pinRec.Code, pinRec.Body.String())
	}

	// memberID sees the ordinary lookalike comment, NOT the Program result comment!
	memberComments := listComments(f.memberID, "")
	for _, mc := range memberComments {
		if mc.ID == c1.ID || mc.AuthorType == "program" {
			t.Fatalf("member without access to original Run project saw concealed result comment: %+v", mc)
		}
	}
	// Pinned comments also conceal c1 from memberID.
	pinListRec := httptest.NewRecorder()
	f.h.ListPinnedComments(pinListRec, withChiParam(makeProgramHTTPReq(http.MethodGet, "/api/issues/"+issueID+"/comments/pinned", f.wsID, f.memberID, nil), "id", issueID))
	var memberPins []CommentResponse
	_ = json.Unmarshal(pinListRec.Body.Bytes(), &memberPins)
	if len(memberPins) != 0 {
		t.Fatalf("member saw %d concealed pinned result comments, want 0", len(memberPins))
	}
	// GetProgramRun also conceals with 404 for memberID.
	getRunRec := httptest.NewRecorder()
	f.h.GetProgramRun(getRunRec, withChiParam(makeProgramHTTPReq(http.MethodGet, "/api/program-runs/"+run1ID, f.wsID, f.memberID, nil), "id", run1ID))
	if getRunRec.Code != http.StatusNotFound {
		t.Fatalf("GetProgramRun for unauthorized member: status=%d want 404", getRunRec.Code)
	}
	// Owner STILL sees the result comment & attribution even after Program rename + disable!
	renRec := httptest.NewRecorder()
	f.h.UpdateProgram(renRec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+f.progA.ID, f.wsID, f.ownerID, map[string]any{
		"expected_revision": 1, "name": "BashARenamed",
	}), "id", f.progA.ID))
	disRec := httptest.NewRecorder()
	f.h.DisableProgram(disRec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+f.progA.ID+"/disable", f.wsID, f.ownerID, map[string]any{
		"expected_revision": 2,
	}), "id", f.progA.ID))
	ownerComments := listComments(f.ownerID, "")
	foundC1 := false
	for _, oc := range ownerComments {
		if oc.ID == c1.ID {
			foundC1 = true
			if oc.ProgramResult == nil || oc.ProgramResult.ProgramName != "BashARenamed" || !oc.ProgramResult.ProgramDisabled {
				t.Fatalf("expected updated attribution after rename+disable, got %+v", oc.ProgramResult)
			}
		}
	}
	if !foundC1 {
		t.Fatalf("owner lost result comment after rename+disable")
	}
}

// Task 3.2: Issue deletion skips orphaned Run without recreating the Issue or
// starving other pending Runs; partial crash where comment committed before
// result_comment_id was recorded recovers the exact same comment ID.
func TestProgramIssueResultPublicationDeleteAndCrashRecovery(t *testing.T) {
	f := newProgramIssueFixture(t)
	ctx := t.Context()

	// Create two Issues assigned to Program A.
	createAssigned := func(title string) CreateIssueResponse {
		r := httptest.NewRecorder()
		f.h.CreateIssue(r, makeProgramHTTPReq(http.MethodPost, "/api/issues", f.wsID, f.ownerID, map[string]any{
			"title": title, "project_id": f.projectID, "assignee_type": "program", "assignee_id": f.progA.ID,
		}))
		if r.Code != http.StatusCreated {
			t.Fatalf("CreateIssue(%s): %d %s", title, r.Code, r.Body.String())
		}
		var out CreateIssueResponse
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}

	issDeleted := createAssigned("Will Be Deleted")
	issAlive := createAssigned("Stays Alive")
	runDeletedID := *issDeleted.ProgramRunID
	runAliveID := *issAlive.ProgramRunID

	// Force both runs terminal (without publishing yet) and delete issDeleted directly from DB
	// to simulate a crash/delete race before publication ran.
	if _, err := testPool.Exec(ctx, `
		UPDATE program_run
		SET state = 'failed', finished_at = now(), result_exitcode = 7, result_stdout = 'ok-text', result_stderr = 'err-text', updated_at = now()
		WHERE id IN ($1, $2)
	`, runDeletedID, runAliveID); err != nil {
		t.Fatalf("settle fixture runs: %v", err)
	}
	if _, err := testPool.Exec(ctx, `DELETE FROM issue WHERE id = $1`, issDeleted.ID); err != nil {
		t.Fatalf("delete first issue: %v", err)
	}

	// Simulate partial crash on runAliveID: pre-insert its comment row with result_comment_id still NULL.
	var preCommentID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO comment (id, issue_id, workspace_id, author_type, author_id, content, type, program_run_id)
		VALUES (gen_random_uuid(), $1, $2, 'program', $3, '', 'comment', $4)
		RETURNING id::text
	`, issAlive.ID, f.wsID, f.progA.ID, runAliveID).Scan(&preCommentID); err != nil {
		t.Fatalf("pre-insert crashed comment: %v", err)
	}

	// Drain pending results: deleted issue run is marked skipped (no parent recreated),
	// and alive issue run recovers the EXACT preCommentID without creating a duplicate row!
	if _, err := f.h.PublishPendingProgramResults(ctx); err != nil {
		t.Fatalf("PublishPendingProgramResults: %v", err)
	}

	var deletedPubAt pgtype.Timestamptz
	var deletedCommentID pgtype.UUID
	var deletedIssueExists bool
	_ = testPool.QueryRow(ctx, `SELECT result_published_at, result_comment_id FROM program_run WHERE id = $1`, runDeletedID).Scan(&deletedPubAt, &deletedCommentID)
	_ = testPool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM issue WHERE id = $1)`, issDeleted.ID).Scan(&deletedIssueExists)
	if !deletedPubAt.Valid || deletedCommentID.Valid || deletedIssueExists {
		t.Fatalf("deleted issue recovery mismatch: pubAt=%v commentID=%v issueExists=%v", deletedPubAt.Valid, deletedCommentID.Valid, deletedIssueExists)
	}

	var aliveCommentID string
	var aliveCommentCount int
	_ = testPool.QueryRow(ctx, `SELECT result_comment_id::text FROM program_run WHERE id = $1`, runAliveID).Scan(&aliveCommentID)
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM comment WHERE program_run_id = $1`, runAliveID).Scan(&aliveCommentCount)
	if aliveCommentID != preCommentID || aliveCommentCount != 1 {
		t.Fatalf("crash recovery mismatch: got comment_id=%q want %q, count=%d want 1", aliveCommentID, preCommentID, aliveCommentCount)
	}
}
