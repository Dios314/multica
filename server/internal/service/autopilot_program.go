package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/fieldlimit"
	"github.com/multica-ai/multica/server/internal/issueposition"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Program Autopilot occurrence dispatch (SPX-64).
//
// A Program Autopilot never resolves a leader, never consults Agent readiness,
// never passes an invocation gate and never enqueues an Agent task. Every
// trigger kind reaches the same branch ahead of leader resolution, and the
// handler package — which owns the Program admission contract — admits the
// single Run for the occurrence inside the transaction that creates the issue.

// ProgramAutopilotAdmission is one Autopilot occurrence handed to a saved
// workspace Program. The occurrence identity is the Autopilot run.
type ProgramAutopilotAdmission struct {
	WorkspaceID    pgtype.UUID
	ProgramID      pgtype.UUID
	ProjectID      pgtype.UUID
	AutopilotRunID pgtype.UUID
	IssueID        pgtype.UUID
	UserID         pgtype.UUID
}

// ProgramAutopilotDispatcher admits and links the Program Run for one Autopilot
// occurrence inside the caller's transaction. The handler package implements
// it; the service package cannot import the handler package.
type ProgramAutopilotDispatcher interface {
	AdmitProgramAutopilotRun(
		ctx context.Context,
		qtx *db.Queries,
		in ProgramAutopilotAdmission,
	) (db.ProgramRun, bool, error)
}

// ProgramOccurrenceDenied is a fail-closed outcome: the occurrence records a
// terminal Autopilot run with an enumeration-safe reason, admits nothing,
// starts no process and enqueues no Agent task. It never falls back to an
// Agent, a squad, a synthetic Agent or a model session.
type ProgramOccurrenceDenied struct {
	Reason string
	Code   dispatch.ReasonCode
}

func (e *ProgramOccurrenceDenied) Error() string { return e.Reason }

// errProgramOccurrenceTerminal marks an occurrence that already recorded its
// terminal outcome. A replayed delivery, a retried request and a late report
// must never reopen it, create a second issue or admit a second Run.
var errProgramOccurrenceTerminal = errors.New("program autopilot occurrence already terminal")

// autopilotAssigneeIsProgram reports whether an Autopilot hands its occurrences
// to a saved workspace Program.
func autopilotAssigneeIsProgram(ap db.Autopilot) bool {
	return ap.AssigneeType == "program"
}

// programOccurrenceAuthorizingHuman resolves the human whose authority the
// occurrence spends: the member who pressed "run now", else the trigger's
// persisted created_by principal. A dispatch that resolves no human carries no
// authorization and is refused by the admission contract.
func (s *AutopilotService) programOccurrenceAuthorizingHuman(
	ctx context.Context,
	ap db.Autopilot,
	run *db.AutopilotRun,
	actorUserID pgtype.UUID,
) pgtype.UUID {
	if actorUserID.Valid {
		return actorUserID
	}
	return ResolveAutopilotTriggerPrincipal(ctx, s.Queries, run.TriggerID, ap.ID, ap.WorkspaceID)
}

// dispatchProgramOccurrence performs the downstream side effect of a Program
// Autopilot occurrence. It replaces leader resolution, the readiness gate, the
// invocation gate and the agent_task_queue insert for this assignee type.
func (s *AutopilotService) dispatchProgramOccurrence(
	ctx context.Context,
	ap db.Autopilot,
	triggerID pgtype.UUID,
	source string,
	run *db.AutopilotRun,
	actorUserID pgtype.UUID,
) (*db.AutopilotRun, dispatch.ReasonCode, error) {
	// An occurrence that already recorded its terminal outcome is never
	// reopened: its recorded result stays the occurrence's result, so a replay
	// can neither create a second issue nor admit a second Run.
	if latest, err := s.Queries.GetAutopilotRun(ctx, run.ID); err == nil && isAutopilotRunTerminal(latest) {
		*run = latest
		return run, "", nil
	}

	fail := func(reason string, code dispatch.ReasonCode, cause error) (*db.AutopilotRun, dispatch.ReasonCode, error) {
		updated, failErr := s.failAutopilotRun(ctx, autopilotRunFailure{
			ID:            run.ID,
			FailureReason: pgtype.Text{String: reason, Valid: true},
			ReasonCode:    pgtype.Text{String: string(code), Valid: code != ""},
		})
		if failErr != nil {
			slog.Warn("program autopilot: failed to record terminal run",
				"run_id", util.UUIDToString(run.ID), "error", failErr)
		} else {
			*run = updated
		}
		s.captureAutopilotRunFailed(ap, *run, source, reason)
		s.publishRunDone(util.UUIDToString(ap.WorkspaceID), *run, "failed")
		s.Queries.UpdateAutopilotLastRunAt(ctx, ap.ID)
		return run, code, cause
	}

	if s.ProgramDispatcher == nil {
		return fail("program autopilot dispatch is unavailable", dispatch.ReasonInternalError,
			errors.New("program autopilot dispatch is unavailable"))
	}

	// Refresh the autopilot row at dispatch time so the occurrence binds the
	// current project and Program, never a stale snapshot.
	current, err := s.Queries.GetAutopilotInWorkspace(ctx, db.GetAutopilotInWorkspaceParams{
		ID:          ap.ID,
		WorkspaceID: ap.WorkspaceID,
	})
	if err != nil {
		return fail("program autopilot could not be resolved", dispatch.ReasonInternalError, err)
	}
	if !autopilotAssigneeIsProgram(current) {
		return fail("autopilot no longer references a program", dispatch.ReasonTargetUnavailable,
			errors.New("autopilot no longer references a program"))
	}

	human := s.programOccurrenceAuthorizingHuman(ctx, current, run, actorUserID)
	if !human.Valid {
		return fail("this dispatch resolved no authorizing human", dispatch.ReasonInvocationNotAllowed,
			errors.New("this dispatch resolved no authorizing human"))
	}

	err = s.dispatchProgramOccurrenceInTx(ctx, current, triggerID, run, human)
	if err != nil {
		if errors.Is(err, errProgramOccurrenceTerminal) {
			return run, "", nil
		}
		var denied *ProgramOccurrenceDenied
		if errors.As(err, &denied) {
			return fail(denied.Reason, denied.Code, nil)
		}
		return fail("program autopilot dispatch failed", dispatch.ReasonInternalError, err)
	}

	s.Queries.UpdateAutopilotLastRunAt(ctx, ap.ID)
	s.Bus.Publish(events.Event{
		Type:        protocol.EventAutopilotRunStart,
		WorkspaceID: util.UUIDToString(ap.WorkspaceID),
		ActorType:   "system",
		Payload: map[string]any{
			"run_id":       util.UUIDToString(run.ID),
			"autopilot_id": util.UUIDToString(ap.ID),
			"source":       source,
			"status":       run.Status,
		},
	})
	return run, "", nil
}

// dispatchProgramOccurrenceInTx admits the occurrence's single Program Run. In
// create_issue mode the issue is created and the Run admitted in the same
// transaction, so a denial stores neither.
func (s *AutopilotService) dispatchProgramOccurrenceInTx(
	ctx context.Context,
	ap db.Autopilot,
	triggerID pgtype.UUID,
	run *db.AutopilotRun,
	human pgtype.UUID,
) error {
	switch ap.ExecutionMode {
	case "create_issue", "run_only":
	default:
		return &ProgramOccurrenceDenied{
			Reason: "autopilot execution mode is not supported for a program assignee",
			Code:   dispatch.ReasonInternalError,
		}
	}

	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := s.Queries.WithTx(tx)

	lockedRun, err := qtx.LockAutopilotRunForUpdate(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("lock autopilot run: %w", err)
	}
	// The row lock makes this the authoritative fence: an occurrence that
	// settled or was denied while this dispatch waited keeps its outcome.
	if isAutopilotRunTerminal(lockedRun) {
		*run = lockedRun
		return errProgramOccurrenceTerminal
	}
	// A replayed delivery, a repeated dispatch of the same occurrence and a
	// crash between run creation and dispatch all resolve to the original
	// occurrence: the link is written once and never overwritten.
	if lockedRun.ProgramRunID.Valid {
		*run = lockedRun
		return nil
	}

	var issue db.Issue
	createIssue := ap.ExecutionMode == "create_issue"
	if createIssue {
		issue, err = s.createProgramAutopilotIssueInTx(ctx, tx, qtx, ap, lockedRun, triggerID, human)
		if err != nil {
			return err
		}
	}

	programRun, _, err := s.ProgramDispatcher.AdmitProgramAutopilotRun(ctx, qtx, ProgramAutopilotAdmission{
		WorkspaceID:    ap.WorkspaceID,
		ProgramID:      ap.AssigneeID,
		ProjectID:      ap.ProjectID,
		AutopilotRunID: lockedRun.ID,
		IssueID:        issue.ID,
		UserID:         human,
	})
	if err != nil {
		return err
	}

	if createIssue {
		updatedRun, err := qtx.UpdateAutopilotRunIssueCreated(ctx, db.UpdateAutopilotRunIssueCreatedParams{
			ID:      lockedRun.ID,
			IssueID: issue.ID,
		})
		if err != nil {
			return fmt.Errorf("link run to issue: %w", err)
		}
		*run = updatedRun
		if _, err := settleAutopilotQuota(ctx, qtx, lockedRun.QuotaReservationID, true); err != nil {
			return fmt.Errorf("consume quota reservation: %w", err)
		}
	} else {
		// Reload so the caller observes the Program Run link this occurrence
		// just wrote.
		reloaded, err := qtx.GetAutopilotRun(ctx, lockedRun.ID)
		if err != nil {
			return fmt.Errorf("reload linked run: %w", err)
		}
		*run = reloaded
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	_ = programRun

	if createIssue {
		prefix := s.getIssuePrefix(ap.WorkspaceID)
		s.Bus.Publish(events.Event{
			Type:        protocol.EventIssueCreated,
			WorkspaceID: util.UUIDToString(ap.WorkspaceID),
			ActorType:   "member",
			ActorID:     util.UUIDToString(human),
			Payload: map[string]any{
				"issue": IssueToMapResolved(ctx, s.Queries, issue, prefix),
			},
		})
	}

	slog.Info("autopilot dispatched (program)",
		"autopilot_id", util.UUIDToString(ap.ID),
		"run_id", util.UUIDToString(run.ID),
		"execution_mode", ap.ExecutionMode,
		"program_run_id", util.UUIDToString(programRun.ID),
	)
	return nil
}

// createProgramAutopilotIssueInTx creates the single issue a create_issue
// occurrence owns. It writes the issue directly, so neither the ordinary
// assignment admission nor a workflow step entry admits a second Run for this
// occurrence.
func (s *AutopilotService) createProgramAutopilotIssueInTx(
	ctx context.Context,
	tx pgx.Tx,
	qtx *db.Queries,
	ap db.Autopilot,
	run db.AutopilotRun,
	triggerID pgtype.UUID,
	human pgtype.UUID,
) (db.Issue, error) {
	if run.WebhookDeliveryID.Valid {
		// A reclaimed delivery can overlap its previous worker. Serialize on
		// the run so both workers observe the same committed link.
		if err := qtx.LockIssueDuplicateKey(ctx, util.UUIDToString(run.ID)); err != nil {
			return db.Issue{}, fmt.Errorf("lock webhook run: %w", err)
		}
	}

	triggerTimezone := s.resolveAutopilotTriggerTimezone(ctx, triggerID)
	title := s.interpolateTemplate(ap, run, triggerTimezone)
	description := buildProgramAutopilotIssueDescription(ap, run, triggerTimezone)
	if err := fieldlimit.CheckIssueDescription(description.String, ""); err != nil {
		return db.Issue{}, fmt.Errorf("autopilot issue description: %w", err)
	}

	issueNumber, err := qtx.IncrementIssueCounter(ctx, ap.WorkspaceID)
	if err != nil {
		return db.Issue{}, fmt.Errorf("increment issue counter: %w", err)
	}
	newPosition, err := issueposition.NextTopPosition(ctx, tx, ap.WorkspaceID, "todo")
	if err != nil {
		return db.Issue{}, fmt.Errorf("get next issue position: %w", err)
	}

	issue, err := qtx.CreateIssueWithOrigin(ctx, db.CreateIssueWithOriginParams{
		ID:           dbid.NewV7(),
		WorkspaceID:  ap.WorkspaceID,
		Title:        title,
		Description:  description,
		Status:       "todo",
		Priority:     "none",
		AssigneeType: pgtype.Text{String: "program", Valid: true},
		AssigneeID:   ap.AssigneeID,
		// No Agent executes this occurrence, so the issue records the human
		// the occurrence acts for and keeps the Autopilot as its origin.
		CreatorType:   "member",
		CreatorID:     human,
		ParentIssueID: pgtype.UUID{},
		Position:      newPosition,
		StartDate:     pgtype.Date{},
		DueDate:       pgtype.Date{},
		Number:        issueNumber,
		ProjectID:     ap.ProjectID,
		OriginType:    pgtype.Text{String: "autopilot", Valid: true},
		OriginID:      ap.ID,
	})
	if err != nil {
		return db.Issue{}, classifyIssueNumberCollision(fmt.Errorf("create issue: %w", err), issueNumber)
	}

	templateSubs, err := qtx.ListAutopilotSubscribers(ctx, ap.ID)
	if err != nil {
		return db.Issue{}, fmt.Errorf("list autopilot subscribers: %w", err)
	}
	for _, sub := range templateSubs {
		if _, err := qtx.AddIssueSubscriber(ctx, db.AddIssueSubscriberParams{
			IssueID:  issue.ID,
			UserType: sub.UserType,
			UserID:   sub.UserID,
			Reason:   "autopilot",
		}); err != nil {
			return db.Issue{}, fmt.Errorf("add autopilot subscriber to issue: %w", err)
		}
	}
	return issue, nil
}

// buildProgramAutopilotIssueDescription renders the created issue's body. It
// carries the Autopilot's optional description and the trigger time only: no
// webhook payload, no runbook instructions and nothing the Run could read.
func buildProgramAutopilotIssueDescription(ap db.Autopilot, run db.AutopilotRun, triggerTimezone string) pgtype.Text {
	triggeredAt := formatAutopilotRunTimestamp(run, triggerTimezone)
	room := fieldlimit.IssueDescriptionMaxChars
	var b strings.Builder
	prompt := fitAutopilotPrompt(ap.Description.String, util.UUIDToString(ap.ID), room)
	b.WriteString(prompt)
	room -= utf8.RuneCountInString(prompt)
	note := "\n\n---\n*Autopilot run triggered at " + triggeredAt + ".*"
	if n := utf8.RuneCountInString(note); n <= room {
		b.WriteString(note)
	}
	return pgtype.Text{String: b.String(), Valid: true}
}

// SettleAutopilotRunFromProgramRun settles an Autopilot occurrence from the
// terminal state of its linked Program Run. Existing statuses, quota metering
// and the failure monitor are untouched: the run moves through the same
// terminal write every other occurrence uses.
//
// A Program Run that has not reached a terminal state leaves the occurrence
// alone, and an occurrence already settled is never reopened.
func (s *AutopilotService) SettleAutopilotRunFromProgramRun(
	ctx context.Context,
	runID pgtype.UUID,
	programRun db.ProgramRun,
) (db.AutopilotRun, bool, error) {
	run, err := s.Queries.GetAutopilotRun(ctx, runID)
	if err != nil {
		return db.AutopilotRun{}, false, err
	}
	switch run.Status {
	case "completed", "failed", "skipped":
		return run, false, nil
	}
	status, reason, terminal := programRunToAutopilotOutcome(programRun)
	if !terminal {
		return run, false, nil
	}

	var updated db.AutopilotRun
	if status == "completed" {
		updated, err = s.completeAutopilotRun(ctx, autopilotRunCompletion{ID: run.ID})
	} else {
		updated, err = s.failAutopilotRun(ctx, autopilotRunFailure{
			ID:            run.ID,
			FailureReason: pgtype.Text{String: reason, Valid: reason != ""},
			ReasonCode:    pgtype.Text{String: string(dispatch.ReasonInternalError), Valid: true},
		})
	}
	if err != nil {
		return run, false, err
	}
	autopilot, apErr := s.Queries.GetAutopilot(ctx, run.AutopilotID)
	if apErr == nil {
		if status == "completed" {
			s.captureAutopilotRunCompleted(autopilot, updated)
		} else {
			s.captureAutopilotRunFailed(autopilot, updated, updated.Source, reason)
		}
		s.publishRunDone(util.UUIDToString(autopilot.WorkspaceID), updated, status)
	}
	return updated, true, nil
}

// programRunToAutopilotOutcome maps a Program Run's state onto the Autopilot
// run status and reason it settles to. A Run that has not terminated yet maps
// to no outcome.
func programRunToAutopilotOutcome(run db.ProgramRun) (status string, reason string, terminal bool) {
	switch run.State {
	case "succeeded":
		return "completed", "", true
	case "failed":
		if run.ResultReason != "" {
			return "failed", run.ResultReason, true
		}
		return "failed", "program run failed", true
	case "cancelled":
		return "failed", "program run cancelled", true
	case "expired":
		return "failed", "program run expired", true
	default:
		return "", "", false
	}
}
