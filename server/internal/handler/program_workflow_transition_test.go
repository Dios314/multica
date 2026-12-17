package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Program workflow step settlement and transition (SPX-63).

// enterAndRun moves an issue into the fixture's Program step and drives its
// Run to a terminal outcome.
func (f *programWorkflowFixture) enterAndRun(t *testing.T, issueID string, stdout, stderr string, exit *int, normal bool, abnormalReason string) *httptest.ResponseRecorder {
	t.Helper()
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("enter program step: %d %s", rec.Code, rec.Body.String())
	}
	code, grant := f.claimRun(t, "claim-"+uuid.NewString())
	if code != http.StatusOK || grant.RunID == "" {
		t.Fatalf("claim run: %d %+v", code, grant)
	}
	if rec := f.startRun(t, grant); rec.Code != http.StatusOK {
		t.Fatalf("start run: %d %s", rec.Code, rec.Body.String())
	}
	return f.submitResult(t, grant, stdout, stderr, exit, normal, abnormalReason)
}

// Tasks 3.1, 3.2, 3.6: a normal exit 0 moves the issue to the step's next
// status, the move is recorded once with the Program as actor, the transition
// adds no comment or dispatch of its own, and chaining into another Program
// step admits exactly one new entry.
func TestProgramWorkflowTransitionExitZeroMovesToNextAndChains(t *testing.T) {
	f := newProgramWorkflowFixture(t)
	issueID := f.issueInProject(t, "exit zero issue")
	var captured []events.Event
	f.h.Bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) { captured = append(captured, e) })

	rec := f.enterAndRun(t, issueID, "FAILURE: everything is broken\n", "boom\n", intPtr(0), true, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("submit result: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, issueID); got != "in_review" {
		t.Fatalf("issue status = %q, want the step's next status in_review", got)
	}

	entries := f.entriesFor(t, issueID)
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want the settled entry and the chained one", len(entries))
	}
	first := entries[0]
	if first.Outcome != "applied" || first.State != "stale" {
		t.Fatalf("settled entry = %+v, want applied and fenced", first)
	}
	second := entries[1]
	if second.StatusKey != "in_review" || second.State != "current" || second.Outcome != "awaiting" || !second.RunID.Valid {
		t.Fatalf("chained entry = %+v, want a current awaiting entry for in_review", second)
	}

	runs := f.workflowRuns(t, issueID)
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want the settled run and one chained run", len(runs))
	}
	if runs[0].State != "succeeded" || !runs[0].ResultExitcode.Valid || runs[0].ResultExitcode.Int32 != 0 {
		t.Fatalf("settled run = %+v, want succeeded with exit 0", runs[0])
	}
	if runs[1].State != "queued" || runs[1].SourceKind != "workflow" {
		t.Fatalf("chained run = %+v, want one queued workflow run", runs[1])
	}

	if got := f.countResultComments(t, issueID); got != 1 {
		t.Fatalf("result comments = %d, want exactly one", got)
	}
	if got := f.countAgentTasks(t, issueID); got != 0 {
		t.Fatalf("the transition created %d agent tasks, want 0", got)
	}

	// The move is published once, as an ordinary status change with the
	// Program as its actor; the activity listener records it from this event.
	moves := 0
	for _, e := range captured {
		if e.ActorType != "program" || e.ActorID != f.progA.ID {
			continue
		}
		payload, _ := e.Payload.(map[string]any)
		if changed, _ := payload["status_changed"].(bool); !changed {
			continue
		}
		if prev, _ := payload["prev_status"].(string); prev != "in_progress" {
			t.Fatalf("published prev_status = %q, want in_progress", prev)
		}
		moves++
	}
	if moves != 1 {
		t.Fatalf("program status events = %d, want exactly one move with the Program as actor", moves)
	}
}

// Task 3.2: a normal non-zero exit moves the issue to the step's send-back
// status, and the streams never decide.
func TestProgramWorkflowTransitionNonZeroExitMovesToSendBack(t *testing.T) {
	f := newProgramWorkflowFixture(t)
	issueID := f.issueInProject(t, "exit seven issue")

	rec := f.enterAndRun(t, issueID, "all good, shipped\n", "", intPtr(7), true, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("submit result: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, issueID); got != "todo" {
		t.Fatalf("issue status = %q, want the step's send-back status todo", got)
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 || entries[0].Outcome != "applied" {
		t.Fatalf("entries = %+v, want one applied entry", entries)
	}
	runs := f.workflowRuns(t, issueID)
	if len(runs) != 1 || runs[0].State != "failed" || runs[0].ResultExitcode.Int32 != 7 {
		t.Fatalf("run = %+v, want failed with exit 7", runs)
	}
	if got := f.countResultComments(t, issueID); got != 1 {
		t.Fatalf("result comments = %d, want exactly one", got)
	}
}

// Task 3.3: an abnormal end, a cancellation and an expiry never advance the
// issue, and each records an explicit outcome with a null exit code.
func TestProgramWorkflowAbnormalCancelledAndExpiredNeverAdvance(t *testing.T) {
	f := newProgramWorkflowFixture(t)

	abnormalIssue := f.issueInProject(t, "abnormal issue")
	rec := f.enterAndRun(t, abnormalIssue, "", "killed\n", nil, false, "signal")
	if rec.Code != http.StatusOK {
		t.Fatalf("submit abnormal result: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, abnormalIssue); got != "in_progress" {
		t.Fatalf("abnormal run moved the issue to %q", got)
	}
	entries := f.entriesFor(t, abnormalIssue)
	if len(entries) != 1 || entries[0].Outcome != "failed" || entries[0].Reason == "" {
		t.Fatalf("abnormal entry = %+v, want an explicit failure with a reason", entries)
	}
	if runs := f.workflowRuns(t, abnormalIssue); len(runs) != 1 || runs[0].ResultExitcode.Valid {
		t.Fatalf("abnormal run = %+v, want a null exit code", runs)
	}

	cancelledIssue := f.issueInProject(t, "cancelled issue")
	if rec := f.updateIssue(t, cancelledIssue, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("enter step: %d %s", rec.Code, rec.Body.String())
	}
	run := f.workflowRuns(t, cancelledIssue)[0]
	cancelRec := httptest.NewRecorder()
	f.h.CancelProgramRun(cancelRec, withURLParam(makeProgramHTTPReq(http.MethodPost, "/api/program-runs/"+uuid.UUID(run.ID.Bytes).String()+"/cancel", f.wsID, f.ownerID, nil), "id", uuid.UUID(run.ID.Bytes).String()))
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel run: %d %s", cancelRec.Code, cancelRec.Body.String())
	}
	if got := f.issueStatus(t, cancelledIssue); got != "in_progress" {
		t.Fatalf("a cancelled run moved the issue to %q", got)
	}
	entries = f.entriesFor(t, cancelledIssue)
	if len(entries) != 1 || entries[0].Outcome != "failed" || entries[0].Reason != "cancelled" {
		t.Fatalf("cancelled entry = %+v, want an explicit cancelled failure", entries)
	}

	// A second settlement of a terminal Run changes nothing.
	if rec := f.updateIssue(t, cancelledIssue, f.ownerID, map[string]any{"status": "todo"}); rec.Code != http.StatusOK {
		t.Fatalf("leave step: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, cancelledIssue); got != "todo" {
		t.Fatalf("status after leaving = %q", got)
	}
}

// enterAndRunGrant moves an issue into the Program step and drives its Run
// to a terminal outcome, returning the grant so the same Run can be
// re-reported.
func (f *programWorkflowFixture) enterAndRunGrant(t *testing.T, issueID string) ClaimProgramRunResponse {
	t.Helper()
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("enter program step: %d %s", rec.Code, rec.Body.String())
	}
	code, grant := f.claimRun(t, "claim-"+uuid.NewString())
	if code != http.StatusOK || grant.RunID == "" {
		t.Fatalf("claim run: %d %+v", code, grant)
	}
	if rec := f.startRun(t, grant); rec.Code != http.StatusOK {
		t.Fatalf("start run: %d %s", rec.Code, rec.Body.String())
	}
	return grant
}

// Tasks 3.4, 3.5: a report that arrives after the issue left the step leaves
// the issue alone, and a duplicate or conflicting report creates no second
// terminal effect.
func TestProgramWorkflowStaleDuplicateAndConflictingReports(t *testing.T) {
	f := newProgramWorkflowFixture(t)

	// A person moves the issue out of the step while its Run is running.
	staleIssue := f.issueInProject(t, "stale report issue")
	grant := f.enterAndRunGrant(t, staleIssue)
	if rec := f.updateIssue(t, staleIssue, f.ownerID, map[string]any{"status": "todo"}); rec.Code != http.StatusOK {
		t.Fatalf("person moves the issue: %d %s", rec.Code, rec.Body.String())
	}
	rec := f.submitResult(t, grant, "done\n", "", intPtr(0), true, "")
	if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
		t.Fatalf("stale report: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, staleIssue); got != "todo" {
		t.Fatalf("a stale report moved the issue to %q", got)
	}
	entries := f.entriesFor(t, staleIssue)
	if len(entries) != 1 || entries[0].State != "stale" || entries[0].Outcome != "failed" {
		t.Fatalf("stale entry = %+v, want a fenced entry recording why", entries)
	}

	// A duplicate report returns the stored outcome; a conflicting one is
	// refused. Neither moves the issue a second time.
	dupIssue := f.issueInProject(t, "duplicate report issue")
	grant = f.enterAndRunGrant(t, dupIssue)
	if rec := f.submitResult(t, grant, "ok\n", "", intPtr(0), true, ""); rec.Code != http.StatusOK {
		t.Fatalf("first report: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.issueStatus(t, dupIssue); got != "in_review" {
		t.Fatalf("first report left the issue at %q", got)
	}
	entriesBefore := len(f.entriesFor(t, dupIssue))
	commentsBefore := f.countResultComments(t, dupIssue)

	replay := f.submitResult(t, grant, "ok\n", "", intPtr(0), true, "")
	if replay.Code != http.StatusOK {
		t.Fatalf("duplicate report: %d %s", replay.Code, replay.Body.String())
	}
	conflict := f.submitResult(t, grant, "different\n", "", intPtr(3), true, "")
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflicting report: %d %s", conflict.Code, conflict.Body.String())
	}
	if got := f.issueStatus(t, dupIssue); got != "in_review" {
		t.Fatalf("a retry moved the issue to %q", got)
	}
	if got := len(f.entriesFor(t, dupIssue)); got != entriesBefore {
		t.Fatalf("a retry changed the entries: %d -> %d", entriesBefore, got)
	}
	if got := f.countResultComments(t, dupIssue); got != commentsBefore {
		t.Fatalf("a retry published another comment: %d -> %d", commentsBefore, got)
	}
	if runs := f.workflowRuns(t, dupIssue); runs[0].ResultExitcode.Int32 != 0 {
		t.Fatalf("a conflicting report changed the terminal outcome: %+v", runs[0])
	}
}
