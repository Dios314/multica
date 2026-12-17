package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CommentProgramResultMeta carries trusted Program Run attribution and
// execution metadata outside the three-key JSON comment body so status,
// reason, truncation, and rename/disablement attribution stay cleanly separate
// from {"stdout","stderr","exitcode"}.
type CommentProgramResultMeta struct {
	ProgramID       string `json:"program_id"`
	ProgramName     string `json:"program_name,omitempty"`
	ProgramDisabled bool   `json:"program_disabled,omitempty"`
	RunID           string `json:"run_id"`
	State           string `json:"state"`
	Reason          string `json:"reason,omitempty"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	Summary         bool   `json:"summary,omitempty"`
}

// resolveSingleProgramLocalDirResource resolves the sole configured
// local_directory resource on an Issue's project. Multiple local_directory
// entries always fail closed (even if one is malformed) so execution never
// silently falls back to an alternative directory.
func resolveSingleProgramLocalDirResource(ctx context.Context, q *db.Queries, workspaceID, projectID pgtype.UUID) (db.ProjectResource, error) {
	if !projectID.Valid {
		return db.ProjectResource{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "program_binding_unavailable",
			message: "Program execution requires an Issue with a project",
		}
	}
	resources, err := q.ListProjectResourcesInWorkspace(ctx, db.ListProjectResourcesInWorkspaceParams{
		ProjectID:   projectID,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		return db.ProjectResource{}, err
	}
	var localDirs []db.ProjectResource
	for _, resource := range resources {
		if resource.ResourceType == "local_directory" {
			localDirs = append(localDirs, resource)
		}
	}
	if len(localDirs) == 0 {
		return db.ProjectResource{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "program_binding_unavailable",
			message: "Program execution requires a local_directory project resource",
		}
	}
	if len(localDirs) > 1 {
		return db.ProjectResource{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "ambiguous_project_resource",
			message: "Program execution requires one unambiguous local_directory project resource",
		}
	}
	if _, err := parseProgramLocalDirResource(localDirs[0]); err != nil {
		return db.ProjectResource{}, err
	}
	return localDirs[0], nil
}

// validateProgramExecutionReadiness runs the complete side-effect-free
// authority, project/directory binding, enabled Program, and pinned script
// integrity checks. Used for pre-write rejection, suppress_run validation,
// and dry-run previews.
func (h *Handler) validateProgramExecutionReadiness(
	ctx context.Context,
	q *db.Queries,
	r *http.Request,
	workspaceID string,
	projectID pgtype.UUID,
	programID pgtype.UUID,
) (programCallerContext, db.Program, db.ProjectResource, error) {
	caller, err := h.resolveProgramCallerFromRequest(ctx, q, r, workspaceID)
	if err != nil {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, err
	}
	prog, err := q.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: caller.wsUUID,
		ID:          programID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return programCallerContext{}, db.Program{}, db.ProjectResource{}, &programHTTPError{
				status:  http.StatusNotFound,
				code:    "not_found",
				message: "program not found",
			}
		}
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, err
	}
	if prog.DisabledAt.Valid {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "program_disabled",
			message: "cannot assign or invoke a disabled program",
		}
	}
	pr, err := resolveSingleProgramLocalDirResource(ctx, q, caller.wsUUID, projectID)
	if err != nil {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, err
	}
	if _, _, err := verifyPrincipalsProgramExecution(ctx, q, caller.wsUUID, projectID, pr, caller.principals, true); err != nil {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, err
	}
	ver, err := q.GetProgramVersion(ctx, db.GetProgramVersionParams{
		WorkspaceID: caller.wsUUID,
		ProgramID:   prog.ID,
		Version:     prog.CurrentVersion,
	})
	if err != nil {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "program_version_unavailable",
			message: "pinned program version is unavailable",
		}
	}
	plain, err := h.ProgramSecrets.Open(caller.wsUUID, prog.ID, ver.Version, ver.SourceSealed)
	if err != nil {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, &programHTTPError{
			status:  http.StatusServiceUnavailable,
			code:    "program_encryption_unavailable",
			message: "program script version cannot be decrypted",
		}
	}
	if sha, vErr := programsecret.ValidateScript(string(plain)); vErr != nil || sha != ver.SourceSha256 {
		return programCallerContext{}, db.Program{}, db.ProjectResource{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "program_integrity_error",
			message: "program script version failed integrity check",
		}
	}
	return caller, prog, pr, nil
}

// admitIssueProgramAssignmentInTx admits one durable Program Run for an
// effective Issue assignment inside the Issue's own write transaction. Any
// error (including domain denials) is returned so the enclosing transaction
// rolls back atomically, leaving neither a new assignee nor runnable work.
func (h *Handler) admitIssueProgramAssignmentInTx(ctx context.Context, qtx *db.Queries, r *http.Request, issue db.Issue) (db.ProgramRun, bool, error) {
	if !issue.AssigneeType.Valid || issue.AssigneeType.String != "program" || !issue.AssigneeID.Valid {
		return db.ProgramRun{}, false, nil
	}
	if !issue.ProgramAssignmentGeneration.Valid {
		return db.ProgramRun{}, false, &programHTTPError{
			status:  http.StatusConflict,
			code:    "missing_assignment_generation",
			message: "program assignment generation is missing",
		}
	}
	caller, err := h.resolveProgramCallerFromRequest(ctx, qtx, r, uuidToString(issue.WorkspaceID))
	if err != nil {
		return db.ProgramRun{}, false, err
	}
	pr, err := resolveSingleProgramLocalDirResource(ctx, qtx, issue.WorkspaceID, issue.ProjectID)
	if err != nil {
		return db.ProgramRun{}, false, err
	}
	eventID := "assign/" + uuidToString(issue.ProgramAssignmentGeneration)
	return h.AdmitProgramRunWithQueries(ctx, qtx, AdmitProgramRunInput{
		WorkspaceID:          issue.WorkspaceID,
		ProgramID:            issue.AssigneeID,
		ProjectID:            issue.ProjectID,
		ProjectResourceID:    pr.ID,
		SourceKind:           "issue",
		SourceID:             uuidToString(issue.ID),
		EventID:              eventID,
		IssueID:              issue.ID,
		AssignmentGeneration: issue.ProgramAssignmentGeneration,
		ActorType:            caller.actorType,
		ActorID:              caller.actorUUID,
		UserID:               caller.userUUID,
		Principals:           caller.principals,
	})
}

// fenceSupersededProgramAssignmentInTx cancels queued/claimed Runs and signals
// running Runs that belonged to a replaced Program assignment generation,
// running inside the Issue update transaction under the Issue row lock.
func fenceSupersededProgramAssignmentInTx(
	ctx context.Context,
	qtx *db.Queries,
	workspaceID, issueID, prevGeneration pgtype.UUID,
	actorType, actorID string,
) (int64, error) {
	if !prevGeneration.Valid {
		return 0, nil
	}
	actorUUID, _ := util.ParseUUID(actorID)
	cancelled, err := qtx.CancelSupersededProgramAssignmentRuns(ctx, db.CancelSupersededProgramAssignmentRunsParams{
		WorkspaceID:          workspaceID,
		IssueID:              issueID,
		AssignmentGeneration: prevGeneration,
		CancelledByActorType: pgtype.Text{String: actorType, Valid: actorType != ""},
		CancelledByActorID:   actorUUID,
	})
	if err != nil {
		return 0, err
	}
	if _, err := qtx.RequestCancelSupersededProgramAssignmentRuns(ctx, db.RequestCancelSupersededProgramAssignmentRunsParams{
		WorkspaceID:          workspaceID,
		IssueID:              issueID,
		AssignmentGeneration: prevGeneration,
		CancelledByActorType: pgtype.Text{String: actorType, Valid: actorType != ""},
		CancelledByActorID:   actorUUID,
	}); err != nil {
		return cancelled, err
	}
	return cancelled, nil
}

func programAdmissionOutcome(programID pgtype.UUID, run db.ProgramRun, replayed bool, err error) *IssueRunOutcome {
	if err != nil {
		return &IssueRunOutcome{
			TargetType: "program",
			TargetID:   uuidToString(programID),
			Status:     DispatchBlocked,
			ReasonCode: programErrorToDispatchReason(err),
		}
	}
	status, reason := DispatchQueued, ReasonQueued
	if replayed {
		status, reason = DispatchCoalesced, ReasonCoalesced
	}
	return &IssueRunOutcome{
		TargetType:   "program",
		TargetID:     uuidToString(run.ProgramID),
		Status:       status,
		ReasonCode:   reason,
		ProgramRunID: uuidToPtr(run.ID),
	}
}

// programErrorToDispatchReason maps internal admission denials to stable,
// enumeration-safe dispatch reason codes without revealing private targets.
func programErrorToDispatchReason(err error) DispatchReasonCode {
	var pe *programHTTPError
	if !errors.As(err, &pe) {
		return ReasonTargetUnavailable
	}
	switch pe.code {
	case "guest_forbidden", "access_revoked", "project_access_revoked",
		"daemon_access_denied", "daemon_owner_access_revoked",
		"daemon_owner_project_access_revoked", "directory_not_authorized",
		"daemon_not_authorized", "daemon_bash_unsupported", "ambiguous_identity":
		return ReasonInvocationNotAllowed
	default:
		return ReasonTargetUnavailable
	}
}

// programResultContent is the only active representation of a terminal
// Program result in an Issue comment. It deliberately has exactly three keys.
// The comment author, program_id, run_id, and program_result carry identity
// and status metadata outside this JSON body.
func programResultContent(run db.ProgramRun) (string, error) {
	var exitCode *int32
	if run.ResultExitcode.Valid {
		v := run.ResultExitcode.Int32
		exitCode = &v
	}
	return marshalProgramResultContent(run.ResultStdout, run.ResultStderr, exitCode)
}

func marshalProgramResultContent(stdout, stderr string, exitCode *int32) (string, error) {
	encoded, err := json.Marshal(ProgramRunResultResponse{
		Stdout:   stdout,
		Stderr:   stderr,
		ExitCode: exitCode,
	})
	return string(encoded), err
}

func programResultSummaryLabel(run db.ProgramRun) string {
	if run.ResultExitcode.Valid {
		return fmt.Sprintf("Program result: %s (exit %d)", run.State, run.ResultExitcode.Int32)
	}
	if run.ResultReason != "" {
		return fmt.Sprintf("Program result: %s (%s)", run.State, run.ResultReason)
	}
	return fmt.Sprintf("Program result: %s", run.State)
}

func (h *Handler) publishPendingProgramResultsBestEffort(ctx context.Context) {
	if _, err := h.PublishPendingProgramResults(ctx); err != nil {
		slog.Warn("publish pending program results failed", "error", err)
	}
}

func (h *Handler) publishProgramRunResultBestEffort(ctx context.Context, workspaceID, runID pgtype.UUID) {
	if _, err := h.publishProgramRunResult(ctx, workspaceID, runID); err != nil {
		slog.Warn("publish program run result failed", "run_id", uuidToString(runID), "error", err)
	}
}

// PublishPendingProgramResults drains durable terminal Issue-linked Runs. It
// is safe to call from startup, the periodic recovery loop, and post-settle
// hooks. Every publication transaction locks the Issue before the Run (matching
// Issue mutation lock order), inserts one server-owned inert comment row, and
// records the stable comment ID on the Run.
func (h *Handler) PublishPendingProgramResults(ctx context.Context) (int, error) {
	rows, err := h.Queries.ListPendingProgramRunResults(ctx, 64)
	if err != nil {
		return 0, err
	}
	published := 0
	for _, run := range rows {
		ok, err := h.publishProgramRunResult(ctx, run.WorkspaceID, run.ID)
		if err != nil {
			// One transient comment failure must not starve the rest of the
			// bounded recovery page.
			slog.Warn("publish program result failed", "run_id", uuidToString(run.ID), "error", err)
			continue
		}
		if ok {
			published++
		}
	}
	return published, nil
}

func (h *Handler) publishProgramRunResult(ctx context.Context, workspaceID, runID pgtype.UUID) (bool, error) {
	if h.TxStarter == nil {
		return false, errors.New("program result publication requires transaction starter")
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	scope, err := qtx.GetProgramRunIssueScope(ctx, db.GetProgramRunIssueScopeParams{
		WorkspaceID: workspaceID,
		ID:          runID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if !scope.IssueID.Valid {
		return false, nil
	}

	// Lock order: issue (FOR NO KEY UPDATE) BEFORE program_run (FOR UPDATE SKIP LOCKED).
	// Serializes publication with Issue deletion without upgrading locks when
	// CreateProgramResultComment touches issue.updated_at.
	_, issErr := qtx.LockIssueForNoKeyUpdate(ctx, db.LockIssueForNoKeyUpdateParams{
		ID:          scope.IssueID,
		WorkspaceID: workspaceID,
	})
	if issErr != nil && !errors.Is(issErr, pgx.ErrNoRows) {
		return false, issErr
	}

	run, err := qtx.LockPendingProgramRunResult(ctx, db.LockPendingProgramRunResultParams{
		WorkspaceID: workspaceID,
		ID:          runID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	// If the parent Issue was deleted, mark publication skipped so this Run
	// never recreates the parent or starves later pending Runs.
	if errors.Is(issErr, pgx.ErrNoRows) {
		if _, err := qtx.MarkProgramRunResultSkipped(ctx, db.MarkProgramRunResultSkippedParams{
			WorkspaceID: run.WorkspaceID,
			ID:          run.ID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return false, nil
	}

	commentID := dbid.NewV7()
	comment, err := qtx.CreateProgramResultComment(ctx, db.CreateProgramResultCommentParams{
		CommentID:    commentID,
		ProgramID:    run.ProgramID,
		ProgramRunID: run.ID,
		IssueID:      run.IssueID,
		WorkspaceID:  run.WorkspaceID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Resolve a unique-index collision ONLY against the same workspace,
		// Issue, and Program.
		comment, err = qtx.GetProgramResultComment(ctx, db.GetProgramResultCommentParams{
			WorkspaceID:  run.WorkspaceID,
			IssueID:      run.IssueID,
			ProgramRunID: run.ID,
			AuthorID:     run.ProgramID,
		})
	}
	if err != nil {
		return false, err
	}
	if _, err := qtx.MarkProgramRunResultPublished(ctx, db.MarkProgramRunResultPublishedParams{
		WorkspaceID:     run.WorkspaceID,
		ID:              run.ID,
		ResultCommentID: comment.ID,
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}

	// Broadcast ONLY inert metadata (never raw stdout/stderr!) so connected
	// clients invalidate their authorized comment queries by Issue ID without
	// leaking restricted output over realtime channels (AC05, AC12).
	resp := commentToResponse(comment, nil, nil)
	resp.Content = ""
	resp.ProgramID = uuidToPtr(run.ProgramID)
	resp.RunID = uuidToPtr(run.ID)
	resp.ProgramRunID = uuidToPtr(run.ID)
	h.publish(protocol.EventCommentCreated, uuidToString(run.WorkspaceID), "program", uuidToString(run.ProgramID), map[string]any{
		"comment":  resp,
		"issue_id": uuidToString(run.IssueID),
	})
	return true, nil
}

// projectProgramResultComments enriches authorized Program result comments with
// their immutable three-key JSON body (or a safe summary label when summaryMode
// is true) and conceals any result comment whose originating Run the caller is
// not currently authorized to read (non-guest + original Run project visibility
// + current Issue visibility).
func (h *Handler) projectProgramResultComments(
	ctx context.Context,
	r *http.Request,
	issue db.Issue,
	comments []db.Comment,
	responses []CommentResponse,
	summaryMode bool,
) ([]CommentResponse, error) {
	hasProgram := false
	runIDs := make([]pgtype.UUID, 0)
	progIDs := make([]pgtype.UUID, 0)
	runSeen := make(map[pgtype.UUID]struct{})
	progSeen := make(map[pgtype.UUID]struct{})
	for _, c := range comments {
		if c.AuthorType != "program" && !c.ProgramRunID.Valid {
			continue
		}
		hasProgram = true
		if c.ProgramRunID.Valid {
			if _, ok := runSeen[c.ProgramRunID]; !ok {
				runSeen[c.ProgramRunID] = struct{}{}
				runIDs = append(runIDs, c.ProgramRunID)
			}
		}
		if c.AuthorID.Valid {
			if _, ok := progSeen[c.AuthorID]; !ok {
				progSeen[c.AuthorID] = struct{}{}
				progIDs = append(progIDs, c.AuthorID)
			}
		}
	}
	if !hasProgram {
		return responses, nil
	}

	wsID := uuidToString(issue.WorkspaceID)
	caller, callerErr := h.resolveProgramCallerFromRequest(ctx, h.Queries, r, wsID)
	var hidden projectaccess.Hidden
	canInspectPrograms := callerErr == nil
	if canInspectPrograms {
		var hErr error
		hidden, hErr = h.hiddenProjects(r, wsID)
		if hErr != nil {
			return nil, hErr
		}
		// Require current Issue project visibility as part of the intersection.
		if !hidden.CanSeeProject(issue.ProjectID) {
			canInspectPrograms = false
		}
	}

	runsByID := make(map[pgtype.UUID]db.ProgramRun, len(runIDs))
	progsByID := make(map[pgtype.UUID]db.Program, len(progIDs))
	if canInspectPrograms && len(runIDs) > 0 {
		runs, err := h.Queries.ListProgramRunsByIDsInWorkspace(ctx, db.ListProgramRunsByIDsInWorkspaceParams{
			WorkspaceID: caller.wsUUID,
			Column2:     runIDs,
		})
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			runsByID[run.ID] = run
		}
	}
	if canInspectPrograms && len(progIDs) > 0 {
		progs, err := h.Queries.ListProgramsByIDsInWorkspace(ctx, db.ListProgramsByIDsInWorkspaceParams{
			WorkspaceID: caller.wsUUID,
			Column2:     progIDs,
		})
		if err != nil {
			return nil, err
		}
		for _, p := range progs {
			progsByID[p.ID] = p
		}
	}

	out := make([]CommentResponse, 0, len(responses))
	for i, resp := range responses {
		c := comments[i]
		if c.AuthorType != "program" && !c.ProgramRunID.Valid {
			out = append(out, resp)
			continue
		}
		if !canInspectPrograms || !c.ProgramRunID.Valid {
			continue
		}
		run, ok := runsByID[c.ProgramRunID]
		if !ok {
			continue
		}
		// Verify strict workspace, Issue, and Program binding plus original Run
		// project visibility for every caller principal.
		if run.WorkspaceID != issue.WorkspaceID || !run.IssueID.Valid || run.IssueID != issue.ID || run.ProgramID != c.AuthorID {
			continue
		}
		if !hidden.CanSeeProject(run.ProjectID) {
			continue
		}
		// Delegated agent calls must also ensure every principal can see the
		// Run's original project and the Issue's current project.
		principalsAllowed := true
		for _, p := range caller.principals {
			if p == caller.userUUID {
				continue
			}
			pm, mErr := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
				UserID:      p,
				WorkspaceID: caller.wsUUID,
			})
			if mErr != nil || projectaccess.IsGuestRole(pm.Role) {
				principalsAllowed = false
				break
			}
			pHidden, phErr := projectaccess.ForMember(ctx, h.Queries, pm)
			if phErr != nil || !pHidden.CanSeeProject(run.ProjectID) || !pHidden.CanSeeProject(issue.ProjectID) {
				principalsAllowed = false
				break
			}
		}
		if !principalsAllowed {
			continue
		}

		progName := ""
		progDisabled := false
		if p, pOK := progsByID[run.ProgramID]; pOK {
			progName = p.Name
			progDisabled = p.DisabledAt.Valid
		}

		pid := uuidToString(run.ProgramID)
		rid := uuidToString(run.ID)
		resp.ProgramID = &pid
		resp.RunID = &rid
		resp.ProgramRunID = &rid
		resp.ProgramResult = &CommentProgramResultMeta{
			ProgramID:       pid,
			ProgramName:     progName,
			ProgramDisabled: progDisabled,
			RunID:           rid,
			State:           run.State,
			Reason:          run.ResultReason,
			StdoutTruncated: run.ResultStdoutTruncated,
			StderrTruncated: run.ResultStderrTruncated,
			Summary:         summaryMode,
		}
		if summaryMode {
			resp.Content = programResultSummaryLabel(run)
			t := true
			resp.ContentTruncated = &t
		} else {
			body, err := programResultContent(run)
			if err != nil {
				return nil, err
			}
			resp.Content = body
			resp.ContentTruncated = nil
		}
		out = append(out, resp)
	}
	return out, nil
}
