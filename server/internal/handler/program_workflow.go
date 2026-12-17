package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Program workflow step entries (SPX-63).
//
// Entering a workflow step whose handler is a saved Program records one
// durable entry and admits at most one Program Run for it, inside the issue's
// own write transaction. The entry — not the assignee pair — decides dispatch:
// the same write never also admits an assign/<generation> Run, and an entry
// into a step the issue already carries the Program pair for still dispatches.
//
// An entry that cannot be bound (disabled Program, no single approved
// directory, daemon or principal authority, unavailable version) is recorded as
// an explicit blocked outcome and admits nothing: no alternative directory,
// daemon, Program or version is tried, and the status write itself still
// succeeds.

// programWorkflowEntryState and the outcome vocabulary mirror the entry table's
// check constraints.
const (
	programEntryStateCurrent = "current"
	programEntryStateStale   = "stale"

	programEntryOutcomeAwaiting = "awaiting"
	programEntryOutcomePending  = "pending"
	programEntryOutcomeApplied  = "applied"
	programEntryOutcomeFailed   = "failed"
	programEntryOutcomeBlocked  = "blocked"
)

// workflowHandoffIsProgram reports whether a handoff hands the step to a saved
// Program. The entry decides whether work starts, so the write path skips the
// assignment gate a hand-picked assignee passes.
func workflowHandoffIsProgram(hand *workflowHandoff) bool {
	return hand != nil && hand.step.Handler.Type == issueworkflow.HandlerProgram
}

// programWriteOutcome carries what an issue write's Program work produced, for
// the response and the realtime payload.
type programWriteOutcome struct {
	Outcome     *IssueRunOutcome
	RunID       *string
	FencedCount int64
}

// programIssueAfterWrite builds the after-write hook the issue write paths run
// inside their transaction: it fences the entries and assignment generation
// the write supersedes, and admits the work the write starts.
func (h *Handler) programIssueAfterWrite(
	r *http.Request,
	hand *workflowHandoff,
	actorType, actorID string,
	suppressRun bool,
	out *programWriteOutcome,
) issueAfterWriteHook {
	return func(ctx context.Context, qtx *db.Queries, prev, updated db.Issue) error {
		// Every write fences the entries whose step the issue has left, so a
		// report from one of them can no longer move the issue.
		if err := h.fenceProgramWorkflowEntriesInTx(ctx, qtx, updated, actorType, actorID); err != nil {
			return err
		}
		pairChanged := prev.AssigneeType.String != updated.AssigneeType.String || prev.AssigneeID != updated.AssigneeID
		if pairChanged && prev.ProgramAssignmentGeneration.Valid {
			n, err := fenceSupersededProgramAssignmentInTx(ctx, qtx, updated.WorkspaceID, updated.ID, prev.ProgramAssignmentGeneration, actorType, actorID)
			if err != nil {
				return err
			}
			out.FencedCount = n
		}
		if workflowHandoffIsProgram(hand) {
			if suppressRun {
				// The caller asked for no start; the step is entered without
				// an entry, exactly as an explicit assignment defers its Run.
				out.Outcome = &IssueRunOutcome{
					TargetType: "program",
					TargetID:   uuidToString(updated.AssigneeID),
					Status:     DispatchDeferred,
					ReasonCode: ReasonRunSuppressed,
				}
				return nil
			}
			caller, err := h.resolveProgramCallerFromRequest(ctx, qtx, r, uuidToString(updated.WorkspaceID))
			if err != nil {
				return h.blockProgramWorkflowEntry(ctx, qtx, updated, hand, err, out)
			}
			return h.enterProgramWorkflowStepInTx(ctx, qtx, caller, updated, hand, out)
		}
		if !pairChanged || !updated.AssigneeType.Valid || updated.AssigneeType.String != "program" {
			return nil
		}
		if suppressRun {
			if _, _, _, err := h.validateProgramExecutionReadiness(ctx, qtx, r, uuidToString(updated.WorkspaceID), updated.ProjectID, updated.AssigneeID); err != nil {
				return err
			}
			out.Outcome = &IssueRunOutcome{
				TargetType: "program",
				TargetID:   uuidToString(updated.AssigneeID),
				Status:     DispatchDeferred,
				ReasonCode: ReasonRunSuppressed,
			}
			return nil
		}
		run, replayed, err := h.admitIssueProgramAssignmentInTx(ctx, qtx, r, updated)
		if err != nil {
			return err
		}
		out.Outcome = programAdmissionOutcome(updated.AssigneeID, run, replayed, nil)
		out.RunID = uuidToPtr(run.ID)
		return nil
	}
}

// enterProgramWorkflowStepInTx records the issue's entry into a Program step
// and admits at most one Run for it. A replayed entry reuses the identity of
// the entry already current for the step, so its admission returns the
// original Run; a genuine re-entry gets a fresh generation.
func (h *Handler) enterProgramWorkflowStepInTx(
	ctx context.Context,
	qtx *db.Queries,
	caller programCallerContext,
	issue db.Issue,
	hand *workflowHandoff,
	out *programWriteOutcome,
) error {
	programID, err := parseUUIDString(hand.step.Handler.ID)
	if err != nil {
		return &programHTTPError{status: http.StatusBadRequest, code: "invalid_handler", message: "invalid program handler id"}
	}
	entry, err := qtx.InsertProgramWorkflowEntryOrNothing(ctx, db.InsertProgramWorkflowEntryOrNothingParams{
		ID:            dbid.NewV7(),
		WorkspaceID:   issue.WorkspaceID,
		IssueID:       issue.ID,
		WorkflowID:    hand.def.ID,
		StatusKey:     hand.step.StatusKey,
		ProgramID:     programID,
		NextStatusKey: hand.def.NextStatus(hand.step.StatusKey),
		BackStatusKey: hand.step.BackStatusKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		entry, err = qtx.GetCurrentProgramWorkflowEntry(ctx, db.GetCurrentProgramWorkflowEntryParams{
			WorkspaceID: issue.WorkspaceID,
			IssueID:     issue.ID,
			StatusKey:   hand.step.StatusKey,
		})
	}
	if err != nil {
		return err
	}
	// A duplicate delivery of an entry that was already refused returns the
	// original outcome instead of retrying the admission.
	if entry.Outcome == programEntryOutcomeBlocked {
		out.Outcome = &IssueRunOutcome{
			TargetType: "program",
			TargetID:   uuidToString(entry.ProgramID),
			Status:     DispatchBlocked,
			ReasonCode: DispatchReasonCode(entry.Reason),
		}
		return nil
	}

	run, replayed, admitErr := h.admitProgramWorkflowEntryRun(ctx, qtx, caller, issue, entry)
	if admitErr != nil {
		return h.blockProgramWorkflowEntry(ctx, qtx, issue, hand, admitErr, out)
	}
	if !entry.RunID.Valid {
		if _, err := qtx.SetProgramWorkflowEntryRun(ctx, db.SetProgramWorkflowEntryRunParams{
			WorkspaceID:    issue.WorkspaceID,
			ID:             entry.ID,
			RunID:          run.ID,
			ProgramVersion: pgtype.Int8{Int64: run.ProgramVersion, Valid: true},
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	out.Outcome = programAdmissionOutcome(entry.ProgramID, run, replayed, nil)
	out.RunID = uuidToPtr(run.ID)
	return nil
}

// admitProgramWorkflowEntryRun admits the entry's Run through the shared
// admission contract, with the entry generation as the event identity.
func (h *Handler) admitProgramWorkflowEntryRun(
	ctx context.Context,
	qtx *db.Queries,
	caller programCallerContext,
	issue db.Issue,
	entry db.ProgramWorkflowEntry,
) (db.ProgramRun, bool, error) {
	pr, err := resolveSingleProgramLocalDirResource(ctx, qtx, issue.WorkspaceID, issue.ProjectID)
	if err != nil {
		return db.ProgramRun{}, false, err
	}
	return h.AdmitProgramRunWithQueries(ctx, qtx, AdmitProgramRunInput{
		WorkspaceID:       issue.WorkspaceID,
		ProgramID:         entry.ProgramID,
		ProjectID:         issue.ProjectID,
		ProjectResourceID: pr.ID,
		SourceKind:        "workflow",
		SourceID:          uuidToString(issue.ID),
		EventID:           "workflow/" + uuidToString(entry.ID),
		IssueID:           issue.ID,
		ActorType:         caller.actorType,
		ActorID:           caller.actorUUID,
		UserID:            caller.userUUID,
		Principals:        caller.principals,
	})
}

// blockProgramWorkflowEntry fails closed: a denial is recorded as an explicit
// blocked entry with an enumeration-safe reason and admits nothing, so the
// status write the caller asked for still succeeds. An infrastructure failure
// is returned instead, so the whole write rolls back.
func (h *Handler) blockProgramWorkflowEntry(
	ctx context.Context,
	qtx *db.Queries,
	issue db.Issue,
	hand *workflowHandoff,
	cause error,
	out *programWriteOutcome,
) error {
	var pe *programHTTPError
	if !errors.As(cause, &pe) {
		return cause
	}
	reason := programErrorToDispatchReason(cause)
	programID, err := parseUUIDString(hand.step.Handler.ID)
	if err != nil {
		return cause
	}
	entry, err := qtx.InsertProgramWorkflowEntryOrNothing(ctx, db.InsertProgramWorkflowEntryOrNothingParams{
		ID:            dbid.NewV7(),
		WorkspaceID:   issue.WorkspaceID,
		IssueID:       issue.ID,
		WorkflowID:    hand.def.ID,
		StatusKey:     hand.step.StatusKey,
		ProgramID:     programID,
		NextStatusKey: hand.def.NextStatus(hand.step.StatusKey),
		BackStatusKey: hand.step.BackStatusKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		entry, err = qtx.GetCurrentProgramWorkflowEntry(ctx, db.GetCurrentProgramWorkflowEntryParams{
			WorkspaceID: issue.WorkspaceID,
			IssueID:     issue.ID,
			StatusKey:   hand.step.StatusKey,
		})
	}
	if err != nil {
		return err
	}
	if _, err := qtx.BlockProgramWorkflowEntry(ctx, db.BlockProgramWorkflowEntryParams{
		WorkspaceID: issue.WorkspaceID,
		ID:          entry.ID,
		Reason:      string(reason),
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	out.Outcome = &IssueRunOutcome{
		TargetType: "program",
		TargetID:   uuidToString(programID),
		Status:     DispatchBlocked,
		ReasonCode: reason,
	}
	return nil
}

// fenceProgramWorkflowEntriesInTx stops every entry whose step the issue has
// left: the entry stops being current, its queued and claimed Runs are
// cancelled and its running ones get a cancellation request.
func (h *Handler) fenceProgramWorkflowEntriesInTx(ctx context.Context, qtx *db.Queries, issue db.Issue, actorType, actorID string) error {
	entries, err := qtx.ListCurrentProgramWorkflowEntriesForIssue(ctx, db.ListCurrentProgramWorkflowEntriesForIssueParams{
		WorkspaceID: issue.WorkspaceID,
		IssueID:     issue.ID,
	})
	if err != nil {
		return err
	}
	actorUUID, _ := util.ParseUUID(actorID)
	for _, entry := range entries {
		if entry.StatusKey == issue.Status {
			continue
		}
		if err := fenceProgramWorkflowEntryInTx(ctx, qtx, entry, actorType, actorUUID); err != nil {
			return err
		}
	}
	return nil
}

// fenceProgramWorkflowEntryInTx fences one entry and the work it admitted. An
// entry that had not resolved yet records that it can no longer decide
// anything, so a late report is recorded against its own entry only.
func fenceProgramWorkflowEntryInTx(ctx context.Context, qtx *db.Queries, entry db.ProgramWorkflowEntry, actorType string, actorUUID pgtype.UUID) error {
	if _, err := qtx.SettleProgramWorkflowEntry(ctx, db.SettleProgramWorkflowEntryParams{
		WorkspaceID: entry.WorkspaceID,
		ID:          entry.ID,
		Outcome:     programEntryOutcomeFailed,
		Reason:      "step_left",
		State:       programEntryStateStale,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := qtx.MarkProgramWorkflowEntryStale(ctx, db.MarkProgramWorkflowEntryStaleParams{
		WorkspaceID: entry.WorkspaceID,
		ID:          entry.ID,
	}); err != nil {
		return err
	}
	if !entry.RunID.Valid {
		return nil
	}
	actor := pgtype.Text{String: actorType, Valid: actorType != ""}
	if _, err := qtx.CancelProgramWorkflowEntryRun(ctx, db.CancelProgramWorkflowEntryRunParams{
		WorkspaceID:          entry.WorkspaceID,
		ID:                   entry.RunID,
		CancelledByActorType: actor,
		CancelledByActorID:   actorUUID,
	}); err != nil {
		return err
	}
	_, err := qtx.RequestCancelProgramWorkflowEntryRun(ctx, db.RequestCancelProgramWorkflowEntryRunParams{
		WorkspaceID:          entry.WorkspaceID,
		ID:                   entry.RunID,
		CancelledByActorType: actor,
		CancelledByActorID:   actorUUID,
	})
	return err
}

// programCallerFromRun rebuilds the initiating caller of a workflow Run, so a
// chained entry is admitted under the authority the original entry was.
func programCallerFromRun(run db.ProgramRun) programCallerContext {
	return programCallerContext{
		wsUUID:     run.WorkspaceID,
		wsID:       uuidToString(run.WorkspaceID),
		userUUID:   run.InitiatorUserID,
		actorType:  run.InitiatorActorType,
		actorUUID:  run.InitiatorActorID,
		principals: run.InitiatingPrincipalIds,
	}
}
