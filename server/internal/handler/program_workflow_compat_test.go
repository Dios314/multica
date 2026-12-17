package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// Task 4.1: a workflow that mixes Program steps with the other handlers keeps
// their resolution, permissions, brief, routing and deduplication, and a
// Program step never becomes Agent work.
func TestProgramWorkflowMixedHandlersStayUnchanged(t *testing.T) {
	f := newProgramWorkflowFixture(t)
	runtimeID := f.fx.Runtime(t, "Mixed runtime")
	agentID := f.fx.Agent(t, "Mixed agent", runtimeID)

	// todo hands off to an agent; in_review is the Program step.
	wf := f.createWorkflow(t, "Mixed "+uuid.NewString()[:8], []map[string]any{
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": agentID}, "instructions": "Implement it.", "next_status_key": "in_progress"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "none"}},
		{
			"status_key":      "in_review",
			"handler":         map[string]any{"type": "program", "id": f.progA.ID},
			"next_status_key": "done",
			"back_status_key": "in_progress",
		},
		{"status_key": "blocked"},
	})
	f.setProjectWorkflow(t, f.projectID, wf.ID)

	issueID := f.fx.Issue(t, "mixed workflow issue", testutil.Cols{"project_id": f.projectID, "status": "backlog"})

	// The agent step resolves, assigns and starts its run exactly as before.
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "todo"}); rec.Code != http.StatusOK {
		t.Fatalf("enter agent step: %d %s", rec.Code, rec.Body.String())
	}
	assigneeType, assigneeID := f.issueAssignee(t, issueID)
	if assigneeType != "agent" || assigneeID != agentID {
		t.Fatalf("agent step assignee = %s/%s, want the agent", assigneeType, assigneeID)
	}
	tasks, err := f.h.Queries.ListTasksByIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil || len(tasks) != 1 {
		t.Fatalf("agent tasks = %d (%v), want one handoff run", len(tasks), err)
	}
	brief := claimBriefForTest(t, issueID, tasks[0])
	for _, want := range []string{"Implement it.", "\nStatus map for "} {
		if !strings.Contains(brief, want) {
			t.Fatalf("agent brief lost %q:\n%s", want, brief)
		}
	}

	// The Program step dispatches a Program Run and creates no Agent work.
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_review"}); rec.Code != http.StatusOK {
		t.Fatalf("enter program step: %d %s", rec.Code, rec.Body.String())
	}
	assigneeType, assigneeID = f.issueAssignee(t, issueID)
	if assigneeType != "program" || assigneeID != f.progA.ID {
		t.Fatalf("program step assignee = %s/%s, want the program", assigneeType, assigneeID)
	}
	runs := f.workflowRuns(t, issueID)
	if len(runs) != 1 || runs[0].SourceKind != "workflow" {
		t.Fatalf("program runs = %+v, want one workflow run", runs)
	}
	tasksAfter, err := f.h.Queries.ListTasksByIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	if len(tasksAfter) != len(tasks) {
		t.Fatalf("the program step created %d agent tasks, want none", len(tasksAfter)-len(tasks))
	}
	var syntheticAgents int
	if err := testPool.QueryRow(t.Context(), `
		SELECT count(*) FROM agent WHERE workspace_id = $1 AND (name = $2 OR runtime_id IS NULL AND owner_id = $3)
	`, f.wsID, f.progA.Name, f.ownerID).Scan(&syntheticAgents); err != nil {
		t.Fatalf("count synthetic agents: %v", err)
	}
	if syntheticAgents != 0 {
		t.Fatalf("a program step created %d synthetic agents, want 0", syntheticAgents)
	}
	var providerSessions int
	if err := testPool.QueryRow(t.Context(), `
		SELECT count(*) FROM agent_runtime WHERE workspace_id = $1 AND id <> $2
	`, f.wsID, runtimeID).Scan(&providerSessions); err != nil {
		t.Fatalf("count provider sessions: %v", err)
	}
	if providerSessions != 0 {
		t.Fatalf("a program step created %d provider sessions, want 0", providerSessions)
	}

	// An older daemon asking for its ordinary tasks still gets only those.
	if rec := f.updateIssue(t, issueID, f.ownerID, map[string]any{"status": "in_progress"}); rec.Code != http.StatusOK {
		t.Fatalf("leave program step: %d %s", rec.Code, rec.Body.String())
	}
	entries := f.entriesFor(t, issueID)
	if len(entries) != 1 || entries[0].State != "stale" {
		t.Fatalf("program entry after leaving = %+v, want fenced", entries)
	}
	if runs := f.workflowRuns(t, issueID); len(runs) != 1 || runs[0].State != "cancelled" {
		t.Fatalf("program run after leaving = %+v, want cancelled", runs)
	}
	tasksEnd, err := f.h.Queries.ListTasksByIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil || len(tasksEnd) != len(tasks) {
		t.Fatalf("ordinary tasks changed: %d (%v), want %d", len(tasksEnd), err, len(tasks))
	}
}
