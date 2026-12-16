package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/datakey"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func newTestProgramCodec(t *testing.T) *programsecret.Codec {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kr, err := datakey.NewStaticKeyring(map[uint32][]byte{1: key})
	if err != nil {
		t.Fatalf("NewStaticKeyring: %v", err)
	}
	return programsecret.NewCodec(kr)
}

func cloneHandlerWithProgramCodec(codec *programsecret.Codec) *Handler {
	h := *testHandler
	h.ProgramSecrets = codec
	h.ProgramLeaseDuration = 30 * time.Second
	h.ProgramExecutionTimeout = 2 * time.Minute
	return &h
}

func makeProgramHTTPReq(method, path string, wsID, userID string, body any) *http.Request {
	var rdr *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if wsID != "" {
		req.Header.Set("X-Workspace-ID", wsID)
	}
	if userID != "" {
		req.Header.Set("X-User-ID", userID)
	}
	return req
}

func withChiParam(req *http.Request, key, val string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(key, val)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func withDaemonUser(req *http.Request, userID string) *http.Request {
	req.Header.Set("X-User-ID", userID)
	return req
}

func TestProgramCRUDVersioningEncryptionAndDisable(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	wsID := fx.Workspace(t, "Prog CRUD WS", "prog-crud-"+uuid.NewString()[:8])
	ownerID := fx.User(t, "Owner", "owner-"+uuid.NewString()+"@example.test")
	memberID := fx.User(t, "Member", "member-"+uuid.NewString()+"@example.test")
	otherMemberID := fx.User(t, "Other", "other-"+uuid.NewString()+"@example.test")
	guestID := fx.User(t, "Guest", "guest-"+uuid.NewString()+"@example.test")
	fx.Member(t, wsID, ownerID, "owner")
	fx.Member(t, wsID, memberID, "member")
	fx.Member(t, wsID, otherMemberID, "member")
	fx.Member(t, wsID, guestID, "guest")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id = $1`, wsID)
	})

	// Fail closed when encryption key is not configured (AC01/AC02/Task 1.3).
	hNoKey := cloneHandlerWithProgramCodec(nil)
	rec := httptest.NewRecorder()
	hNoKey.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, memberID, map[string]any{
		"name": "no-key-prog", "kind": "bash", "script": "echo hi",
	}))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("CreateProgram without key: status=%d want 503 (%s)", rec.Code, rec.Body.String())
	}

	h := cloneHandlerWithProgramCodec(newTestProgramCodec(t))

	// Guest rejected (AC04).
	rec = httptest.NewRecorder()
	h.ListPrograms(rec, makeProgramHTTPReq(http.MethodGet, "/api/programs", wsID, guestID, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest ListPrograms: status=%d want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, guestID, map[string]any{
		"name": "guest-prog", "kind": "bash", "script": "echo hi",
	}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("guest CreateProgram: status=%d want 403", rec.Code)
	}

	// Invalid scripts rejected: empty, oversized > 64KiB, NUL byte.
	for _, bad := range []string{"   \n\t", strings.Repeat("a", programsecret.MaxScriptBytes+1), "echo \x00 hi"} {
		rec = httptest.NewRecorder()
		h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, memberID, map[string]any{
			"name": "bad-" + uuid.NewString()[:6], "kind": "bash", "script": bad,
		}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid script, got %d (%s)", rec.Code, rec.Body.String())
		}
	}

	// Create valid Program as regular member (AC01).
	v1Script := "echo UNIQUE_PLAINTEXT_SECRET_MARKER_V1\n"
	rec = httptest.NewRecorder()
	h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, memberID, map[string]any{
		"name": "Build Check", "description": "v1 desc", "kind": "bash", "script": v1Script,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateProgram failed: %d %s", rec.Code, rec.Body.String())
	}
	var created ProgramDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.CurrentVersion != 1 || created.Revision != 1 || created.Kind != "bash" {
		t.Fatalf("unexpected created response: %+v", created)
	}

	// Verify script is NOT stored in plaintext in database (AC01/Task 1.3).
	var sealedBytes []byte
	if err := testPool.QueryRow(ctx, `SELECT source_sealed FROM program_version WHERE workspace_id = $1 AND program_id = $2 AND version = 1`, wsID, created.ID).Scan(&sealedBytes); err != nil {
		t.Fatalf("query source_sealed: %v", err)
	}
	if bytes.Contains(sealedBytes, []byte("UNIQUE_PLAINTEXT_SECRET_MARKER_V1")) {
		t.Fatalf("program_version.source_sealed contains plaintext script!")
	}

	// Case-insensitive duplicate name rejected with 409 (AC01).
	rec = httptest.NewRecorder()
	h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, ownerID, map[string]any{
		"name": "  build check  ", "kind": "bash", "script": "echo dup",
	}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on case-insensitive name collision, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Other non-creator regular member CANNOT update or disable (AC04).
	rec = httptest.NewRecorder()
	h.UpdateProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+created.ID, wsID, otherMemberID, map[string]any{
		"expected_revision": 1, "description": "hijack",
	}), "id", created.ID))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-creator member UpdateProgram: status=%d want 403", rec.Code)
	}

	// Rename + description edit preserves current_version=1 while bumping revision=2 (AC02).
	rec = httptest.NewRecorder()
	h.UpdateProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+created.ID, wsID, memberID, map[string]any{
		"expected_revision": 1, "name": "Build Check Renamed", "description": "updated desc",
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("rename UpdateProgram failed: %d %s", rec.Code, rec.Body.String())
	}
	var renamed ProgramDetailResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &renamed)
	if renamed.CurrentVersion != 1 || renamed.Revision != 2 || renamed.Name != "Build Check Renamed" {
		t.Fatalf("rename should preserve version=1 and bump revision=2, got %+v", renamed)
	}

	// Stale expected_revision=1 rejected with 409 (AC02).
	rec = httptest.NewRecorder()
	h.UpdateProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+created.ID, wsID, memberID, map[string]any{
		"expected_revision": 1, "script": "echo stale",
	}), "id", created.ID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale revision, got %d", rec.Code)
	}

	// Script update creates immutable v2 without mutating v1 (AC02).
	v2Script := "echo VERSION_TWO\n"
	rec = httptest.NewRecorder()
	h.UpdateProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+created.ID, wsID, ownerID, map[string]any{
		"expected_revision": 2, "script": v2Script,
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner script UpdateProgram failed: %d %s", rec.Code, rec.Body.String())
	}
	var v2 ProgramDetailResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &v2)
	if v2.CurrentVersion != 2 || v2.Revision != 3 {
		t.Fatalf("expected v2/rev3, got %+v", v2)
	}
	// Verify v1 is still intact and decrypts to exact v1Script.
	var v1SealedAfter []byte
	if err := testPool.QueryRow(ctx, `SELECT source_sealed FROM program_version WHERE workspace_id = $1 AND program_id = $2 AND version = 1`, wsID, created.ID).Scan(&v1SealedAfter); err != nil {
		t.Fatalf("v1 row missing: %v", err)
	}
	wsUUID, _ := util.ParseUUID(wsID)
	progUUID, _ := util.ParseUUID(created.ID)
	openedV1, err := h.ProgramSecrets.Open(wsUUID, progUUID, 1, v1SealedAfter)
	if err != nil || string(openedV1) != v1Script {
		t.Fatalf("v1 mutated or unreadable: err=%v got=%q", err, string(openedV1))
	}

	// Tampered ciphertext or swapped version AAD fails decryption cleanly (Task 1.3).
	if _, err := h.ProgramSecrets.Open(wsUUID, progUUID, 2, v1SealedAfter); err == nil {
		t.Fatalf("expected AAD mismatch when opening v1 ciphertext as v2")
	}

	// Disable program (AC03).
	rec = httptest.NewRecorder()
	h.DisableProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+created.ID+"/disable", wsID, memberID, map[string]any{
		"expected_revision": 3,
	}), "id", created.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("DisableProgram failed: %d %s", rec.Code, rec.Body.String())
	}
	// Default list hides disabled; include_disabled=true returns it.
	type programListPayload struct {
		Programs []ProgramSummaryResponse `json:"programs"`
		Total    int                      `json:"total"`
	}
	rec = httptest.NewRecorder()
	h.ListPrograms(rec, makeProgramHTTPReq(http.MethodGet, "/api/programs", wsID, memberID, nil))
	var listDefault programListPayload
	_ = json.Unmarshal(rec.Body.Bytes(), &listDefault)
	if len(listDefault.Programs) != 0 {
		t.Fatalf("expected 0 enabled programs, got %d", len(listDefault.Programs))
	}
	rec = httptest.NewRecorder()
	h.ListPrograms(rec, makeProgramHTTPReq(http.MethodGet, "/api/programs?include_disabled=true", wsID, memberID, nil))
	var listAll programListPayload
	_ = json.Unmarshal(rec.Body.Bytes(), &listAll)
	if len(listAll.Programs) != 1 || listAll.Programs[0].DisabledAt == nil {
		t.Fatalf("expected 1 disabled program with include_disabled=true, got %+v", listAll)
	}
}

func TestProgramAuthzAdmissionDedupDaemonLifecycleAndRecovery(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	wsID := fx.Workspace(t, "Prog Exec WS", "prog-exec-"+uuid.NewString()[:8])
	adminID := fx.User(t, "Admin", "admin-"+uuid.NewString()+"@example.test")
	ownerID := fx.User(t, "DaemonOwner", "downer-"+uuid.NewString()+"@example.test")
	sharedID := fx.User(t, "SharedUser", "shared-"+uuid.NewString()+"@example.test")
	outsiderID := fx.User(t, "Outsider", "outsider-"+uuid.NewString()+"@example.test")
	fx.Member(t, wsID, adminID, "admin")
	fx.Member(t, wsID, ownerID, "member")
	fx.Member(t, wsID, sharedID, "member")
	fx.Member(t, wsID, outsiderID, "member")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id = $1`, wsID)
	})

	fx.WorkspaceID = wsID
	privProjID := fx.Project(t, "Private Prog Project", testutil.Cols{"visibility": "private"})
	fx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": wsID, "project_id": privProjID, "user_id": ownerID}, "project_id = $1 AND user_id = $2", privProjID, ownerID)
	fx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": wsID, "project_id": privProjID, "user_id": sharedID}, "project_id = $1 AND user_id = $2", privProjID, sharedID)
	issueID := fx.Issue(t, "Program linked issue", testutil.Cols{"project_id": privProjID})

	daemonID := "daemon-exec-" + uuid.NewString()[:8]
	approvedPath := "/tmp/multica-prog-approved-" + uuid.NewString()[:8]
	unapprovedPath := "/tmp/multica-prog-unapproved-" + uuid.NewString()[:8]

	approvedResID := fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    privProjID,
		"workspace_id":  wsID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(`'{"daemon_id":"` + daemonID + `","local_path":"` + approvedPath + `","execution_mode":"in_place"}'::jsonb`),
	})
	unapprovedResID := fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    privProjID,
		"workspace_id":  wsID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(`'{"daemon_id":"` + daemonID + `","local_path":"` + unapprovedPath + `","execution_mode":"in_place"}'::jsonb`),
	})

	h := cloneHandlerWithProgramCodec(newTestProgramCodec(t))

	// Register daemon owned by ownerID, private, shared only with sharedID, approving only approvedPath.
	rec := httptest.NewRecorder()
	h.RegisterProgramDaemon(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/register", "", "", map[string]any{
		"workspace_id":           wsID,
		"daemon_id":              daemonID,
		"device_name":            "dev-host",
		"bash_supported":         true,
		"visibility":             "private",
		"shared_with":            []string{sharedID},
		"authorized_directories": []string{approvedPath},
	}), ownerID))
	if rec.Code != http.StatusOK {
		t.Fatalf("RegisterProgramDaemon failed: %d %s", rec.Code, rec.Body.String())
	}

	// Create Program.
	rec = httptest.NewRecorder()
	h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, ownerID, map[string]any{
		"name": "exec-prog", "kind": "bash", "script": "echo v1-pinned",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateProgram: %d %s", rec.Code, rec.Body.String())
	}
	var prog ProgramDetailResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &prog)

	// AC04: Workspace admin who is NOT a member of privProjID CANNOT execute on privProjID!
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, adminID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "idempotency_key": "deny-admin",
	}), "id", prog.ID))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
		t.Fatalf("non-member admin should be denied on private project, got %d (%s)", rec.Code, rec.Body.String())
	}

	// AC04: Unapproved directory rejected even for daemon owner!
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, ownerID, map[string]any{
		"project_id": privProjID, "project_resource_id": unapprovedResID, "idempotency_key": "deny-unapproved",
	}), "id", prog.ID))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unapproved directory should be 403, got %d (%s)", rec.Code, rec.Body.String())
	}

	// AC05: Manual HTTP endpoint rejects issue_id (strict JSON).
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, sharedID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "issue_id": issueID,
	}), "id", prog.ID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("manual run with issue_id should be 400, got %d (%s)", rec.Code, rec.Body.String())
	}

	// AC05/AC08: Manual admission with idempotency_key succeeds for sharedID, replays identically, conflicts on different target.
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, sharedID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "idempotency_key": "manual-evt-1",
	}), "id", prog.ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateProgramRun failed: %d %s", rec.Code, rec.Body.String())
	}
	var run1 ProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &run1)
	if run1.State != "queued" || run1.ProgramVersion != 1 || run1.Result.ExitCode != nil {
		t.Fatalf("unexpected run1: %+v", run1)
	}

	// Same idempotency_key + same target -> 200 replay returning identical Run ID.
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, sharedID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "idempotency_key": "manual-evt-1",
	}), "id", prog.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent replay expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var run1Replay ProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &run1Replay)
	if run1Replay.ID != run1.ID {
		t.Fatalf("replay created different run: %s vs %s", run1Replay.ID, run1.ID)
	}

	// Same idempotency_key + different program -> 409 conflict.
	rec = httptest.NewRecorder()
	h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, ownerID, map[string]any{
		"name": "other-prog", "kind": "bash", "script": "echo other",
	}))
	var otherProg ProgramDetailResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &otherProg)

	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+otherProg.ID+"/runs", wsID, sharedID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "idempotency_key": "manual-evt-1",
	}), "id", otherProg.ID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("same event key with different target expected 409, got %d (%s)", rec.Code, rec.Body.String())
	}

	// AC04: Private project Run concealed (404) from outsider.
	rec = httptest.NewRecorder()
	h.GetProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodGet, "/api/program-runs/"+run1.ID, wsID, outsiderID, nil), "id", run1.ID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("outsider GetProgramRun on private project: status=%d want 404", rec.Code)
	}

	// AC04: Delegated agent run with an unauthorized originator principal is rejected.
	wsUUID, _ := util.ParseUUID(wsID)
	ownerUUID, _ := util.ParseUUID(ownerID)
	outsiderUUID, _ := util.ParseUUID(outsiderID)
	reqDel := withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, ownerID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "idempotency_key": "deny-delegated",
	}), "id", prog.ID)
	reqDel = reqDel.WithContext(middleware.WithTaskRun(reqDel.Context(), middleware.TaskRun{
		OriginatorID:  outsiderUUID,
		AccountableID: ownerUUID,
	}))
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, reqDel)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("delegated run with unauthorized originator should be denied, got %d (%s)", rec.Code, rec.Body.String())
	}

	// AC05/AC06/AC08: Shared transactional AdmitProgramRun supports issue, workflow, autopilot origins!
	progUUID, _ := util.ParseUUID(prog.ID)
	projUUID, _ := util.ParseUUID(privProjID)
	resUUID, _ := util.ParseUUID(approvedResID)
	issUUID, _ := util.ParseUUID(issueID)
	for _, tc := range []struct {
		kind    string
		issueID pgtype.UUID
	}{
		{"issue", issUUID},
		{"workflow", issUUID},
		{"autopilot", pgtype.UUID{}},
	} {
		admitted, replayed, err := h.AdmitProgramRun(ctx, AdmitProgramRunInput{
			WorkspaceID:       wsUUID,
			ProgramID:         progUUID,
			ProjectID:         projUUID,
			ProjectResourceID: resUUID,
			IssueID:           tc.issueID,
			SourceKind:        tc.kind,
			SourceID:          "src-" + tc.kind,
			EventID:           "origin-evt-" + tc.kind,
			ActorType:         "member",
			ActorID:           ownerUUID,
			UserID:            ownerUUID,
			Principals:        []pgtype.UUID{ownerUUID},
		})
		if err != nil || replayed || admitted.SourceKind != tc.kind {
			t.Fatalf("AdmitProgramRun(%s) failed: err=%v replayed=%v row=%+v", tc.kind, err, replayed, admitted)
		}
		// Cancel these extra runs right away so daemon claim below picks run1 cleanly.
		_, _ = testPool.Exec(ctx, `UPDATE program_run SET state = 'cancelled', finished_at = now() WHERE id = $1`, admitted.ID)
	}

	// AC06/AC07/AC11/AC13: Claim -> replay same claim_request_id -> Start (one-time) -> Result (server-derived state + redaction + idempotent replay + conflict).
	// First update program to v2 BEFORE claim so we also verify v1 pinning!
	rec = httptest.NewRecorder()
	h.UpdateProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPut, "/api/programs/"+prog.ID, wsID, ownerID, map[string]any{
		"expected_revision": 1, "script": "echo v2-edited",
	}), "id", prog.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("update to v2 failed: %d", rec.Code)
	}

	claimReqID := "claim-req-" + uuid.NewString()
	rec = httptest.NewRecorder()
	h.ClaimProgramRun(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/claim", "", "", map[string]any{
		"daemon_id": daemonID, "workspace_ids": []string{wsID}, "bash_supported": true, "claim_request_id": claimReqID,
	}), ownerID))
	if rec.Code != http.StatusOK {
		t.Fatalf("ClaimProgramRun failed: %d %s", rec.Code, rec.Body.String())
	}
	var grant ClaimProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &grant)
	if grant.RunID != run1.ID || grant.ProgramVersion != 1 || grant.Script != "echo v1-pinned" {
		t.Fatalf("claim did not return pinned v1: %+v", grant)
	}

	// Replay with same claim_request_id before start returns the same Run + ClaimID (no double claim).
	rec = httptest.NewRecorder()
	h.ClaimProgramRun(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/claim", "", "", map[string]any{
		"daemon_id": daemonID, "workspace_ids": []string{wsID}, "bash_supported": true, "claim_request_id": claimReqID,
	}), ownerID))
	if rec.Code != http.StatusOK {
		t.Fatalf("ClaimProgramRun replay failed: %d %s", rec.Code, rec.Body.String())
	}
	var grantReplay ClaimProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &grantReplay)
	if grantReplay.RunID != grant.RunID || grantReplay.ClaimID != grant.ClaimID {
		t.Fatalf("claim replay mismatch: %+v vs %+v", grantReplay, grant)
	}

	// Pre-start normal execution result MUST be rejected with 409 (start not consumed yet).
	zero := 0
	rec = httptest.NewRecorder()
	h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", "", "", map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": grantReplay.ClaimID, "lease_token": grantReplay.LeaseToken,
		"stdout": "fake", "stderr": "", "exitcode": &zero, "terminated_normally": true,
	}), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("pre-start normal result expected 409, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Consume one-time start permission.
	rec = httptest.NewRecorder()
	h.StartProgramRun(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/start", "", "", map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": grantReplay.ClaimID, "lease_token": grantReplay.LeaseToken,
	}), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusOK {
		t.Fatalf("StartProgramRun failed: %d %s", rec.Code, rec.Body.String())
	}

	// Second StartProgramRun MUST fail with 409 (one-time start).
	rec = httptest.NewRecorder()
	h.StartProgramRun(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/start", "", "", map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": grantReplay.ClaimID, "lease_token": grantReplay.LeaseToken,
	}), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second StartProgramRun expected 409, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Oversized result payload (> 256 KiB) -> 413.
	rec = httptest.NewRecorder()
	h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", "", "", map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": grantReplay.ClaimID, "lease_token": grantReplay.LeaseToken,
		"stdout": strings.Repeat("Z", 300*1024), "stderr": "", "exitcode": &zero, "terminated_normally": true,
	}), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized result expected 413, got %d", rec.Code)
	}

	// Server-derived outcome: stdout claims "succeeded", but exitcode=3 -> MUST settle as "failed" with exitcode=3, and redact secrets!
	exitThree := 3
	resultBody := map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": grantReplay.ClaimID, "lease_token": grantReplay.LeaseToken,
		"stdout": `{"status":"succeeded"} token=ghp_0123456789abcdef0123456789abcdef0123`,
		"stderr": "boom", "exitcode": &exitThree, "terminated_normally": true,
	}
	rec = httptest.NewRecorder()
	h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", "", "", resultBody), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusOK {
		t.Fatalf("SubmitProgramRunResult failed: %d %s", rec.Code, rec.Body.String())
	}
	var settled ProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &settled)
	if settled.State != "failed" || settled.Result.ExitCode == nil || *settled.Result.ExitCode != 3 {
		t.Fatalf("expected failed with exitcode=3, got %+v", settled)
	}
	if strings.Contains(settled.Result.Stdout, "ghp_012345") {
		t.Fatalf("server failed to redact secret in stdout: %q", settled.Result.Stdout)
	}

	// Identical result replay -> 200 idempotent (AC13).
	rec = httptest.NewRecorder()
	h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", "", "", resultBody), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent result replay expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Conflicting result replay -> 409 without overwriting (AC13).
	conflictBody := map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": grantReplay.ClaimID, "lease_token": grantReplay.LeaseToken,
		"stdout": "tampered", "stderr": "", "exitcode": &zero, "terminated_normally": true,
	}
	rec = httptest.NewRecorder()
	h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", "", "", conflictBody), ownerID), "id", grant.RunID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflicting result replay expected 409, got %d (%s)", rec.Code, rec.Body.String())
	}

	// AC12/Task 2.4: Lease expiry recovery — started expired run settles as 'expired' (never re-claimed);
	// unstarted expired claim returns to 'queued'.
	rec = httptest.NewRecorder()
	h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+prog.ID+"/runs", wsID, ownerID, map[string]any{
		"project_id": privProjID, "project_resource_id": approvedResID, "idempotency_key": "expire-started",
	}), "id", prog.ID))
	var expRun ProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &expRun)

	// Claim + Start it, then force lease_expires_at into the past via DB time.
	rec = httptest.NewRecorder()
	h.ClaimProgramRun(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/claim", "", "", map[string]any{
		"daemon_id": daemonID, "workspace_ids": []string{wsID}, "bash_supported": true,
	}), ownerID))
	var expGrant ClaimProgramRunResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &expGrant)

	rec = httptest.NewRecorder()
	h.StartProgramRun(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+expRun.ID+"/start", "", "", map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": expGrant.ClaimID, "lease_token": expGrant.LeaseToken,
	}), ownerID), "id", expRun.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("start expRun failed: %d", rec.Code)
	}
	if _, err := testPool.Exec(ctx, `UPDATE program_run SET lease_expires_at = now() - interval '5 seconds' WHERE id = $1`, expRun.ID); err != nil {
		t.Fatalf("backdate lease: %v", err)
	}
	if _, _, err := h.RecoverProgramRuns(ctx); err != nil {
		t.Fatalf("RecoverProgramRuns: %v", err)
	}

	var expState string
	var expExit pgtype.Int4
	if err := testPool.QueryRow(ctx, `SELECT state, result_exitcode FROM program_run WHERE id = $1`, expRun.ID).Scan(&expState, &expExit); err != nil {
		t.Fatalf("query expired run: %v", err)
	}
	if expState != "expired" || expExit.Valid {
		t.Fatalf("started expired run must settle as expired with null exitcode, got state=%q exit=%v", expState, expExit)
	}
	// Claim must NOT re-issue the expired started run!
	rec = httptest.NewRecorder()
	h.ClaimProgramRun(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/claim", "", "", map[string]any{
		"daemon_id": daemonID, "workspace_ids": []string{wsID}, "bash_supported": true,
	}), ownerID))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 (expired started run must never be re-claimed), got %d (%s)", rec.Code, rec.Body.String())
	}
	// Late result on expired run rejected with 409!
	rec = httptest.NewRecorder()
	h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+expRun.ID+"/result", "", "", map[string]any{
		"workspace_id": wsID, "daemon_id": daemonID, "claim_id": expGrant.ClaimID, "lease_token": expGrant.LeaseToken,
		"stdout": "late", "stderr": "", "exitcode": &zero, "terminated_normally": true,
	}), ownerID), "id", expRun.ID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("late result on expired run expected 409, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Suppress unused import check if any
	_ = db.ProgramRun{}
}
