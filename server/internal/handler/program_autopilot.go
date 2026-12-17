package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Program Autopilot occurrences (SPX-64).
//
// An Autopilot whose assignee is a saved Program hands each occurrence to the
// Program Run admission contract, never to an Agent. The occurrence identity is
// the Autopilot run, so a replayed webhook delivery, a twice-dispatched
// scheduled occurrence, a retried Run now and a crash between run creation and
// dispatch all resolve to the original Run.
//
// The created issue settles from the Run's own exit code through a durable
// pending marker on the Autopilot run, drained after settlement and by the
// existing startup and periodic recovery loops, under the issue-then-run lock
// order the result publication path already uses.

// programAutopilotSettlePending / applied / failed mirror the marker column's
// check constraint.
const (
	programAutopilotSettlePending = "pending"
	programAutopilotSettleApplied = "applied"
	programAutopilotSettleFailed  = "failed"
)

// errProgramAutopilotNotApplicable stops a settlement whose occurrence is no
// longer pending, or whose issue moved underneath it, by rolling the status
// write back.
var errProgramAutopilotNotApplicable = errors.New("program autopilot occurrence no longer applies")

// programCallerForUser builds the Program caller context for a trusted
// occurrence: the human whose authority the occurrence spends. It carries no
// request-scoped actor, no Agent and no delegated principal.
func (h *Handler) programCallerForUser(
	ctx context.Context,
	q *db.Queries,
	workspaceID, userID pgtype.UUID,
) (programCallerContext, error) {
	if !userID.Valid {
		return programCallerContext{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "ambiguous_identity",
			message: "this occurrence resolved no authorizing human",
		}
	}
	member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      userID,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return programCallerContext{}, &programHTTPError{
				status:  http.StatusForbidden,
				code:    "access_revoked",
				message: "the person this occurrence acts for is no longer a workspace member",
			}
		}
		return programCallerContext{}, err
	}
	if projectaccess.IsGuestRole(member.Role) {
		return programCallerContext{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "guest_forbidden",
			message: "guests cannot execute programs",
		}
	}
	return programCallerContext{
		wsUUID:     workspaceID,
		wsID:       uuidToString(workspaceID),
		userUUID:   userID,
		actorType:  "member",
		actorUUID:  userID,
		role:       member.Role,
		principals: []pgtype.UUID{userID},
	}, nil
}

// programOccurrenceDenial maps an admission refusal to the enumeration-safe
// terminal outcome the Autopilot run records. An infrastructure failure is
// returned unchanged so the caller can tell the two apart.
func programOccurrenceDenial(err error) error {
	var pe *programHTTPError
	if !errors.As(err, &pe) {
		return err
	}
	code := programErrorToDispatchReason(err)
	reason := "the program occurrence could not be bound"
	if code == ReasonInvocationNotAllowed {
		reason = "the person this occurrence acts for may not invoke this program"
	}
	if pe.code == programMachineOfflineCode {
		reason = "no authorized machine is available"
	}
	return &service.ProgramOccurrenceDenied{Reason: reason, Code: code}
}

// programMachineOfflineCode names the AC13 outcome: the machine that owns the
// bound directory reports no online runtime, so the occurrence records a
// terminal failure instead of queueing or falling back to an Agent.
const programMachineOfflineCode = "machine_offline"

// requireProgramMachineOnline decides whether the machine that owns an
// occurrence's bound directory is available. Program and Agent share one
// daemon, so liveness is the daemon's agent_runtime rows: the machine is
// available while at least one of them is online inside the existing heartbeat
// freshness window, and a daemon with no runtime row at all is offline. The
// window is service.RuntimeHeartbeatStaleSeconds; no new window, sweeper or
// endpoint is introduced.
func (h *Handler) requireProgramMachineOnline(
	ctx context.Context,
	q *db.Queries,
	workspaceID pgtype.UUID,
	daemonID string,
) error {
	runtimes, err := q.ListAgentRuntimesByDaemonInWorkspace(ctx, db.ListAgentRuntimesByDaemonInWorkspaceParams{
		WorkspaceID: workspaceID,
		DaemonID:    pgtype.Text{String: daemonID, Valid: true},
	})
	if err != nil {
		return err
	}
	staleBefore := time.Now().Add(-time.Duration(service.RuntimeHeartbeatStaleSeconds) * time.Second)
	for _, rt := range runtimes {
		if rt.Status != "online" {
			continue
		}
		if !rt.LastSeenAt.Valid || rt.LastSeenAt.Time.Before(staleBefore) {
			continue
		}
		return nil
	}
	return &programHTTPError{
		status:  http.StatusConflict,
		code:    programMachineOfflineCode,
		message: "no authorized machine is available",
	}
}

// AdmitProgramAutopilotRun implements service.ProgramAutopilotDispatcher. It
// admits the occurrence's single Program Run inside the caller's transaction
// and links it to the Autopilot run exactly once.
func (h *Handler) AdmitProgramAutopilotRun(
	ctx context.Context,
	qtx *db.Queries,
	in service.ProgramAutopilotAdmission,
) (db.ProgramRun, bool, error) {
	caller, err := h.programCallerForUser(ctx, qtx, in.WorkspaceID, in.UserID)
	if err != nil {
		return db.ProgramRun{}, false, programOccurrenceDenial(err)
	}
	pr, err := resolveSingleProgramLocalDirResource(ctx, qtx, in.WorkspaceID, in.ProjectID)
	if err != nil {
		return db.ProgramRun{}, false, programOccurrenceDenial(err)
	}
	// AC13: an occurrence only admits while the machine that owns the bound
	// directory is available. An offline machine records a terminal failure and
	// never queues, starts a process or falls back to an Agent.
	parsedDir, err := parseProgramLocalDirResource(pr)
	if err != nil {
		return db.ProgramRun{}, false, programOccurrenceDenial(err)
	}
	if err := h.requireProgramMachineOnline(ctx, qtx, in.WorkspaceID, parsedDir.DaemonID); err != nil {
		return db.ProgramRun{}, false, programOccurrenceDenial(err)
	}
	run, replayed, err := h.AdmitProgramRunWithQueries(ctx, qtx, AdmitProgramRunInput{
		WorkspaceID:       in.WorkspaceID,
		ProgramID:         in.ProgramID,
		ProjectID:         in.ProjectID,
		ProjectResourceID: pr.ID,
		SourceKind:        "autopilot",
		SourceID:          uuidToString(in.AutopilotRunID),
		EventID:           "autopilot/" + uuidToString(in.AutopilotRunID),
		IssueID:           in.IssueID,
		ActorType:         caller.actorType,
		ActorID:           caller.actorUUID,
		UserID:            caller.userUUID,
		Principals:        caller.principals,
	})
	if err != nil {
		return db.ProgramRun{}, false, programOccurrenceDenial(err)
	}
	if _, err := qtx.SetAutopilotRunProgramRun(ctx, db.SetAutopilotRunProgramRunParams{
		RunID:        in.AutopilotRunID,
		ProgramRunID: run.ID,
	}); err != nil {
		return db.ProgramRun{}, false, err
	}
	return run, replayed, nil
}

func (h *Handler) drainProgramAutopilotSettlementsBestEffort(ctx context.Context) {
	if _, err := h.DrainProgramAutopilotSettlements(ctx); err != nil {
		slog.Warn("program autopilot settlements: drain failed", "error", err)
	}
}

// DrainProgramAutopilotSettlements resolves every pending occurrence whose
// Program Run reached a terminal state. It is safe to call from startup, the
// periodic recovery loop and post-settle hooks: an occurrence already resolved
// or still running is left alone.
func (h *Handler) DrainProgramAutopilotSettlements(ctx context.Context) (int, error) {
	runs, err := h.Queries.ListPendingAutopilotProgramSettlements(ctx, 64)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, run := range runs {
		didMove, err := h.settleProgramAutopilotOccurrence(ctx, run)
		if err != nil {
			// One occurrence's failure must not starve the rest of the page.
			slog.Warn("program autopilot settlement failed",
				"run_id", uuidToString(run.ID), "error", err)
			continue
		}
		if didMove {
			moved++
		}
	}
	return moved, nil
}

// resolveProgramAutopilotSettlementInPlace records an occurrence's terminal
// outcome without moving the issue. It resolves only an occurrence that is
// still pending, so a duplicate or conflicting report cannot settle twice.
func (h *Handler) resolveProgramAutopilotSettlementInPlace(ctx context.Context, run db.AutopilotRun, state, reason string) error {
	_, err := h.Queries.SettleAutopilotRunProgramSettlement(ctx, db.SettleAutopilotRunProgramSettlementParams{
		RunID:  run.ID,
		State:  pgtype.Text{String: state, Valid: true},
		Reason: reason,
	})
	return err
}

// settleProgramAutopilotOccurrence settles the Autopilot run from its Program
// Run's terminal state and, for a create_issue occurrence, resolves the single
// owner of the created issue's transition.
func (h *Handler) settleProgramAutopilotOccurrence(ctx context.Context, run db.AutopilotRun) (bool, error) {
	if h.TxStarter == nil {
		return false, errors.New("program autopilot settlement requires transaction starter")
	}
	if !run.ProgramRunID.Valid {
		return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleFailed, "program_run_missing")
	}
	autopilot, err := h.Queries.GetAutopilot(ctx, run.AutopilotID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleFailed, "autopilot_missing")
		}
		return false, err
	}
	programRun, err := h.Queries.GetProgramRunInWorkspace(ctx, db.GetProgramRunInWorkspaceParams{
		WorkspaceID: autopilot.WorkspaceID,
		ID:          run.ProgramRunID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleFailed, "program_run_missing")
		}
		return false, err
	}

	// The Autopilot run settles from the Program Run's terminal state; an
	// existing status, metering and the failure monitor are untouched.
	if h.AutopilotService != nil {
		if _, _, err := h.AutopilotService.SettleAutopilotRunFromProgramRun(ctx, run.ID, programRun); err != nil {
			slog.Warn("program autopilot: failed to settle autopilot run",
				"run_id", uuidToString(run.ID), "error", err)
		}
	}

	if !run.IssueID.Valid {
		return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleApplied, "no_issue")
	}
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID:          run.IssueID,
		WorkspaceID: autopilot.WorkspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleFailed, "issue_deleted")
		}
		return false, err
	}

	transition := h.programAutopilotTransition(ctx, issue, programRun)
	if transition.target == "" {
		return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleFailed, transition.reason)
	}
	return h.applyProgramAutopilotTransition(ctx, run, issue, programRun, transition.target)
}

// programAutopilotTransition decides where an Autopilot-created issue goes from
// its Run's own termination. Only the exit code decides; stdout and stderr are
// inert text. A project workflow that already settles Program work from the
// Run's outcome owns the transition, so the Autopilot's own Done/Blocked rule
// does not also apply.
func (h *Handler) programAutopilotTransition(
	ctx context.Context,
	issue db.Issue,
	run db.ProgramRun,
) programWorkflowTransition {
	if (run.State != "succeeded" && run.State != "failed") || !run.ResultExitcode.Valid {
		reason := "abnormal_termination"
		switch run.State {
		case "cancelled":
			reason = "cancelled"
		case "expired":
			reason = "expired"
		}
		return programWorkflowTransition{reason: reason}
	}
	exitZero := run.ResultExitcode.Int32 == 0

	// Only a workflow the project explicitly adopts governs the issue; the
	// workspace Default is a status vocabulary, not a transition owner.
	if def, project, err := issueworkflow.ForProject(ctx, h.Queries, issue.WorkspaceID, issue.ProjectID); err == nil &&
		def != nil && project.WorkflowID.Valid {
		if step, ok := def.Step(issue.Status); ok {
			if step.Handler.Type == issueworkflow.HandlerProgram {
				if exitZero {
					if next := def.NextStatus(issue.Status); next != "" {
						return programWorkflowTransition{target: next}
					}
					return programWorkflowTransition{reason: "no_next_status"}
				}
				if step.BackStatusKey != "" {
					return programWorkflowTransition{target: step.BackStatusKey}
				}
				return programWorkflowTransition{reason: "no_back_status"}
			}
			// The workflow governs this issue and no Program step decides the
			// transition from here, so the Autopilot's own Done/Blocked rule
			// must not advance it a second time (AC09).
			return programWorkflowTransition{reason: "workflow_governed"}
		}
	}

	if exitZero {
		return programWorkflowTransition{target: issuestatus.Done}
	}
	return programWorkflowTransition{target: issuestatus.Blocked}
}

// applyProgramAutopilotTransition moves the issue through the existing status
// write path and its guards. The occurrence is settled inside that write's
// transaction, under the issue row lock, so a concurrent move or a second drain
// cannot move the issue twice.
func (h *Handler) applyProgramAutopilotTransition(
	ctx context.Context,
	run db.AutopilotRun,
	prev db.Issue,
	programRun db.ProgramRun,
	target string,
) (bool, error) {
	params := db.UpdateIssueParams{
		ID:        prev.ID,
		ProjectID: prev.ProjectID,
		Status:    pgtype.Text{String: target, Valid: true},
	}
	// Status validity and the step-moved guard apply; no handoff step is
	// entered, so this occurrence starts no second Run and no dispatch.
	if _, err := h.applyIssueWorkflow(ctx, prev, &params, true, true, false, nil); err != nil {
		var notIn *issueworkflow.NotInWorkflowError
		var moved *issueworkflow.StepMovedError
		if errors.As(err, &notIn) || errors.As(err, &moved) {
			return false, h.resolveProgramAutopilotSettlementInPlace(ctx, run, programAutopilotSettleFailed, "status_not_in_workflow")
		}
		return false, err
	}

	rawFields := map[string]json.RawMessage{"status": json.RawMessage(`"` + target + `"`)}
	var applied bool
	updated, _, err := h.updateIssueWithStatusGuard(ctx, prev.WorkspaceID, params.Status.String, params, rawFields, false,
		func(ctx context.Context, qtx *db.Queries, lockedPrev, updatedIssue db.Issue) error {
			locked, err := qtx.LockAutopilotRunForUpdate(ctx, run.ID)
			if err != nil {
				return err
			}
			if locked.ProgramSettleState.Valid && locked.ProgramSettleState.String != programAutopilotSettlePending {
				return errProgramAutopilotNotApplicable
			}
			if lockedPrev.Status != prev.Status || updatedIssue.Status != target {
				return errProgramAutopilotNotApplicable
			}
			rows, err := qtx.SettleAutopilotRunProgramSettlement(ctx, db.SettleAutopilotRunProgramSettlementParams{
				RunID:  locked.ID,
				State:  pgtype.Text{String: programAutopilotSettleApplied, Valid: true},
				Reason: "",
			})
			if err != nil {
				return err
			}
			if rows == 0 {
				return errProgramAutopilotNotApplicable
			}
			applied = true
			return nil
		})
	if err != nil {
		if errors.Is(err, errProgramAutopilotNotApplicable) {
			return false, nil
		}
		return false, err
	}
	if !applied {
		return false, nil
	}

	prefix := h.getIssuePrefix(ctx, updated.WorkspaceID)
	resp := issueToResponse(updated, prefix)
	h.fillStatusCategory(ctx, updated.WorkspaceID, projectaccess.Hidden{}, &resp)
	h.publish(protocol.EventIssueUpdated, uuidToString(updated.WorkspaceID), "program", uuidToString(programRun.ProgramID), map[string]any{
		"issue":            resp,
		"assignee_changed": false,
		"status_changed":   prev.Status != updated.Status,
		"prev_status":      prev.Status,
		"creator_type":     prev.CreatorType,
		"creator_id":       uuidToString(prev.CreatorID),
		"program_run_id":   uuidToString(programRun.ID),
	})
	return true, nil
}

// programRunNeedsAfterSettle reports whether a terminal Program Run needs the
// post-settle hooks: an Issue-linked Run, or an Autopilot occurrence.
func programRunNeedsAfterSettle(issueID pgtype.UUID, sourceKind string) bool {
	return issueID.Valid || sourceKind == "autopilot"
}

// autopilotProgramRunResponse is the linked Program Run an Autopilot run
// history row and run detail expose.
type autopilotProgramRunResponse struct {
	RunID          string                   `json:"run_id"`
	ProgramID      string                   `json:"program_id"`
	ProgramVersion int64                    `json:"program_version"`
	SourceSHA256   string                   `json:"source_sha256"`
	State          string                   `json:"state"`
	Reason         string                   `json:"reason,omitempty"`
	StartedAt      *string                  `json:"started_at,omitempty"`
	FinishedAt     *string                  `json:"finished_at,omitempty"`
	DurationMS     *int64                   `json:"duration_ms,omitempty"`
	Result         ProgramRunResultResponse `json:"result"`
	Truncated      bool                     `json:"truncated,omitempty"`
}

// programRunDurationMS reports a terminal Run's wall-clock duration.
func programRunDurationMS(run db.ProgramRun) *int64 {
	if !run.StartedAt.Valid || !run.FinishedAt.Valid {
		return nil
	}
	ms := run.FinishedAt.Time.Sub(run.StartedAt.Time).Milliseconds()
	if ms < 0 {
		ms = 0
	}
	return &ms
}

func autopilotProgramRunToResponse(run db.ProgramRun) autopilotProgramRunResponse {
	var exitCode *int32
	if run.ResultExitcode.Valid {
		v := run.ResultExitcode.Int32
		exitCode = &v
	}
	return autopilotProgramRunResponse{
		RunID:          uuidToString(run.ID),
		ProgramID:      uuidToString(run.ProgramID),
		ProgramVersion: run.ProgramVersion,
		SourceSHA256:   run.SourceSha256,
		State:          run.State,
		Reason:         run.ResultReason,
		StartedAt:      timestampToPtr(run.StartedAt),
		FinishedAt:     timestampToPtr(run.FinishedAt),
		DurationMS:     programRunDurationMS(run),
		Result: ProgramRunResultResponse{
			Stdout:   run.ResultStdout,
			Stderr:   run.ResultStderr,
			ExitCode: exitCode,
		},
		Truncated: run.ResultStdoutTruncated || run.ResultStderrTruncated,
	}
}

// loadAutopilotProgramRuns resolves the linked Program Runs for a page of
// Autopilot runs, applying the intersection of the caller's Autopilot read
// rights and Program Run read rights. A Run the caller may not read is absent,
// so no output, state or reason leaks.
func (h *Handler) loadAutopilotProgramRuns(
	ctx context.Context,
	workspaceID pgtype.UUID,
	hidden projectaccess.Hidden,
	runs []db.AutopilotRun,
) map[string]autopilotProgramRunResponse {
	out := make(map[string]autopilotProgramRunResponse, len(runs))
	ids := make([]pgtype.UUID, 0, len(runs))
	seen := make(map[pgtype.UUID]struct{}, len(runs))
	for _, run := range runs {
		if !run.ProgramRunID.Valid {
			continue
		}
		if _, ok := seen[run.ProgramRunID]; ok {
			continue
		}
		seen[run.ProgramRunID] = struct{}{}
		ids = append(ids, run.ProgramRunID)
	}
	if len(ids) == 0 {
		return out
	}
	rows, err := h.Queries.ListProgramRunsByIDsInWorkspace(ctx, db.ListProgramRunsByIDsInWorkspaceParams{
		WorkspaceID: workspaceID,
		Column2:     ids,
	})
	if err != nil {
		slog.Warn("autopilot runs: failed to load linked program runs", "error", err)
		return out
	}
	byID := make(map[pgtype.UUID]db.ProgramRun, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	for _, run := range runs {
		if !run.ProgramRunID.Valid {
			continue
		}
		programRun, ok := byID[run.ProgramRunID]
		if !ok {
			continue
		}
		if !h.canReadProgramRun(ctx, h.Queries, hidden, programRun) {
			continue
		}
		out[uuidToString(run.ID)] = autopilotProgramRunToResponse(programRun)
	}
	return out
}
