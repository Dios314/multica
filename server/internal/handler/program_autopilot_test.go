package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Program Autopilot occurrence evidence (SPX-64).

type programAutopilotFixture struct {
	*programIssueFixture
	autopilotID string
}

func newProgramAutopilotFixture(t *testing.T, mode string) *programAutopilotFixture {
	t.Helper()
	f := newProgramIssueFixture(t)
	h := f.h

	// Program and Agent share one daemon, so the machine behind this fixture's
	// directory is available only while it reports an online runtime (AC13).
	if _, err := testPool.Exec(t.Context(), `
		INSERT INTO agent_runtime (workspace_id, daemon_id, name, runtime_mode, provider,
		                           status, device_info, metadata, last_seen_at, visibility, owner_id)
		VALUES ($1, $2, 'fixture-runtime', 'local', 'handler_test_runtime', 'online', '',
		        '{}'::jsonb, now(), 'private', $3)
	`, f.wsID, f.daemonID, f.ownerID); err != nil {
		t.Fatalf("insert fixture runtime: %v", err)
	}

	// The fixture clones the shared handler; point the service's Program
	// dispatcher at the clone so it uses the fixture's Program codec.
	prev := h.AutopilotService.ProgramDispatcher
	h.AutopilotService.ProgramDispatcher = h
	t.Cleanup(func() { h.AutopilotService.ProgramDispatcher = prev })

	var autopilotID string
	if err := testPool.QueryRow(t.Context(), `
		INSERT INTO autopilot (workspace_id, title, description, assignee_type, assignee_id,
		                       status, execution_mode, created_by_type, created_by_id, project_id)
		VALUES ($1, 'Program Autopilot', 'optional note', 'program', $2, 'active', $3, 'member', $4, $5)
		RETURNING id::text
	`, f.wsID, f.progA.ID, mode, f.ownerID, f.projectID).Scan(&autopilotID); err != nil {
		t.Fatalf("insert program autopilot: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM autopilot_run WHERE autopilot_id = $1`, autopilotID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, autopilotID)
	})

	return &programAutopilotFixture{programIssueFixture: f, autopilotID: autopilotID}
}

func (f *programAutopilotFixture) autopilot(t *testing.T) db.Autopilot {
	t.Helper()
	ap, err := f.h.Queries.GetAutopilot(t.Context(), programAutopilotUUID(t, f.autopilotID))
	if err != nil {
		t.Fatalf("load autopilot: %v", err)
	}
	return ap
}

func programAutopilotUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	u, err := util.ParseUUID(s)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", s, err)
	}
	return u
}

// settleRun drives the daemon claim → start → result cycle for the workspace's
// only queued Program Run and returns its terminal row.
func (f *programAutopilotFixture) settleRun(t *testing.T, stdout, stderr string, exitCode *int, normal bool, abnormalReason string) db.ProgramRun {
	t.Helper()
	code, grant := f.claimRun(t, "claim-"+uuid.NewString()[:8])
	if code != http.StatusOK || grant.RunID == "" {
		t.Fatalf("claim: %d %+v", code, grant)
	}
	if rec := f.startRun(t, grant); rec.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.submitResult(t, grant, stdout, stderr, exitCode, normal, abnormalReason); rec.Code != http.StatusOK {
		t.Fatalf("submit result: %d %s", rec.Code, rec.Body.String())
	}
	run, err := f.h.Queries.GetProgramRunInWorkspace(t.Context(), db.GetProgramRunInWorkspaceParams{
		WorkspaceID: programAutopilotUUID(t, f.wsID),
		ID:          programAutopilotUUID(t, grant.RunID),
	})
	if err != nil {
		t.Fatalf("reload program run: %v", err)
	}
	return run
}

func (f *programAutopilotFixture) countProgramRuns(t *testing.T) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(),
		`SELECT count(*) FROM program_run WHERE workspace_id = $1 AND source_kind = 'autopilot'`,
		f.wsID,
	).Scan(&n); err != nil {
		t.Fatalf("count autopilot program runs: %v", err)
	}
	return n
}

func (f *programAutopilotFixture) countAgentTasksForAutopilot(t *testing.T) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(),
		`SELECT count(*) FROM agent_task_queue t
		 JOIN autopilot_run r ON r.id = t.autopilot_run_id
		 WHERE r.autopilot_id = $1`,
		f.autopilotID,
	).Scan(&n); err != nil {
		t.Fatalf("count agent tasks: %v", err)
	}
	return n
}

func (f *programAutopilotFixture) issueStatus(t *testing.T, issueID string) string {
	t.Helper()
	var status string
	if err := testPool.QueryRow(t.Context(), `SELECT status FROM issue WHERE id = $1`, issueID).Scan(&status); err != nil {
		t.Fatalf("load issue status: %v", err)
	}
	return status
}

func (f *programAutopilotFixture) countResultComments(t *testing.T, issueID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(),
		`SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'program'`,
		issueID,
	).Scan(&n); err != nil {
		t.Fatalf("count result comments: %v", err)
	}
	return n
}

// AC04/AC05/AC20: one Program Run per occurrence, no Agent task, and a repeated
// dispatch of the same occurrence resolves to the original Run while a distinct
// occurrence gets its own.
func TestProgramAutopilotOneRunPerOccurrenceAndNoAgentTask(t *testing.T) {
	f := newProgramAutopilotFixture(t, "run_only")
	ap := f.autopilot(t)

	run, _, err := f.h.AutopilotService.DispatchAutopilotManual(t.Context(), ap, pgtype.UUID{}, []byte(`{"event":"x"}`), programAutopilotUUID(t, f.ownerID))
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !run.ProgramRunID.Valid {
		t.Fatalf("occurrence did not link a program run: %+v", run)
	}
	if got := f.countProgramRuns(t); got != 1 {
		t.Fatalf("expected exactly one program run, got %d", got)
	}
	if got := f.countAgentTasksForAutopilot(t); got != 0 {
		t.Fatalf("program occurrence must enqueue no agent task, got %d", got)
	}
	if run.IssueID.Valid {
		t.Fatalf("run_only must create no issue")
	}

	// Re-admitting the SAME occurrence resolves to the original Run.
	tx, err := testPool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback(t.Context())
	replayedRun, replayed, err := f.h.AdmitProgramAutopilotRun(t.Context(), f.h.Queries.WithTx(tx), service.ProgramAutopilotAdmission{
		WorkspaceID:    programAutopilotUUID(t, f.wsID),
		ProgramID:      programAutopilotUUID(t, f.progA.ID),
		ProjectID:      programAutopilotUUID(t, f.projectID),
		AutopilotRunID: run.ID,
		UserID:         programAutopilotUUID(t, f.ownerID),
	})
	if err != nil {
		t.Fatalf("re-admit same occurrence: %v", err)
	}
	if !replayed {
		t.Fatalf("a repeated dispatch of the same occurrence must replay")
	}
	if util.UUIDToString(replayedRun.ID) != util.UUIDToString(run.ProgramRunID) {
		t.Fatalf("replay resolved to a different run")
	}

	// A genuinely new occurrence gets its own Run.
	second, _, err := f.h.AutopilotService.DispatchAutopilotManual(t.Context(), ap, pgtype.UUID{}, nil, programAutopilotUUID(t, f.ownerID))
	if err != nil {
		t.Fatalf("second dispatch: %v", err)
	}
	if !second.ProgramRunID.Valid || second.ProgramRunID == run.ProgramRunID {
		t.Fatalf("a distinct occurrence must admit its own run")
	}
	if got := f.countProgramRuns(t); got != 2 {
		t.Fatalf("expected two program runs after two occurrences, got %d", got)
	}
}

// AC07/AC08/AC15: create_issue mode creates one issue, admits one Run, and
// settles the issue from the Run's own exit code with one result comment.
func TestProgramAutopilotCreateIssueSettlesFromExitCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exit     *int
		stdout   string
		stderr   string
		wantStat string
	}{
		{name: "exit zero with failure text", exit: programAutopilotIntPtr(0), stdout: "everything is broken", stderr: "fatal", wantStat: "done"},
		{name: "exit seven with success text", exit: programAutopilotIntPtr(7), stdout: "all good", stderr: "", wantStat: "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramAutopilotFixture(t, "create_issue")
			ap := f.autopilot(t)

			run, _, err := f.h.AutopilotService.DispatchAutopilotManual(t.Context(), ap, pgtype.UUID{}, nil, programAutopilotUUID(t, f.ownerID))
			if err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if !run.IssueID.Valid {
				t.Fatalf("create_issue must create an issue")
			}
			issueID := util.UUIDToString(run.IssueID)
			if got := f.countProgramRuns(t); got != 1 {
				t.Fatalf("expected one program run, got %d", got)
			}
			if got := f.countAgentTasksForAutopilot(t); got != 0 {
				t.Fatalf("program occurrence must enqueue no agent task, got %d", got)
			}
			if got := f.issueStatus(t, issueID); got != "todo" {
				t.Fatalf("issue must start on todo, got %q", got)
			}

			f.settleRun(t, tc.stdout, tc.stderr, tc.exit, true, "")

			if _, err := f.h.DrainProgramAutopilotSettlements(t.Context()); err != nil {
				t.Fatalf("drain settlements: %v", err)
			}
			if got := f.issueStatus(t, issueID); got != tc.wantStat {
				t.Fatalf("expected issue status %q, got %q", tc.wantStat, got)
			}
			if got := f.countResultComments(t, issueID); got != 1 {
				t.Fatalf("expected exactly one result comment, got %d", got)
			}
			// A second drain must not move the issue or settle again.
			if _, err := f.h.DrainProgramAutopilotSettlements(t.Context()); err != nil {
				t.Fatalf("second drain: %v", err)
			}
			if got := f.issueStatus(t, issueID); got != tc.wantStat {
				t.Fatalf("second drain moved the issue to %q", got)
			}
			if got := f.countResultComments(t, issueID); got != 1 {
				t.Fatalf("second drain added a comment: %d", got)
			}
		})
	}
}

// AC10: a Run that ends without a normal exit never advances the issue.
func TestProgramAutopilotAbnormalRunDoesNotAdvance(t *testing.T) {
	f := newProgramAutopilotFixture(t, "create_issue")
	ap := f.autopilot(t)

	run, _, err := f.h.AutopilotService.DispatchAutopilotManual(t.Context(), ap, pgtype.UUID{}, nil, programAutopilotUUID(t, f.ownerID))
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	issueID := util.UUIDToString(run.IssueID)

	f.settleRun(t, "", "", nil, false, "cancelled")
	if _, err := f.h.DrainProgramAutopilotSettlements(t.Context()); err != nil {
		t.Fatalf("drain settlements: %v", err)
	}
	if got := f.issueStatus(t, issueID); got != "todo" {
		t.Fatalf("abnormal run must not move the issue, got %q", got)
	}
}

// AC11: run_only creates no issue and publishes no comment.
func TestProgramAutopilotRunOnlyCreatesNoIssueOrComment(t *testing.T) {
	f := newProgramAutopilotFixture(t, "run_only")
	ap := f.autopilot(t)

	run, _, err := f.h.AutopilotService.DispatchAutopilotManual(t.Context(), ap, pgtype.UUID{}, nil, programAutopilotUUID(t, f.ownerID))
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if run.IssueID.Valid {
		t.Fatalf("run_only must create no issue")
	}
	f.settleRun(t, "ok", "", programAutopilotIntPtr(0), true, "")
	if _, err := f.h.DrainProgramAutopilotSettlements(t.Context()); err != nil {
		t.Fatalf("drain settlements: %v", err)
	}
	var comments int
	if err := testPool.QueryRow(t.Context(),
		`SELECT count(*) FROM comment WHERE workspace_id = $1 AND author_type = 'program'`,
		f.wsID,
	).Scan(&comments); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	if comments != 0 {
		t.Fatalf("run_only must publish no comment, got %d", comments)
	}
}

// AC13: a Program Autopilot whose Program is disabled records a terminal
// occurrence, starts no process and enqueues no Agent task.
func TestProgramAutopilotFailsClosedWithoutAgentFallback(t *testing.T) {
	f := newProgramAutopilotFixture(t, "run_only")

	rec := httptest.NewRecorder()
	f.h.DisableProgram(rec, withChiParam(makeProgramHTTPReq(http.MethodPost, "/api/programs/"+f.progA.ID+"/disable", f.wsID, f.ownerID, map[string]any{
		"expected_revision": f.progA.Revision,
	}), "id", f.progA.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable program: %d %s", rec.Code, rec.Body.String())
	}

	ap := f.autopilot(t)
	run, _, err := f.h.AutopilotService.DispatchAutopilotManual(t.Context(), ap, pgtype.UUID{}, nil, programAutopilotUUID(t, f.ownerID))
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if run.Status != "failed" {
		t.Fatalf("expected a terminal failed occurrence, got %q", run.Status)
	}
	if got := f.countProgramRuns(t); got != 0 {
		t.Fatalf("a denied occurrence must admit nothing, got %d runs", got)
	}
	if got := f.countAgentTasksForAutopilot(t); got != 0 {
		t.Fatalf("a denied occurrence must enqueue no agent task, got %d", got)
	}
}

// AC01/AC02/AC03: the Program assignee pair round-trips, an unknown type is
// rejected, and a Program outside the workspace cannot be stored.
func TestProgramAutopilotAssigneeSaveValidation(t *testing.T) {
	f := newProgramIssueFixture(t)

	post := func(body map[string]any) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.h.CreateAutopilot(rec, makeProgramHTTPReq(http.MethodPost, "/api/autopilots", f.wsID, f.ownerID, body))
		return rec
	}

	ok := post(map[string]any{
		"title":          "Program Autopilot",
		"assignee_type":  "program",
		"assignee_id":    f.progA.ID,
		"execution_mode": "run_only",
		"project_id":     f.projectID,
	})
	if ok.Code != http.StatusCreated {
		t.Fatalf("create program autopilot: %d %s", ok.Code, ok.Body.String())
	}
	var created AutopilotResponse
	if err := json.Unmarshal(ok.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.AssigneeType != "program" || created.AssigneeID != f.progA.ID {
		t.Fatalf("stored pair not preserved: %+v", created)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, created.ID)
	})

	if rec := post(map[string]any{
		"title":          "Unknown",
		"assignee_type":  "robot",
		"assignee_id":    f.progA.ID,
		"execution_mode": "run_only",
		"project_id":     f.projectID,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown assignee type must be rejected, got %d", rec.Code)
	}

	// A Program from another workspace cannot be stored.
	foreignRec := httptest.NewRecorder()
	f.h.CreateProgram(foreignRec, makeProgramHTTPReq(http.MethodPost, "/api/programs", f.otherWsID, f.ownerID, map[string]any{
		"name": "Foreign", "kind": "bash", "script": "echo foreign\n",
	}))
	if foreignRec.Code != http.StatusCreated {
		t.Fatalf("create foreign program: %d %s", foreignRec.Code, foreignRec.Body.String())
	}
	var foreign ProgramDetailResponse
	if err := json.Unmarshal(foreignRec.Body.Bytes(), &foreign); err != nil {
		t.Fatalf("unmarshal foreign: %v", err)
	}
	if rec := post(map[string]any{
		"title":          "Foreign Program Autopilot",
		"assignee_type":  "program",
		"assignee_id":    foreign.ID,
		"execution_mode": "run_only",
		"project_id":     f.projectID,
	}); rec.Code == http.StatusCreated {
		t.Fatalf("a program outside the workspace must not be storable")
	}

	// No project means no unambiguous approved local directory: refuse.
	if rec := post(map[string]any{
		"title":          "No Project",
		"assignee_type":  "program",
		"assignee_id":    f.progA.ID,
		"execution_mode": "run_only",
	}); rec.Code == http.StatusCreated {
		t.Fatalf("a program autopilot without a project must be refused")
	}
}

func programAutopilotIntPtr(v int) *int { return &v }
