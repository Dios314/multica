package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/testutil"
)

type programFixEnv struct {
	h        *Handler
	wsID     string
	ownerID  string
	memberID string
	daemonID string
	projID   string
	resID    string
	progID   string
	path     string
}

func setupProgramFixWorkspace(t *testing.T, h *Handler, ownerID, memberID, daemonID string) *programFixEnv {
	t.Helper()
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	wsID := fx.Workspace(t, "Prog Fix WS", "prog-fix-"+uuid.NewString()[:8])
	fx.Member(t, wsID, ownerID, "owner")
	fx.Member(t, wsID, memberID, "member")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id = $1`, wsID)
	})

	fx.WorkspaceID = wsID
	projID := fx.Project(t, "Prog Fix Project")
	path := "/tmp/multica-prog-fix-" + uuid.NewString()[:8]
	resID := fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    projID,
		"workspace_id":  wsID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(`'{"daemon_id":"` + daemonID + `","local_path":"` + path + `","execution_mode":"in_place"}'::jsonb`),
	})

	rec := httptest.NewRecorder()
	h.RegisterProgramDaemon(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/register", "", "", map[string]any{
		"workspace_id":           wsID,
		"daemon_id":              daemonID,
		"device_name":            "fix-host",
		"bash_supported":         true,
		"visibility":             "private",
		"authorized_directories": []string{path},
	}), ownerID))
	if rec.Code != http.StatusOK {
		t.Fatalf("RegisterProgramDaemon: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", wsID, ownerID, map[string]any{
		"name": "fix-prog-" + uuid.NewString()[:6], "kind": "bash", "script": "echo fix\n",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateProgram: %d %s", rec.Code, rec.Body.String())
	}
	var prog ProgramDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &prog); err != nil {
		t.Fatalf("unmarshal program: %v", err)
	}

	return &programFixEnv{
		h:        h,
		wsID:     wsID,
		ownerID:  ownerID,
		memberID: memberID,
		daemonID: daemonID,
		projID:   projID,
		resID:    resID,
		progID:   prog.ID,
		path:     path,
	}
}

func (e *programFixEnv) admitRun(t *testing.T, userID, idemKey string) ProgramRunResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+e.progID+"/runs", e.wsID, userID, map[string]any{
		"project_id": e.projID, "project_resource_id": e.resID, "idempotency_key": idemKey,
	}), "id", e.progID))
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("CreateProgramRun(%s): %d %s", idemKey, rec.Code, rec.Body.String())
	}
	var run ProgramRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	return run
}

func (e *programFixEnv) claim(t *testing.T, workspaceIDs []string, claimReqID string) (*httptest.ResponseRecorder, ClaimProgramRunResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.ClaimProgramRun(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/claim", "", "", map[string]any{
		"daemon_id": e.daemonID, "workspace_ids": workspaceIDs, "bash_supported": true, "claim_request_id": claimReqID,
	}), e.ownerID))
	var grant ClaimProgramRunResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &grant); err != nil {
			t.Fatalf("unmarshal grant: %v", err)
		}
	}
	return rec, grant
}

func (e *programFixEnv) start(t *testing.T, grant ClaimProgramRunResponse) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.StartProgramRun(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/start", "", "", map[string]any{
		"workspace_id": grant.WorkspaceID, "daemon_id": grant.DaemonID,
		"claim_id": grant.ClaimID, "lease_token": grant.LeaseToken,
	}), e.ownerID), "id", grant.RunID))
	return rec
}

func (e *programFixEnv) submitResult(t *testing.T, grant ClaimProgramRunResponse, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{
		"workspace_id": grant.WorkspaceID,
		"daemon_id":    grant.DaemonID,
		"claim_id":     grant.ClaimID,
		"lease_token":  grant.LeaseToken,
	}
	for k, v := range body {
		payload[k] = v
	}
	rec := httptest.NewRecorder()
	e.h.SubmitProgramRunResult(rec, withChiParam(withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/"+grant.RunID+"/result", "", "", payload), e.ownerID), "id", grant.RunID))
	return rec
}

func (e *programFixEnv) setExecutionMode(t *testing.T, mode string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`UPDATE project_resource SET resource_ref = jsonb_set(resource_ref, '{execution_mode}', to_jsonb($2::text), true) WHERE id = $1`,
		e.resID, mode); err != nil {
		t.Fatalf("switch resource execution_mode: %v", err)
	}
}

func newProgramFixUsers(t *testing.T) (ownerID, memberID string) {
	t.Helper()
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	ownerID = fx.User(t, "Fix Owner", "fix-owner-"+uuid.NewString()+"@example.test")
	memberID = fx.User(t, "Fix Member", "fix-member-"+uuid.NewString()+"@example.test")
	return ownerID, memberID
}

// F03: one claim request may bind exactly one Run, even when the same request
// is retried after another workspace of the same daemon has queued work.
func TestProgramClaimRequestBindsSingleRunAcrossWorkspaces(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	h := cloneHandlerWithProgramCodec(newTestProgramCodec(t))
	envA := setupProgramFixWorkspace(t, h, ownerID, memberID, daemonID)
	envB := setupProgramFixWorkspace(t, h, ownerID, memberID, daemonID)

	runB := envB.admitRun(t, ownerID, "f03-b")

	claimReqID := "claim-f03-" + uuid.NewString()
	rec, grant := envA.claim(t, []string{envA.wsID, envB.wsID}, claimReqID)
	if rec.Code != http.StatusOK || grant.RunID != runB.ID {
		t.Fatalf("first claim should bind workspace B run: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Work appears in workspace A; retrying the identical claim request must not
	// bind a second Run.
	runA := envA.admitRun(t, ownerID, "f03-a")

	rec2, grant2 := envA.claim(t, []string{envA.wsID, envB.wsID}, claimReqID)
	if rec2.Code != http.StatusOK && rec2.Code != http.StatusNoContent {
		t.Fatalf("claim retry returned %d (%s)", rec2.Code, rec2.Body.String())
	}
	if rec2.Code == http.StatusOK && grant2.RunID != runB.ID {
		t.Fatalf("claim retry bound a second run: got %s want %s", grant2.RunID, runB.ID)
	}

	var bound int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program_run WHERE claim_request_id = $1`, claimReqID).Scan(&bound); err != nil {
		t.Fatalf("count bindings: %v", err)
	}
	if bound != 1 {
		t.Fatalf("expected exactly one run bound to the claim request, got %d", bound)
	}
	var stateA string
	if err := testPool.QueryRow(ctx, `SELECT state FROM program_run WHERE id = $1`, runA.ID).Scan(&stateA); err != nil {
		t.Fatalf("query run A: %v", err)
	}
	if stateA != "queued" {
		t.Fatalf("workspace A run must stay queued, got %q", stateA)
	}

	// Concurrent identical claim requests must still bind a single Run.
	runA2 := envA.admitRun(t, ownerID, "f03-a2")
	runB2 := envB.admitRun(t, ownerID, "f03-b2")
	concurrentReqID := "claim-f03-concurrent-" + uuid.NewString()

	var wg sync.WaitGroup
	codes := make([]int, 2)
	runIDs := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, g := envA.claim(t, []string{envA.wsID, envB.wsID}, concurrentReqID)
			codes[idx] = r.Code
			runIDs[idx] = g.RunID
		}(i)
	}
	wg.Wait()

	for _, code := range codes {
		if code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("concurrent claim returned %d", code)
		}
	}
	if codes[0] == http.StatusOK && codes[1] == http.StatusOK && runIDs[0] != runIDs[1] {
		t.Fatalf("concurrent identical claim requests bound two runs: %s and %s", runIDs[0], runIDs[1])
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program_run WHERE claim_request_id = $1`, concurrentReqID).Scan(&bound); err != nil {
		t.Fatalf("count concurrent bindings: %v", err)
	}
	if bound != 1 {
		t.Fatalf("expected exactly one concurrent binding, got %d", bound)
	}
	for _, id := range []string{runA2.ID, runB2.ID} {
		var st string
		if err := testPool.QueryRow(ctx, `SELECT state FROM program_run WHERE id = $1`, id).Scan(&st); err != nil {
			t.Fatalf("query run %s: %v", id, err)
		}
		if st != "queued" && st != "claimed" {
			t.Fatalf("run %s must remain queued or claimed, got %q", id, st)
		}
	}
}

// F04: runs whose target configuration can never match again are terminated
// with a safe reason instead of blocking the bounded claim window.
func TestProgramUndeliverableRunsDoNotBlockQueue(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	stale := make([]string, 0, 32)
	for range 32 {
		stale = append(stale, env.admitRun(t, ownerID, "f04-stale-"+uuid.NewString()).ID)
	}
	env.setExecutionMode(t, "worktree")
	fresh := env.admitRun(t, ownerID, "f04-fresh-"+uuid.NewString())

	rec, grant := env.claim(t, []string{env.wsID}, "claim-f04-"+uuid.NewString())
	if rec.Code != http.StatusOK {
		t.Fatalf("claim must reach the valid run behind fenced rows: %d %s", rec.Code, rec.Body.String())
	}
	if grant.RunID != fresh.ID {
		t.Fatalf("claim bound %s, want the currently valid run %s", grant.RunID, fresh.ID)
	}

	for _, id := range stale {
		var state, reason string
		var exitcode *int32
		if err := testPool.QueryRow(ctx,
			`SELECT state, result_reason, result_exitcode FROM program_run WHERE id = $1`, id,
		).Scan(&state, &reason, &exitcode); err != nil {
			t.Fatalf("query stale run %s: %v", id, err)
		}
		if state != "failed" || reason == "" || exitcode != nil {
			t.Fatalf("stale run %s must terminate with a safe reason and null exitcode, got state=%q reason=%q exit=%v", id, state, reason, exitcode)
		}
	}
}

// F05: a result reported after the bound resource changed must be rejected
// like a heartbeat would stop the run, and must not settle it.
func TestProgramResultRejectedAfterResourceChanged(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	run := env.admitRun(t, ownerID, "f05-run")
	rec, grant := env.claim(t, []string{env.wsID}, "claim-f05-"+uuid.NewString())
	if rec.Code != http.StatusOK || grant.RunID != run.ID {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	if startRec := env.start(t, grant); startRec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", startRec.Code, startRec.Body.String())
	}

	env.setExecutionMode(t, "worktree")

	zero := 0
	res := env.submitResult(t, grant, map[string]any{
		"stdout": "late", "stderr": "", "exitcode": &zero, "terminated_normally": true,
	})
	if res.Code != http.StatusConflict {
		t.Fatalf("result after resource change expected 409, got %d (%s)", res.Code, res.Body.String())
	}
	if !strings.Contains(res.Body.String(), "resource_changed") {
		t.Fatalf("expected resource_changed code, got %s", res.Body.String())
	}

	var state string
	var exitcode *int32
	if err := testPool.QueryRow(ctx, `SELECT state, result_exitcode FROM program_run WHERE id = $1`, run.ID).Scan(&state, &exitcode); err != nil {
		t.Fatalf("query run: %v", err)
	}
	if state != "running" || exitcode != nil {
		t.Fatalf("rejected result must not settle the run, got state=%q exit=%v", state, exitcode)
	}
}

// F07: an exit code outside the Bash range is rejected before any settlement.
func TestProgramResultRejectsOutOfRangeExitCode(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	run := env.admitRun(t, ownerID, "f07-run")
	rec, grant := env.claim(t, []string{env.wsID}, "claim-f07-"+uuid.NewString())
	if rec.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	if startRec := env.start(t, grant); startRec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", startRec.Code, startRec.Body.String())
	}

	for _, bad := range []int{4294967296, -1, 256} {
		code := bad
		res := env.submitResult(t, grant, map[string]any{
			"stdout": "x", "stderr": "", "exitcode": &code, "terminated_normally": true,
		})
		if res.Code != http.StatusBadRequest {
			t.Fatalf("exitcode %d expected 400, got %d (%s)", bad, res.Code, res.Body.String())
		}
	}

	var state string
	var exitcode *int32
	if err := testPool.QueryRow(ctx, `SELECT state, result_exitcode FROM program_run WHERE id = $1`, run.ID).Scan(&state, &exitcode); err != nil {
		t.Fatalf("query run: %v", err)
	}
	if state != "running" || exitcode != nil {
		t.Fatalf("rejected exit code must not settle the run, got state=%q exit=%v", state, exitcode)
	}
}

// F08: invalid UTF-8 script bytes are rejected before JSON decoding replaces them.
func TestProgramRejectsInvalidUTF8Script(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	rawBody := []byte("{\"name\":\"bad-utf8-create\",\"kind\":\"bash\",\"script\":\"echo \xff\"}")
	req := httptest.NewRequest(http.MethodPost, "/api/programs", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-ID", env.wsID)
	req.Header.Set("X-User-ID", ownerID)
	rec := httptest.NewRecorder()
	env.h.CreateProgram(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid UTF-8 create expected 400, got %d (%s)", rec.Code, rec.Body.String())
	}
	if n := countProgramsNamed(t, ctx, env.wsID, "bad-utf8-create"); n != 0 {
		t.Fatalf("invalid UTF-8 create must not persist a program, found %d", n)
	}

	rawUpdate := []byte("{\"expected_revision\":1,\"script\":\"echo \xff\"}")
	ureq := httptest.NewRequest(http.MethodPut, "/api/programs/"+env.progID, bytes.NewReader(rawUpdate))
	ureq.Header.Set("Content-Type", "application/json")
	ureq.Header.Set("X-Workspace-ID", env.wsID)
	ureq.Header.Set("X-User-ID", ownerID)
	urec := httptest.NewRecorder()
	env.h.UpdateProgram(urec, withChiParam(ureq, "id", env.progID))
	if urec.Code != http.StatusBadRequest {
		t.Fatalf("invalid UTF-8 update expected 400, got %d (%s)", urec.Code, urec.Body.String())
	}
	var versions int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program_version WHERE program_id = $1`, env.progID).Scan(&versions); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if versions != 1 {
		t.Fatalf("invalid UTF-8 update must not create a version, got %d", versions)
	}
}

// W01: the server never mints an idempotency key; a missing key is rejected and
// a repeated caller-stable key returns the original Run.
func TestProgramRunRequiresCallerIdempotencyKey(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	rec := httptest.NewRecorder()
	env.h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+env.progID+"/runs", env.wsID, ownerID, map[string]any{
		"project_id": env.projID, "project_resource_id": env.resID,
	}), "id", env.progID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing idempotency key expected 400, got %d (%s)", rec.Code, rec.Body.String())
	}
	var runs int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program_run WHERE workspace_id = $1`, env.wsID).Scan(&runs); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if runs != 0 {
		t.Fatalf("missing key must not create a run, got %d", runs)
	}

	key := "w01-" + uuid.NewString()
	first := env.admitRun(t, ownerID, key)
	second := env.admitRun(t, ownerID, key)
	if first.ID != second.ID {
		t.Fatalf("repeated key must replay the original run: %s vs %s", first.ID, second.ID)
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program_run WHERE workspace_id = $1`, env.wsID).Scan(&runs); err != nil {
		t.Fatalf("count runs after replay: %v", err)
	}
	if runs != 1 {
		t.Fatalf("expected exactly one run for the repeated key, got %d", runs)
	}
}

// W02: name filter, pagination and manager-gated source access on the API.
func TestProgramListPaginationNameFilterAndSourceAccess(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-fix-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	otherName := "other-" + uuid.NewString()[:6]
	rec := httptest.NewRecorder()
	env.h.CreateProgram(rec, makeProgramHTTPReq(http.MethodPost, "/api/programs", env.wsID, ownerID, map[string]any{
		"name": otherName, "kind": "bash", "script": "echo other\n",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create second program: %d %s", rec.Code, rec.Body.String())
	}

	type programListPayload struct {
		Programs []ProgramSummaryResponse `json:"programs"`
		Total    int                      `json:"total"`
	}
	list := func(query string) programListPayload {
		t.Helper()
		r := httptest.NewRecorder()
		env.h.ListPrograms(r, makeProgramHTTPReq(http.MethodGet, "/api/programs"+query, env.wsID, ownerID, nil))
		if r.Code != http.StatusOK {
			t.Fatalf("ListPrograms(%s): %d %s", query, r.Code, r.Body.String())
		}
		var out programListPayload
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal list: %v", err)
		}
		return out
	}

	if got := list("?limit=1"); len(got.Programs) != 1 {
		t.Fatalf("limit=1 must return one program, got %d", len(got.Programs))
	}
	if got := list("?limit=1&offset=1"); len(got.Programs) != 1 {
		t.Fatalf("offset page must return one program, got %d", len(got.Programs))
	}
	if all := list(""); len(all.Programs) != 2 {
		t.Fatalf("unpaginated list must return both programs, got %d", len(all.Programs))
	}
	filtered := list("?name=" + otherName)
	if len(filtered.Programs) != 1 || filtered.Programs[0].Name != otherName {
		t.Fatalf("name filter returned %+v", filtered.Programs)
	}

	// Source access stays manager-only.
	memberRec := httptest.NewRecorder()
	env.h.GetProgram(memberRec, withChiParam(makeProgramHTTPReq(http.MethodGet, "/api/programs/"+env.progID+"?include_source=true", env.wsID, memberID, nil), "id", env.progID))
	if memberRec.Code != http.StatusForbidden {
		t.Fatalf("non-manager include_source expected 403, got %d (%s)", memberRec.Code, memberRec.Body.String())
	}
	ownerRec := httptest.NewRecorder()
	env.h.GetProgram(ownerRec, withChiParam(makeProgramHTTPReq(http.MethodGet, "/api/programs/"+env.progID+"?include_source=true", env.wsID, ownerID, nil), "id", env.progID))
	if ownerRec.Code != http.StatusOK {
		t.Fatalf("manager include_source expected 200, got %d (%s)", ownerRec.Code, ownerRec.Body.String())
	}
	var detail ProgramDetailResponse
	if err := json.Unmarshal(ownerRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if detail.Script == nil || *detail.Script != "echo fix\n" {
		t.Fatalf("manager detail must carry exact source, got %v", detail.Script)
	}
}

func countProgramsNamed(t *testing.T, ctx context.Context, wsID, name string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program WHERE workspace_id = $1 AND name = $2`, wsID, name).Scan(&n); err != nil {
		t.Fatalf("count programs: %v", err)
	}
	return n
}

func (e *programFixEnv) registerDaemon(t *testing.T, visibility string, sharedWith []string, authorizedDirs []string) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.RegisterProgramDaemon(rec, withDaemonUser(makeProgramHTTPReq(http.MethodPost, "/api/daemon/program-runs/register", "", "", map[string]any{
		"workspace_id":           e.wsID,
		"daemon_id":              e.daemonID,
		"device_name":            "fix-host",
		"bash_supported":         true,
		"visibility":             visibility,
		"shared_with":            sharedWith,
		"authorized_directories": authorizedDirs,
	}), e.ownerID))
	if rec.Code != http.StatusOK {
		t.Fatalf("RegisterProgramDaemon: %d %s", rec.Code, rec.Body.String())
	}
}

func (e *programFixEnv) admitRunForTarget(t *testing.T, userID, projID, resID, idemKey string) ProgramRunResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.CreateProgramRun(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+e.progID+"/runs", e.wsID, userID, map[string]any{
		"project_id": projID, "project_resource_id": resID, "idempotency_key": idemKey,
	}), "id", e.progID))
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("CreateProgramRun(%s): %d %s", idemKey, rec.Code, rec.Body.String())
	}
	var run ProgramRunResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	return run
}

func (e *programFixEnv) setLocalPath(t *testing.T, resID, newPath string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`UPDATE project_resource SET resource_ref = jsonb_set(resource_ref, '{local_path}', to_jsonb($2::text), true) WHERE id = $1`,
		resID, newPath); err != nil {
		t.Fatalf("update resource local_path: %v", err)
	}
}

// F03 (AC07): once a claim_request_id binds a Run in workspace B, expiry +
// recovery of that unstarted lease and Handler reconstruction must never allow
// replaying the same claim_request_id (sequentially or concurrently) to rebind
// to a Run in workspace A. The old grant must fail start, while fresh claim
// requests still claim both Runs normally.
func TestProgramClaimRequestDoesNotRebindAfterExpiredUnstartedRecovery(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()
	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-f03-exp-" + uuid.NewString()[:8]
	codec := newTestProgramCodec(t)
	h1 := cloneHandlerWithProgramCodec(codec)
	envA := setupProgramFixWorkspace(t, h1, ownerID, memberID, daemonID)
	envB := setupProgramFixWorkspace(t, h1, ownerID, memberID, daemonID)

	// 1. Only workspace B has queued work; claim with [A, B] and fixed key binds B.
	runB := envB.admitRun(t, ownerID, "f03-exp-b")
	claimReqID := "claim-f03-exp-" + uuid.NewString()

	rec1, grantB := envA.claim(t, []string{envA.wsID, envB.wsID}, claimReqID)
	if rec1.Code != http.StatusOK || grantB.RunID != runB.ID {
		t.Fatalf("initial claim expected run B %s, got code=%d run=%s body=%s", runB.ID, rec1.Code, grantB.RunID, rec1.Body.String())
	}

	// 2. Workspace A enqueues work; B never starts and its lease expires.
	runA := envA.admitRun(t, ownerID, "f03-exp-a")
	if _, err := testPool.Exec(ctx, `UPDATE program_run SET lease_expires_at = now() - interval '10 seconds' WHERE id = $1`, runB.ID); err != nil {
		t.Fatalf("expire run B lease: %v", err)
	}
	if _, requeued, err := h1.RecoverProgramRuns(ctx); err != nil {
		t.Fatalf("RecoverProgramRuns: %v", err)
	} else if requeued < 1 {
		t.Fatalf("expected at least 1 requeued unstarted run, got %d", requeued)
	}

	// 3. Rebuild Handler to prove persistence survives restart without in-memory state.
	h2 := cloneHandlerWithProgramCodec(codec)
	envA.h = h2
	envB.h = h2

	// Old grant on B must be fenced.
	if oldStart := envB.start(t, grantB); oldStart.Code != http.StatusForbidden {
		t.Fatalf("old expired grant start expected 403, got %d (%s)", oldStart.Code, oldStart.Body.String())
	}

	// Replaying the identical claim_request_id on [A, B] must NOT rebind to A.
	recReplay, grantReplay := envA.claim(t, []string{envA.wsID, envB.wsID}, claimReqID)
	if recReplay.Code != http.StatusNoContent {
		t.Fatalf("replaying expired claim_request_id must return 204 and never rebind to A; got %d (run=%s body=%s)",
			recReplay.Code, grantReplay.RunID, recReplay.Body.String())
	}

	// Concurrent replays of the same expired key against rebuilt Handlers must also never rebind.
	var wg sync.WaitGroup
	replayCodes := make([]int, 4)
	replayRuns := make([]string, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			hConcurrent := cloneHandlerWithProgramCodec(codec)
			localEnv := *envA
			localEnv.h = hConcurrent
			r, g := localEnv.claim(t, []string{envA.wsID, envB.wsID}, claimReqID)
			replayCodes[idx] = r.Code
			replayRuns[idx] = g.RunID
		}(i)
	}
	wg.Wait()
	for i, code := range replayCodes {
		if code != http.StatusNoContent {
			t.Fatalf("concurrent replay[%d] expected 204, got %d (run=%s)", i, code, replayRuns[i])
		}
	}

	for name, id := range map[string]string{"runA": runA.ID, "runB": runB.ID} {
		var state string
		if err := testPool.QueryRow(ctx, `SELECT state FROM program_run WHERE id = $1`, id).Scan(&state); err != nil {
			t.Fatalf("query %s: %v", name, err)
		}
		if state != "queued" {
			t.Fatalf("%s must remain queued after expired-key replay, got %q", name, state)
		}
	}

	// 4. Fresh claim requests must still claim A and B cleanly.
	recFresh1, grantFresh1 := envA.claim(t, []string{envA.wsID, envB.wsID}, "claim-f03-fresh-1-"+uuid.NewString())
	if recFresh1.Code != http.StatusOK || grantFresh1.RunID != runA.ID {
		t.Fatalf("first fresh claim expected run A %s, got code=%d run=%s body=%s", runA.ID, recFresh1.Code, grantFresh1.RunID, recFresh1.Body.String())
	}
	if startA := envA.start(t, grantFresh1); startA.Code != http.StatusOK {
		t.Fatalf("start run A with fresh grant expected 200, got %d (%s)", startA.Code, startA.Body.String())
	}

	recFresh2, grantFresh2 := envA.claim(t, []string{envA.wsID, envB.wsID}, "claim-f03-fresh-2-"+uuid.NewString())
	if recFresh2.Code != http.StatusOK || grantFresh2.RunID != runB.ID {
		t.Fatalf("second fresh claim expected run B %s, got code=%d run=%s body=%s", runB.ID, recFresh2.Code, grantFresh2.RunID, recFresh2.Body.String())
	}
	if oldStartAgain := envB.start(t, grantB); oldStartAgain.Code != http.StatusForbidden {
		t.Fatalf("stale grant B must stay rejected after B is reclaimed, got %d (%s)", oldStartAgain.Code, oldStartAgain.Body.String())
	}
	if startB := envB.start(t, grantFresh2); startB.Code != http.StatusOK {
		t.Fatalf("start run B with fresh grant expected 200, got %d (%s)", startB.Code, startB.Body.String())
	}

	// 5. Even after runB has been reclaimed by a newer key (overwriting program_run.claim_request_id)
	//    and another fresh Handler is constructed, replaying the original claimReqID must STILL not bind a new run in A.
	runA2 := envA.admitRun(t, ownerID, "f03-exp-a2")
	envA.h = cloneHandlerWithProgramCodec(codec)
	recLateReplay, grantLateReplay := envA.claim(t, []string{envA.wsID, envB.wsID}, claimReqID)
	if recLateReplay.Code != http.StatusNoContent {
		t.Fatalf("late replay after B reclaimed must stay 204, got %d (run=%s body=%s)", recLateReplay.Code, grantLateReplay.RunID, recLateReplay.Body.String())
	}
	var stateA2 string
	if err := testPool.QueryRow(ctx, `SELECT state FROM program_run WHERE id = $1`, runA2.ID).Scan(&stateA2); err != nil {
		t.Fatalf("query runA2: %v", err)
	}
	if stateA2 != "queued" {
		t.Fatalf("runA2 must remain queued after late replay of old key, got %q", stateA2)
	}
}

// F04 (AC04/08/11): when queued Runs' bound project_resource path mutates to an
// unauthorized directory, claim must terminate them with a safe reason and null
// exitcode rather than stalling on the first 32 rows, allowing the 33rd (and
// multi-page) authorized Run to be claimed without manual cancellation.
func TestProgramClaimUnauthorizedPathChangeFencesAndUnblocks(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()

	for _, tc := range []struct {
		name       string
		staleCount int
		addValid   bool
	}{
		{name: "32_stale_then_33rd_valid", staleCount: 32, addValid: true},
		{name: "multipage_70_stale_then_71st_valid", staleCount: 70, addValid: true},
		{name: "35_stale_with_no_valid_returns_204", staleCount: 35, addValid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ownerID, memberID := newProgramFixUsers(t)
			daemonID := "daemon-f04-path-" + uuid.NewString()[:8]
			env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

			// Second project & resource pointing to a separate authorized directory on the same daemon.
			fx := testutil.New(testPool, env.wsID, ownerID)
			proj2ID := fx.Project(t, "Prog Fix Project 2")
			path2 := "/tmp/multica-prog-fix-valid2-" + uuid.NewString()[:8]
			res2ID := fx.Insert(t, "project_resource", testutil.Cols{
				"project_id":    proj2ID,
				"workspace_id":  env.wsID,
				"resource_type": "local_directory",
				"resource_ref":  testutil.Raw(`'{"daemon_id":"` + daemonID + `","local_path":"` + path2 + `","execution_mode":"in_place"}'::jsonb`),
			})
			env.registerDaemon(t, "private", nil, []string{env.path, path2})

			staleIDs := make([]string, 0, tc.staleCount)
			for range tc.staleCount {
				staleIDs = append(staleIDs, env.admitRun(t, ownerID, "f04-path-stale-"+uuid.NewString()).ID)
			}

			// Mutate resource 1's local_path to a directory the daemon does NOT authorize.
			unauthPath := "/tmp/multica-prog-fix-unauth-" + uuid.NewString()[:8]
			env.setLocalPath(t, env.resID, unauthPath)

			var validRun ProgramRunResponse
			if tc.addValid {
				validRun = env.admitRunForTarget(t, ownerID, proj2ID, res2ID, "f04-path-valid-"+uuid.NewString())
			}

			rec, grant := env.claim(t, []string{env.wsID}, "claim-f04-path-"+uuid.NewString())
			if tc.addValid {
				if rec.Code != http.StatusOK || grant.RunID != validRun.ID {
					t.Fatalf("expected to claim valid run %s behind %d path-changed runs, got code=%d run=%s body=%s",
						validRun.ID, tc.staleCount, rec.Code, grant.RunID, rec.Body.String())
				}
			} else {
				if rec.Code != http.StatusNoContent {
					t.Fatalf("expected 204 when only stale runs exist, got %d (%s)", rec.Code, rec.Body.String())
				}
			}

			for i, id := range staleIDs {
				var state, reason string
				var exitcode *int32
				if err := testPool.QueryRow(ctx,
					`SELECT state, result_reason, result_exitcode FROM program_run WHERE id = $1`, id,
				).Scan(&state, &reason, &exitcode); err != nil {
					t.Fatalf("query stale run[%d] %s: %v", i, id, err)
				}
				if state != "failed" || reason != "resource_changed" || exitcode != nil {
					t.Fatalf("stale run[%d] %s must terminate as failed/resource_changed with null exitcode, got state=%q reason=%q exit=%v",
						i, id, state, reason, exitcode)
				}
			}
		})
	}
}

// F04 (AC04/08/11): when an initiator loses daemon sharing permission, their
// queued Runs must neither execute nor block subsequent authorized Runs across
// 32+ rows, multiple pages, empty-claimable scans, and concurrent claims.
func TestProgramClaimRevokedShareDoesNotBlockSubsequentPagesOrConcurrentClaims(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()

	t.Run("32_revoked_then_33rd_valid", func(t *testing.T) {
		ownerID, memberID := newProgramFixUsers(t)
		daemonID := "daemon-f04-share32-" + uuid.NewString()[:8]
		env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)
		env.registerDaemon(t, "private", []string{memberID}, []string{env.path})

		revokedIDs := make([]string, 0, 32)
		for range 32 {
			revokedIDs = append(revokedIDs, env.admitRun(t, memberID, "f04-rev32-"+uuid.NewString()).ID)
		}

		// Revoke memberID's sharing access.
		env.registerDaemon(t, "private", []string{}, []string{env.path})

		validRun := env.admitRun(t, ownerID, "f04-owner-33-"+uuid.NewString())

		rec, grant := env.claim(t, []string{env.wsID}, "claim-f04-rev32-"+uuid.NewString())
		if rec.Code != http.StatusOK || grant.RunID != validRun.ID {
			t.Fatalf("expected 33rd owner run %s to be claimed behind 32 revoked runs, got code=%d run=%s body=%s",
				validRun.ID, rec.Code, grant.RunID, rec.Body.String())
		}

		for i, id := range revokedIDs {
			var state, reason string
			if err := testPool.QueryRow(ctx, `SELECT state, result_reason FROM program_run WHERE id = $1`, id).Scan(&state, &reason); err != nil {
				t.Fatalf("query revoked run[%d] %s: %v", i, id, err)
			}
			if state != "queued" || reason != "" {
				t.Fatalf("temporarily revoked run[%d] %s must stay queued without executing, got state=%q reason=%q", i, id, state, reason)
			}
		}
	})

	t.Run("multipage_no_claimable_and_concurrent_claims", func(t *testing.T) {
		ownerID, memberID := newProgramFixUsers(t)
		daemonID := "daemon-f04-share70-" + uuid.NewString()[:8]
		env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)
		env.registerDaemon(t, "private", []string{memberID}, []string{env.path})

		const revokedCount = 70 // spans > 2 pages of 32
		revokedIDs := make([]string, 0, revokedCount)
		revokedSet := make(map[string]struct{}, revokedCount)
		for range revokedCount {
			id := env.admitRun(t, memberID, "f04-rev70-"+uuid.NewString()).ID
			revokedIDs = append(revokedIDs, id)
			revokedSet[id] = struct{}{}
		}

		// Revoke sharing for memberID.
		env.registerDaemon(t, "private", []string{}, []string{env.path})

		// 1. No claimable work behind 70 revoked rows -> must return 204 cleanly without looping.
		recNone, _ := env.claim(t, []string{env.wsID}, "claim-f04-none-"+uuid.NewString())
		if recNone.Code != http.StatusNoContent {
			t.Fatalf("expected 204 when only %d revoked runs exist, got %d (%s)", revokedCount, recNone.Code, recNone.Body.String())
		}

		// 2. Enqueue one authorized Run behind 70 revoked rows and verify a single
		//    sequential multi-page claim reaches it without re-scanning or looping.
		seqValid := env.admitRun(t, ownerID, "f04-owner-mp-seq-"+uuid.NewString())
		recSeq, grantSeq := env.claim(t, []string{env.wsID}, "claim-f04-seq-"+uuid.NewString())
		if recSeq.Code != http.StatusOK || grantSeq.RunID != seqValid.ID {
			t.Fatalf("sequential multipage claim expected %s behind %d revoked runs, got code=%d run=%s body=%s",
				seqValid.ID, revokedCount, recSeq.Code, grantSeq.RunID, recSeq.Body.String())
		}

		// 3. Enqueue 4 authorized owner Runs after the 70 revoked rows and claim concurrently.
		validIDs := make(map[string]struct{}, 4)
		for range 4 {
			r := env.admitRun(t, ownerID, "f04-owner-mp-"+uuid.NewString())
			validIDs[r.ID] = struct{}{}
		}

		var wg sync.WaitGroup
		codes := make([]int, 4)
		claimedIDs := make([]string, 4)
		for i := range 4 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				r, g := env.claim(t, []string{env.wsID}, "claim-f04-conc-"+uuid.NewString())
				codes[idx] = r.Code
				claimedIDs[idx] = g.RunID
			}(i)
		}
		wg.Wait()

		seenClaimed := make(map[string]struct{}, 4)
		for i := range 4 {
			if codes[i] != http.StatusOK {
				t.Fatalf("concurrent claim[%d] expected 200, got %d", i, codes[i])
			}
			if _, isRevoked := revokedSet[claimedIDs[i]]; isRevoked {
				t.Fatalf("concurrent claim[%d] illegally claimed revoked run %s", i, claimedIDs[i])
			}
			if _, isValid := validIDs[claimedIDs[i]]; !isValid {
				t.Fatalf("concurrent claim[%d] claimed unexpected run %s", i, claimedIDs[i])
			}
			if _, dup := seenClaimed[claimedIDs[i]]; dup {
				t.Fatalf("concurrent claims double-claimed run %s", claimedIDs[i])
			}
			seenClaimed[claimedIDs[i]] = struct{}{}
		}
		if len(seenClaimed) != 4 {
			t.Fatalf("expected all 4 valid runs to be claimed concurrently, got %d", len(seenClaimed))
		}

		// 3. Subsequent claim with only the 70 revoked runs left returns 204 again.
		recAfter, _ := env.claim(t, []string{env.wsID}, "claim-f04-after-"+uuid.NewString())
		if recAfter.Code != http.StatusNoContent {
			t.Fatalf("expected 204 after all valid runs claimed, got %d (%s)", recAfter.Code, recAfter.Body.String())
		}

		// 4. All 70 revoked runs remain untouched in queued state.
		for i, id := range revokedIDs {
			var state, reason string
			if err := testPool.QueryRow(ctx, `SELECT state, result_reason FROM program_run WHERE id = $1`, id).Scan(&state, &reason); err != nil {
				t.Fatalf("query revoked run[%d] %s: %v", i, id, err)
			}
			if state != "queued" || reason != "" {
				t.Fatalf("revoked run[%d] %s must remain queued, got state=%q reason=%q", i, id, state, reason)
			}
		}

		// 5. Restoring sharing allows the previously queued revoked runs to be claimed normally.
		env.registerDaemon(t, "private", []string{memberID}, []string{env.path})
		recRestored, grantRestored := env.claim(t, []string{env.wsID}, "claim-f04-restored-"+uuid.NewString())
		if recRestored.Code != http.StatusOK {
			t.Fatalf("expected 200 after restoring sharing, got %d (%s)", recRestored.Code, recRestored.Body.String())
		}
		if _, wasRevoked := revokedSet[grantRestored.RunID]; !wasRevoked {
			t.Fatalf("expected restored claim to pick one of the previously queued runs, got %s", grantRestored.RunID)
		}
	})
}

func seedBulkQueuedProgramRuns(t *testing.T, ctx context.Context, templateRunID string, extraCount int) {
	t.Helper()
	if _, err := testPool.Exec(ctx, `
		UPDATE program_run
		SET created_at = now() - interval '2 hours',
		    updated_at = now() - interval '2 hours'
		WHERE id = $1
	`, templateRunID); err != nil {
		t.Fatalf("backdate template run: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO program_run (
			id, workspace_id, program_id, program_version, source_sha256,
			project_id, project_resource_id, resource_fingerprint, daemon_id, daemon_owner_id,
			source_kind, source_id, event_id, issue_id, target_fingerprint,
			initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids,
			state, created_at, updated_at
		)
		SELECT
			gen_random_uuid(), workspace_id, program_id, program_version, source_sha256,
			project_id, project_resource_id, resource_fingerprint, daemon_id, daemon_owner_id,
			source_kind, source_id, event_id || '-bulk-' || g::text, issue_id, target_fingerprint,
			initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids,
			'queued',
			created_at + (g * interval '1 microsecond'),
			updated_at + (g * interval '1 microsecond')
		FROM program_run, generate_series(1, $2) AS g
		WHERE id = $1
	`, templateRunID, extraCount); err != nil {
		t.Fatalf("seed %d bulk queued runs: %v", extraCount, err)
	}
}

// F04 (AC04/08/11): large queues of temporarily revoked Runs (32,768 direct and
// 16,384 over loopback HTTP with the real daemon client's 15s deadline) must
// never block subsequent authorized Runs or require manual cancellation.
func TestProgramClaimLargeRevokedShareQueueUnblocksValidRun(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()

	t.Run("direct_32768_revoked_then_owner_valid", func(t *testing.T) {
		const revokedTotal = 32768
		ownerID, memberID := newProgramFixUsers(t)
		daemonID := "daemon-f04-32k-" + uuid.NewString()[:8]
		env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)
		env.registerDaemon(t, "private", []string{memberID}, []string{env.path})

		seed := env.admitRun(t, memberID, "f04-32k-seed-"+uuid.NewString())
		seedBulkQueuedProgramRuns(t, ctx, seed.ID, revokedTotal-1)

		// Revoke sharing for memberID and enqueue one authorized owner Run at the tail.
		env.registerDaemon(t, "private", []string{}, []string{env.path})
		ownerRun := env.admitRun(t, ownerID, "f04-32k-owner-"+uuid.NewString())

		// Direct server polling with distinct fresh keys must claim ownerRun without
		// stalling in 204 on the 32,768-row revoked prefix.
		var claimed bool
		var grant ClaimProgramRunResponse
		for attempt := 1; attempt <= 2; attempt++ {
			rec, g := env.claim(t, []string{env.wsID}, "claim-f04-32k-"+uuid.NewString())
			if rec.Code == http.StatusOK {
				claimed = true
				grant = g
				break
			}
			if rec.Code != http.StatusNoContent {
				t.Fatalf("direct claim attempt %d unexpected status %d: %s", attempt, rec.Code, rec.Body.String())
			}
		}
		if !claimed || grant.RunID != ownerRun.ID {
			t.Fatalf("expected direct polling behind %d revoked runs to claim owner run %s, claimed=%v got=%s",
				revokedTotal, ownerRun.ID, claimed, grant.RunID)
		}
		if startRec := env.start(t, grant); startRec.Code != http.StatusOK {
			t.Fatalf("start owner run expected 200, got %d (%s)", startRec.Code, startRec.Body.String())
		}

		// All 32,768 revoked Runs must remain queued and untouched.
		var stillQueued int
		if err := testPool.QueryRow(ctx,
			`SELECT count(*) FROM program_run WHERE workspace_id = $1 AND state = 'queued' AND result_reason = ''`,
			env.wsID,
		).Scan(&stillQueued); err != nil {
			t.Fatalf("count remaining queued runs: %v", err)
		}
		if stillQueued != revokedTotal {
			t.Fatalf("expected all %d revoked runs to stay queued with empty reason, got %d", revokedTotal, stillQueued)
		}

		// No more authorized runs remain: next poll returns 204.
		recEmpty, _ := env.claim(t, []string{env.wsID}, "claim-f04-32k-empty-"+uuid.NewString())
		if recEmpty.Code != http.StatusNoContent {
			t.Fatalf("expected 204 when only revoked runs remain, got %d (%s)", recEmpty.Code, recEmpty.Body.String())
		}

		// Restoring sharing makes the previously queued member runs deliverable again.
		env.registerDaemon(t, "private", []string{memberID}, []string{env.path})
		recRestored, restoredGrant := env.claim(t, []string{env.wsID}, "claim-f04-32k-restored-"+uuid.NewString())
		if recRestored.Code != http.StatusOK || restoredGrant.RunID == ownerRun.ID {
			t.Fatalf("expected restored sharing to claim a member run, got code=%d run=%s body=%s",
				recRestored.Code, restoredGrant.RunID, recRestored.Body.String())
		}
	})

	t.Run("daemon_http_client_16384_revoked_same_key_within_15s", func(t *testing.T) {
		const revokedTotal = 16384
		ownerID, memberID := newProgramFixUsers(t)
		daemonID := "daemon-f04-16k-" + uuid.NewString()[:8]
		env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)
		env.registerDaemon(t, "private", []string{memberID}, []string{env.path})

		seed := env.admitRun(t, memberID, "f04-16k-seed-"+uuid.NewString())
		seedBulkQueuedProgramRuns(t, ctx, seed.ID, revokedTotal-1)

		// Revoke sharing and admit one authorized owner Run at the tail.
		env.registerDaemon(t, "private", []string{}, []string{env.path})
		ownerRun := env.admitRun(t, ownerID, "f04-16k-owner-"+uuid.NewString())

		// Expose real ClaimProgramRun over loopback HTTP with daemon owner identity,
		// matching the real daemon client's 15-second timeout and same-key retry.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/daemon/program-runs/claim" && r.Method == http.MethodPost {
				env.h.ClaimProgramRun(w, withDaemonUser(r, ownerID))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := daemon.NewClient(srv.URL)
		claimReqID := "claim-f04-16k-samekey-" + uuid.NewString()

		var grant *daemon.ClaimedProgramRun
		var lastErr error
		for attempt := 1; attempt <= 2; attempt++ {
			claimCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			g, err := client.ClaimProgramRun(claimCtx, daemon.ClaimProgramRunPayload{
				DaemonID:       daemonID,
				WorkspaceIDs:   []string{env.wsID},
				BashSupported:  true,
				ClaimRequestID: claimReqID,
			})
			cancel()
			if err == nil && g != nil {
				grant = g
				lastErr = nil
				break
			}
			lastErr = err
		}
		if lastErr != nil || grant == nil {
			t.Fatalf("real daemon client behind %d revoked runs failed within 15s deadline: grant=%v err=%v",
				revokedTotal, grant, lastErr)
		}
		if grant.RunID != ownerRun.ID {
			t.Fatalf("expected owner run %s, got %s", ownerRun.ID, grant.RunID)
		}

		// Same-key idempotent replay must still return the exact same grant.
		replayCtx, cancelReplay := context.WithTimeout(ctx, 15*time.Second)
		replayed, replayErr := client.ClaimProgramRun(replayCtx, daemon.ClaimProgramRunPayload{
			DaemonID:       daemonID,
			WorkspaceIDs:   []string{env.wsID},
			BashSupported:  true,
			ClaimRequestID: claimReqID,
		})
		cancelReplay()
		if replayErr != nil || replayed == nil || replayed.RunID != ownerRun.ID || replayed.ClaimID != grant.ClaimID {
			t.Fatalf("same-key replay mismatch: replayed=%+v err=%v want run=%s claim=%s",
				replayed, replayErr, ownerRun.ID, grant.ClaimID)
		}

		var stillQueued int
		if err := testPool.QueryRow(ctx,
			`SELECT count(*) FROM program_run WHERE workspace_id = $1 AND state = 'queued'`,
			env.wsID,
		).Scan(&stillQueued); err != nil {
			t.Fatalf("count queued runs: %v", err)
		}
		if stillQueued != revokedTotal {
			t.Fatalf("expected all %d revoked runs to remain queued, got %d", revokedTotal, stillQueued)
		}
	})
}

// F04 (AC04/08/11): even when temporary denials are NOT daemon-sharing revocations
// (e.g. private project membership removal), bounded per-poll scanning with a
// persistent cursor must advance across polls without re-scanning the same
// prefix, claim later valid Runs, and still recover earlier Runs once access returns.
func TestProgramClaimPersistentCursorAdvancesAcrossNonSharingTemporaryDenials(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := t.Context()

	ownerID, memberID := newProgramFixUsers(t)
	daemonID := "daemon-f04-cursor-" + uuid.NewString()[:8]
	env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(newTestProgramCodec(t)), ownerID, memberID, daemonID)

	fx := testutil.New(testPool, env.wsID, ownerID)
	privProjID := fx.Project(t, "F04 Private Cursor Project", testutil.Cols{"visibility": "private"})
	fx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": env.wsID, "project_id": privProjID, "user_id": ownerID}, "project_id = $1 AND user_id = $2", privProjID, ownerID)
	fx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": env.wsID, "project_id": privProjID, "user_id": memberID}, "project_id = $1 AND user_id = $2", privProjID, memberID)
	privResID := fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    privProjID,
		"workspace_id":  env.wsID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(`'{"daemon_id":"` + daemonID + `","local_path":"` + env.path + `","execution_mode":"in_place"}'::jsonb`),
	})

	// Keep daemon sharing ENABLED so memberID passes daemon-principal filtering,
	// forcing the per-poll bounded scan + persistent cursor path to handle it.
	env.registerDaemon(t, "private", []string{memberID}, []string{env.path})

	const blockedCount = 1100 // > 2x the per-call bounded scan budget (16 pages * 32 = 512)
	seed := env.admitRunForTarget(t, memberID, privProjID, privResID, "f04-cursor-seed-"+uuid.NewString())
	seedBulkQueuedProgramRuns(t, ctx, seed.ID, blockedCount-1)

	// Revoke memberID's private project membership (temporary/recoverable).
	if _, err := testPool.Exec(ctx, `DELETE FROM project_member WHERE project_id = $1 AND user_id = $2`, privProjID, memberID); err != nil {
		t.Fatalf("remove member from private project: %v", err)
	}

	// Enqueue one authorized owner Run at the tail.
	ownerRun := env.admitRunForTarget(t, ownerID, privProjID, privResID, "f04-cursor-owner-"+uuid.NewString())

	// Normal polling across bounded calls must advance the persistent cursor and
	// claim ownerRun without manual cancellation or restoring project access.
	var claimed bool
	var grant ClaimProgramRunResponse
	for poll := 1; poll <= 10; poll++ {
		rec, g := env.claim(t, []string{env.wsID}, "claim-f04-cursor-"+uuid.NewString())
		if rec.Code == http.StatusOK {
			claimed = true
			grant = g
			break
		}
		if rec.Code != http.StatusNoContent {
			t.Fatalf("poll %d unexpected status %d: %s", poll, rec.Code, rec.Body.String())
		}
	}
	if !claimed || grant.RunID != ownerRun.ID {
		t.Fatalf("persistent cursor polling failed to claim owner run %s behind %d project-revoked runs (claimed=%v got=%s)",
			ownerRun.ID, blockedCount, claimed, grant.RunID)
	}

	var stillQueued int
	if err := testPool.QueryRow(ctx,
		`SELECT count(*) FROM program_run WHERE workspace_id = $1 AND state = 'queued' AND result_reason = ''`,
		env.wsID,
	).Scan(&stillQueued); err != nil {
		t.Fatalf("count queued runs: %v", err)
	}
	if stillQueued != blockedCount {
		t.Fatalf("expected all %d project-revoked runs to remain queued, got %d", blockedCount, stillQueued)
	}

	// Restoring private project membership allows wrap-around polling to recover
	// and claim one of memberID's previously skipped Runs.
	fx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": env.wsID, "project_id": privProjID, "user_id": memberID}, "project_id = $1 AND user_id = $2", privProjID, memberID)
	var recovered bool
	for poll := 1; poll <= 5; poll++ {
		rec, g := env.claim(t, []string{env.wsID}, "claim-f04-cursor-recover-"+uuid.NewString())
		if rec.Code == http.StatusOK && g.RunID != ownerRun.ID {
			recovered = true
			break
		}
		if rec.Code != http.StatusNoContent {
			t.Fatalf("recovery poll %d unexpected status %d: %s", poll, rec.Code, rec.Body.String())
		}
	}
	if !recovered {
		t.Fatalf("expected wrap-around polling to claim a member run after restoring private project access")
	}
}

// The last page of a poll can be empty (480), short (500, 511), or full
// (512). A fresh handler must still reach the restored head in every case.
func TestProgramClaimRestoredProjectAtScanBoundary(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	for _, tail := range []int{479, 480, 500, 511, 512} {
		t.Run(strconv.Itoa(tail), func(t *testing.T) {
			ctx := t.Context()
			owner, member := newProgramFixUsers(t)
			codec := newTestProgramCodec(t)
			env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(codec), owner, member, uuid.NewString())
			env.registerDaemon(t, "private", []string{member}, []string{env.path})
			fx := testutil.New(testPool, env.wsID, owner)
			addMember := func(project, user string) {
				t.Helper()
				fx.InsertNoID(t, "project_member", testutil.Cols{
					"workspace_id": env.wsID, "project_id": project, "user_id": user,
				}, "project_id = $1 AND user_id = $2", project, user)
			}
			seed := func(name string, count int) string {
				t.Helper()
				project := fx.Project(t, name, testutil.Cols{"visibility": "private"})
				addMember(project, owner)
				addMember(project, member)
				resource := fx.Insert(t, "project_resource", testutil.Cols{
					"project_id": project, "workspace_id": env.wsID, "resource_type": "local_directory",
					"resource_ref": testutil.Raw(`'{"daemon_id":"` + env.daemonID + `","local_path":"` + env.path + `","execution_mode":"in_place"}'::jsonb`),
				})
				first := env.admitRunForTarget(t, member, project, resource, uuid.NewString())
				seedBulkQueuedProgramRuns(t, ctx, first.ID, count-1)
				if _, err := testPool.Exec(ctx, `DELETE FROM project_member WHERE project_id=$1 AND user_id=$2`, project, member); err != nil {
					t.Fatal(err)
				}
				return project
			}
			a, b := seed("A", 512), seed("B", tail)
			if _, err := testPool.Exec(ctx, `UPDATE program_run SET created_at=created_at - interval '1 hour'
				WHERE project_id=$1 AND workspace_id=$2`, a, env.wsID); err != nil {
				t.Fatal(err)
			}
			if rec, _ := env.claim(t, []string{env.wsID}, uuid.NewString()); rec.Code != http.StatusNoContent {
				t.Fatalf("claim with both projects revoked returned %d", rec.Code)
			}
			addMember(a, member)
			for poll := 1; poll <= 5; poll++ {
				env.h = cloneHandlerWithProgramCodec(codec)
				rec, grant := env.claim(t, []string{env.wsID}, uuid.NewString())
				if rec.Code == http.StatusNoContent {
					continue
				}
				if rec.Code != http.StatusOK || grant.ProjectID != a {
					t.Fatalf("poll %d returned %d for project %s, want restored A", poll, rec.Code, grant.ProjectID)
				}
				var granted, waiting int
				if err := testPool.QueryRow(ctx, `SELECT
					count(*) FILTER (WHERE id=$2 AND project_id=$3 AND state='claimed'),
					count(*) FILTER (WHERE project_id=$4 AND state='queued' AND result_reason='' AND claim_id IS NULL)
					FROM program_run WHERE workspace_id=$1`, env.wsID, grant.RunID, a, b).Scan(&granted, &waiting); err != nil {
					t.Fatal(err)
				}
				if granted != 1 || waiting != tail {
					t.Fatalf("claimed A=%d, queued B=%d, want 1 and %d", granted, waiting, tail)
				}
				return
			}
			t.Fatal("five polls missed restored project A")
		})
	}
}

func TestProgramClaimChangedResourceDuringShareRevocation(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	for _, prefix := range []int{0, 70} {
		t.Run(strconv.Itoa(prefix), func(t *testing.T) {
			ctx := t.Context()
			owner, member := newProgramFixUsers(t)
			codec := newTestProgramCodec(t)
			env := setupProgramFixWorkspace(t, cloneHandlerWithProgramCodec(codec), owner, member, uuid.NewString())
			env.registerDaemon(t, "private", []string{member}, []string{env.path})
			// A separate, unchanged binding must remain recoverable across pages.
			var firstID string
			if prefix > 0 {
				fx := testutil.New(testPool, env.wsID, owner)
				project := fx.Project(t, "Unchanged binding")
				resource := fx.Insert(t, "project_resource", testutil.Cols{
					"workspace_id": env.wsID, "project_id": project, "resource_type": "local_directory",
					"resource_ref": testutil.Raw(`'{"daemon_id":"` + env.daemonID + `","local_path":"` + env.path + `","execution_mode":"in_place"}'::jsonb`),
				})
				firstID = env.admitRunForTarget(t, member, project, resource, uuid.NewString()).ID
				seedBulkQueuedProgramRuns(t, ctx, firstID, prefix-1)
			}
			stale := env.admitRun(t, member, uuid.NewString())
			env.setLocalPath(t, env.resID, env.path+"-changed")
			env.registerDaemon(t, "private", nil, []string{env.path})
			for range 3 {
				env.h = cloneHandlerWithProgramCodec(codec)
				if rec, _ := env.claim(t, []string{env.wsID}, uuid.NewString()); rec.Code != http.StatusNoContent {
					t.Fatalf("claim during revocation returned %d", rec.Code)
				}
			}
			checkFailed := func() {
				t.Helper()
				var state, reason string
				var neverStarted bool
				if err := testPool.QueryRow(ctx, `SELECT state, result_reason,
					result_exitcode IS NULL AND claim_id IS NULL AND start_consumed_at IS NULL AND started_at IS NULL
					FROM program_run WHERE workspace_id=$1 AND id=$2`, env.wsID, stale.ID).Scan(&state, &reason, &neverStarted); err != nil {
					t.Fatal(err)
				}
				if state != "failed" || reason != "resource_changed" || !neverStarted {
					t.Errorf("changed resource: state=%q reason=%q unclaimed with null exitcode=%t", state, reason, neverStarted)
				}
			}
			checkFailed()
			var queued int
			if err := testPool.QueryRow(ctx, `SELECT count(*) FROM program_run WHERE workspace_id=$1 AND id<>$2
				AND state='queued' AND result_reason='' AND claim_id IS NULL`, env.wsID, stale.ID).Scan(&queued); err != nil || queued != prefix {
				t.Fatalf("unchanged queued runs=%d, want %d: %v", queued, prefix, err)
			}
			env.registerDaemon(t, "private", []string{member}, []string{env.path})
			rec, grant := env.claim(t, []string{env.wsID}, uuid.NewString())
			if prefix == 0 && rec.Code != http.StatusNoContent || prefix > 0 && (rec.Code != http.StatusOK || grant.RunID != firstID) {
				t.Fatalf("unexpected claim after restoring sharing: code=%d run=%s", rec.Code, grant.RunID)
			}
			checkFailed()
		})
	}
}
