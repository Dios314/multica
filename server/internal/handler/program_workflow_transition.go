package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Program workflow step settlement and transition (SPX-63).
//
// A workflow-sourced Run settles through the terminal paths it already has.
// Each of them marks the entry pending, and a durable drain — after settlement,
// on startup and on the periodic recovery loop — applies the transition under
// the issue-then-run lock order the result publication path uses.
//
// The drain moves the issue only while it still sits on the entry's step and
// the entry is still current. Only the Run's own exit code decides where the
// issue goes; stdout and stderr are inert text. An abnormal end, a cancelled
// Run and an expired Run never advance the issue, and a report that arrives
// after the issue left the step resolves against its own entry only.

// errProgramEntryNotApplicable stops a transition whose entry is no longer
// current, or whose issue no longer sits on the entry's step, by rolling the
// status write back.
var errProgramEntryNotApplicable = errors.New("program workflow entry no longer applies")

// programWorkflowTransition is what an entry's terminal Run decides.
type programWorkflowTransition struct {
	// target is the status the issue moves to; empty means the issue stays.
	target string
	// reason names why the issue stays, for an entry that records a failure.
	reason string
}

// programEntryTransition decides the step transition from the Run's own
// termination: a normal exit 0 moves the issue to the entry's next status, a
// normal non-zero exit to its send-back status, and anything without a normal
// exit leaves the issue where it is.
func programEntryTransition(entry db.ProgramWorkflowEntry, run db.ProgramRun) programWorkflowTransition {
	if run.State != "succeeded" && run.State != "failed" || !run.ResultExitcode.Valid {
		reason := "abnormal_termination"
		switch run.State {
		case "cancelled":
			reason = "cancelled"
		case "expired":
			reason = "expired"
		}
		return programWorkflowTransition{reason: reason}
	}
	if run.ResultExitcode.Int32 == 0 {
		if entry.NextStatusKey == "" {
			return programWorkflowTransition{reason: "no_next_status"}
		}
		return programWorkflowTransition{target: entry.NextStatusKey}
	}
	if entry.BackStatusKey == "" {
		return programWorkflowTransition{reason: "no_back_status"}
	}
	return programWorkflowTransition{target: entry.BackStatusKey}
}

// markProgramWorkflowEntryPendingInTx marks the entry of a terminal Run
// pending. It is safe to call from any terminal path: an entry that is not
// current, or already resolved, is left alone.
func markProgramWorkflowEntryPendingInTx(ctx context.Context, qtx *db.Queries, workspaceID, runID pgtype.UUID) error {
	if !runID.Valid {
		return nil
	}
	_, err := qtx.MarkProgramWorkflowEntryPendingForRun(ctx, db.MarkProgramWorkflowEntryPendingForRunParams{
		WorkspaceID: workspaceID,
		RunID:       runID,
	})
	return err
}

// afterProgramRunSettled marks the Run's entry and Autopilot occurrence
// pending, drains the transitions they decide, and publishes the single result
// comment. Every terminal path calls it after its own commit.
func (h *Handler) afterProgramRunSettled(ctx context.Context, workspaceID, runID pgtype.UUID) {
	if _, err := h.Queries.MarkProgramWorkflowEntryPendingForRun(ctx, db.MarkProgramWorkflowEntryPendingForRunParams{
		WorkspaceID: workspaceID,
		RunID:       runID,
	}); err != nil {
		slog.Warn("program workflow entry: mark pending failed", "run_id", uuidToString(runID), "error", err)
	}
	if _, err := h.Queries.MarkAutopilotRunProgramSettlePendingForRun(ctx, runID); err != nil {
		slog.Warn("program autopilot occurrence: mark pending failed", "run_id", uuidToString(runID), "error", err)
	}
	h.drainProgramWorkflowTransitionsBestEffort(ctx)
	h.drainProgramAutopilotSettlementsBestEffort(ctx)
	h.publishProgramRunResultBestEffort(ctx, workspaceID, runID)
}

func (h *Handler) drainProgramWorkflowTransitionsBestEffort(ctx context.Context) {
	if _, err := h.DrainProgramWorkflowTransitions(ctx); err != nil {
		slog.Warn("program workflow transitions: drain failed", "error", err)
	}
}

// DrainProgramWorkflowTransitions resolves every current entry whose Run
// reached a terminal state. It is safe to call from startup, the periodic
// recovery loop and post-settle hooks: an entry already resolved, fenced or
// still running is left alone.
func (h *Handler) DrainProgramWorkflowTransitions(ctx context.Context) (int, error) {
	entries, err := h.Queries.ListPendingProgramWorkflowEntries(ctx, 64)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, entry := range entries {
		didMove, err := h.settleProgramWorkflowEntry(ctx, entry)
		if err != nil {
			// One entry's failure must not starve the rest of the page.
			slog.Warn("program workflow transition failed",
				"entry_id", uuidToString(entry.ID), "issue_id", uuidToString(entry.IssueID), "error", err)
			continue
		}
		if didMove {
			moved++
		}
	}
	return moved, nil
}

// settleProgramWorkflowEntry resolves one entry from its Run's termination.
func (h *Handler) settleProgramWorkflowEntry(ctx context.Context, entry db.ProgramWorkflowEntry) (bool, error) {
	if h.TxStarter == nil {
		return false, errors.New("program workflow transition requires transaction starter")
	}
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID:          entry.IssueID,
		WorkspaceID: entry.WorkspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, h.settleProgramWorkflowEntryInPlace(ctx, entry, programEntryOutcomeFailed, "issue_deleted")
		}
		return false, err
	}
	run, err := h.Queries.GetProgramRunInWorkspace(ctx, db.GetProgramRunInWorkspaceParams{
		WorkspaceID: entry.WorkspaceID,
		ID:          entry.RunID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, h.settleProgramWorkflowEntryInPlace(ctx, entry, programEntryOutcomeFailed, "run_missing")
		}
		return false, err
	}
	transition := programEntryTransition(entry, run)
	if transition.target == "" {
		return false, h.settleProgramWorkflowEntryInPlace(ctx, entry, programEntryOutcomeFailed, transition.reason)
	}
	// A report for a step the issue has left resolves against its own entry:
	// the issue keeps its status and the entry records why.
	if issue.Status != entry.StatusKey {
		return false, h.settleProgramWorkflowEntryInPlace(ctx, entry, programEntryOutcomeFailed, "step_left")
	}
	return h.applyProgramWorkflowTransition(ctx, entry, issue, run, transition.target)
}

// settleProgramWorkflowEntryInPlace records an entry's terminal outcome
// without moving the issue. It resolves only an entry that is still current
// and unresolved, so a duplicate or conflicting report cannot settle twice.
func (h *Handler) settleProgramWorkflowEntryInPlace(ctx context.Context, entry db.ProgramWorkflowEntry, outcome, reason string) error {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	locked, err := qtx.GetProgramWorkflowEntryForUpdate(ctx, db.GetProgramWorkflowEntryForUpdateParams{
		WorkspaceID: entry.WorkspaceID,
		ID:          entry.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if _, err := qtx.SettleProgramWorkflowEntry(ctx, db.SettleProgramWorkflowEntryParams{
		WorkspaceID: locked.WorkspaceID,
		ID:          locked.ID,
		Outcome:     outcome,
		Reason:      reason,
		State:       locked.State,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return tx.Commit(ctx)
}

// applyProgramWorkflowTransition moves the issue through the existing status
// write path and its guards. The entry is settled inside that write's
// transaction, under the issue row lock, so a concurrent move or a second
// drain cannot move the issue twice.
func (h *Handler) applyProgramWorkflowTransition(
	ctx context.Context,
	entry db.ProgramWorkflowEntry,
	prev db.Issue,
	run db.ProgramRun,
	target string,
) (bool, error) {
	params := db.UpdateIssueParams{
		ID:        prev.ID,
		ProjectID: prev.ProjectID,
		Status:    pgtype.Text{String: target, Valid: true},
	}
	hand, err := h.applyIssueWorkflow(ctx, prev, &params, true, false, false, nil)
	if err != nil {
		var notIn *issueworkflow.NotInWorkflowError
		var moved *issueworkflow.StepMovedError
		if errors.As(err, &notIn) || errors.As(err, &moved) {
			// The workflow's own guards refuse the move; the issue stays and
			// the entry records the refusal.
			return false, h.settleProgramWorkflowEntryInPlace(ctx, entry, programEntryOutcomeFailed, "status_not_in_workflow")
		}
		return false, err
	}
	rawFields := map[string]json.RawMessage{"status": json.RawMessage(`"` + target + `"`)}
	actorType := "program"
	actorID := uuidToString(entry.ProgramID)
	var applied bool
	updated, _, err := h.updateIssueWithStatusGuard(ctx, prev.WorkspaceID, params.Status.String, params, rawFields, hand != nil,
		func(ctx context.Context, qtx *db.Queries, lockedPrev, updatedIssue db.Issue) error {
			locked, err := qtx.GetProgramWorkflowEntryForUpdate(ctx, db.GetProgramWorkflowEntryForUpdateParams{
				WorkspaceID: entry.WorkspaceID,
				ID:          entry.ID,
			})
			if err != nil {
				return err
			}
			if locked.State != programEntryStateCurrent || locked.Outcome == programEntryOutcomeApplied ||
				locked.Outcome == programEntryOutcomeFailed || locked.Outcome == programEntryOutcomeBlocked {
				return errProgramEntryNotApplicable
			}
			if lockedPrev.Status != entry.StatusKey || updatedIssue.Status != target {
				return errProgramEntryNotApplicable
			}
			if _, err := qtx.SettleProgramWorkflowEntry(ctx, db.SettleProgramWorkflowEntryParams{
				WorkspaceID: locked.WorkspaceID,
				ID:          locked.ID,
				Outcome:     programEntryOutcomeApplied,
				Reason:      "",
				State:       programEntryStateCurrent,
			}); err != nil {
				return err
			}
			// Leaving the step fences the entry this transition came from.
			if err := h.fenceProgramWorkflowEntriesInTx(ctx, qtx, updatedIssue, actorType, actorID); err != nil {
				return err
			}
			if workflowHandoffIsProgram(hand) {
				var chained programWriteOutcome
				if err := h.enterProgramWorkflowStepInTx(ctx, qtx, programCallerFromRun(run), updatedIssue, hand, &chained); err != nil {
					return err
				}
			}
			applied = true
			return nil
		})
	if err != nil {
		if errors.Is(err, errProgramEntryNotApplicable) {
			return false, nil
		}
		return false, err
	}
	if !applied {
		return false, nil
	}
	h.afterProgramWorkflowTransition(ctx, prev, updated, hand, entry, run)
	return true, nil
}

// afterProgramWorkflowTransition records the move and starts whatever the
// step the issue landed on starts. It adds no comment, mention or wakeup of
// its own: the Run's single result comment is published by the settlement
// path.
func (h *Handler) afterProgramWorkflowTransition(
	ctx context.Context,
	prev, updated db.Issue,
	hand *workflowHandoff,
	entry db.ProgramWorkflowEntry,
	run db.ProgramRun,
) {
	prefix := h.getIssuePrefix(ctx, updated.WorkspaceID)
	resp := issueToResponse(updated, prefix)
	h.fillStatusCategory(ctx, updated.WorkspaceID, projectaccess.Hidden{}, &resp)
	payload := map[string]any{
		"issue":            resp,
		"assignee_changed": prev.AssigneeType != updated.AssigneeType || prev.AssigneeID != updated.AssigneeID,
		"status_changed":   prev.Status != updated.Status,
		"prev_status":      prev.Status,
		"creator_type":     prev.CreatorType,
		"creator_id":       uuidToString(prev.CreatorID),
		"program_run_id":   uuidToString(run.ID),
		"program_entry_id": uuidToString(entry.ID),
	}
	if hand != nil {
		payload["workflow_handoff"] = workflowHandoffPayload(updated, hand, "", false)
	}
	h.publish(protocol.EventIssueUpdated, uuidToString(updated.WorkspaceID), "program", uuidToString(entry.ProgramID), payload)

	if handoffStartsAgentRun(updated) {
		h.startHandoffAgentRun(ctx, prev, updated, hand, run)
	}
	if handoffStartsAgentRun(updated) && hand != nil {
		h.followHandoffStep(ctx, prev, updated)
	}
}

// handoffStartsAgentRun reports whether the step the issue landed on runs an
// agent or a squad.
func handoffStartsAgentRun(issue db.Issue) bool {
	return issue.AssigneeType.Valid && (issue.AssigneeType.String == "agent" || issue.AssigneeType.String == "squad")
}

// startHandoffAgentRun starts the run the step the issue landed on starts,
// under the authority the entry was admitted with. A Program step never
// reaches it: its entry admits a Program Run instead.
func (h *Handler) startHandoffAgentRun(ctx context.Context, prev, updated db.Issue, hand *workflowHandoff, run db.ProgramRun) {
	originator := uuidToString(run.InitiatorUserID)
	workspaceID := uuidToString(updated.WorkspaceID)
	actorID := uuidToString(run.ProgramID)
	probe := service.IssueTriggerProbe{
		CanAccessAgent: func(agent db.Agent) bool {
			return h.canInvokeAgent(ctx, agent, "program", actorID, originator, workspaceID)
		},
	}
	trigger, willRun := h.IssueService.WillEnqueueRun(ctx, service.IssueTriggerInput{
		Issue:              updated,
		PrevStatus:         prev.Status,
		AssigneeChanged:    prev.AssigneeType != updated.AssigneeType || prev.AssigneeID != updated.AssigneeID,
		StatusChanged:      prev.Status != updated.Status,
		EnteredHandoffStep: hand != nil,
	}, probe)
	logDeclinedIssueRun(ctx, updated, trigger)
	if !willRun {
		return
	}
	if _, reason := h.dispatchIssueRun(ctx, updated, trigger, "program", actorID, ""); reason != ReasonQueued && reason != ReasonCoalesced {
		slog.Warn("program workflow transition: handoff run not started",
			"issue_id", uuidToString(updated.ID), "reason", string(reason))
	}
}
