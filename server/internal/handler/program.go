package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const (
	defaultProgramLeaseDuration    = 60 * time.Second
	defaultProgramExecutionTimeout = 5 * time.Minute
	maxProgramRequestBodyBytes     = 128 << 10 // 128 KiB (covers 64 KiB script + JSON metadata)
)

// ── Wire Types ──────────────────────────────────────────────────────────────

type CreateProgramRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Script      string `json:"script"`
}

type UpdateProgramRequest struct {
	ExpectedRevision *int64  `json:"expected_revision"`
	Name             *string `json:"name,omitempty"`
	Description      *string `json:"description,omitempty"`
	Script           *string `json:"script,omitempty"`
}

type DisableProgramRequest struct {
	ExpectedRevision *int64 `json:"expected_revision"`
}

type CreateProgramRunRequest struct {
	ProjectID         string `json:"project_id"`
	ProjectResourceID string `json:"project_resource_id"`
	IdempotencyKey    string `json:"idempotency_key,omitempty"`
}

type ProgramSummaryResponse struct {
	ID             string  `json:"id"`
	WorkspaceID    string  `json:"workspace_id"`
	Name           string  `json:"name"`
	Description    string  `json:"description"`
	Kind           string  `json:"kind"`
	CurrentVersion int64   `json:"current_version"`
	Revision       int64   `json:"revision"`
	CreatedBy      string  `json:"created_by"`
	UpdatedBy      string  `json:"updated_by"`
	DisabledAt     *string `json:"disabled_at,omitempty"`
	DisabledBy     *string `json:"disabled_by,omitempty"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
}

type ProgramDetailResponse struct {
	ProgramSummaryResponse
	SourceSHA256 string  `json:"source_sha256"`
	SourceBytes  int32   `json:"source_bytes"`
	Script       *string `json:"script,omitempty"`
}

type ProgramRunResultResponse struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode *int32 `json:"exitcode"`
}

type ProgramRunResponse struct {
	ID                string                   `json:"id"`
	WorkspaceID       string                   `json:"workspace_id"`
	ProgramID         string                   `json:"program_id"`
	ProgramVersion    int64                    `json:"program_version"`
	SourceSHA256      string                   `json:"source_sha256"`
	ProjectID         string                   `json:"project_id"`
	ProjectResourceID string                   `json:"project_resource_id"`
	DaemonID          string                   `json:"daemon_id"`
	SourceKind        string                   `json:"source_kind"`
	SourceID          string                   `json:"source_id"`
	EventID           string                   `json:"event_id"`
	IssueID           *string                  `json:"issue_id,omitempty"`
	InitiatorType     string                   `json:"initiator_actor_type"`
	InitiatorID       string                   `json:"initiator_actor_id"`
	State             string                   `json:"state"`
	Reason            string                   `json:"reason,omitempty"`
	StdoutTruncated   bool                     `json:"stdout_truncated"`
	StderrTruncated   bool                     `json:"stderr_truncated"`
	Result            ProgramRunResultResponse `json:"result"`
	CancelRequestedAt *string                  `json:"cancel_requested_at,omitempty"`
	StartedAt         *string                  `json:"started_at,omitempty"`
	FinishedAt        *string                  `json:"finished_at,omitempty"`
	CreatedAt         string                   `json:"created_at"`
	UpdatedAt         string                   `json:"updated_at"`
}

// ── Shared Admission Contract (Manual + Future Issue/Workflow/Autopilot) ────

// AdmitProgramRunInput is the single transactional Run admission contract
// shared by the manual API now and trusted Issue, Workflow, and Autopilot
// callers in subsequent changes.
type AdmitProgramRunInput struct {
	WorkspaceID          pgtype.UUID
	ProgramID            pgtype.UUID
	ProjectID            pgtype.UUID
	ProjectResourceID    pgtype.UUID
	SourceKind           string // manual | issue | workflow | autopilot
	SourceID             string
	EventID              string
	IssueID              pgtype.UUID // required for "issue", must be invalid for "manual"
	AssignmentGeneration pgtype.UUID // set only for Issue assignment Runs, NULL for mentions/manual
	ActorType            string
	ActorID              pgtype.UUID
	UserID               pgtype.UUID
	Principals           []pgtype.UUID
}

// ── Helpers ─────────────────────────────────────────────────────────────────

type programHTTPError struct {
	status  int
	code    string
	message string
}

func (e *programHTTPError) Error() string { return e.message }

func writeProgramJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": msg,
		"code":  code,
	})
}

func writeProgramHTTPErr(w http.ResponseWriter, err error) bool {
	var pe *programHTTPError
	if errors.As(err, &pe) {
		writeProgramJSONError(w, pe.status, pe.code, pe.message)
		return true
	}
	return false
}

func decodeStrictProgramJSON(body []byte, dst any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return errors.New("request body is required")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

// requireValidProgramJSONText rejects a script-bearing request body before JSON
// decoding: encoding/json silently substitutes U+FFFD for invalid UTF-8, so
// corrupt script bytes would otherwise pass later validation as valid text.
func requireValidProgramJSONText(w http.ResponseWriter, body []byte) bool {
	if utf8.Valid(body) {
		return true
	}
	writeProgramJSONError(w, http.StatusBadRequest, "invalid_script", "script source must be valid UTF-8")
	return false
}

func (h *Handler) programLeaseSeconds() float64 {
	if h.ProgramLeaseDuration > 0 {
		return h.ProgramLeaseDuration.Seconds()
	}
	return defaultProgramLeaseDuration.Seconds()
}

func (h *Handler) programTimeoutSeconds() float64 {
	if h.ProgramExecutionTimeout > 0 {
		return h.ProgramExecutionTimeout.Seconds()
	}
	return defaultProgramExecutionTimeout.Seconds()
}

func programToSummary(p db.Program) ProgramSummaryResponse {
	return ProgramSummaryResponse{
		ID:             uuidToString(p.ID),
		WorkspaceID:    uuidToString(p.WorkspaceID),
		Name:           p.Name,
		Description:    p.Description,
		Kind:           "bash",
		CurrentVersion: p.CurrentVersion,
		Revision:       p.Revision,
		CreatedBy:      uuidToString(p.CreatedBy),
		UpdatedBy:      uuidToString(p.UpdatedBy),
		DisabledAt:     timestampToPtr(p.DisabledAt),
		DisabledBy:     uuidToPtr(p.DisabledBy),
		CreatedAt:      p.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		UpdatedAt:      p.UpdatedAt.Time.UTC().Format(time.RFC3339Nano),
	}
}

// programDisplayName names a workspace Program for briefs and previews; empty
// when the workspace has no such Program.
func (h *Handler) programDisplayName(ctx context.Context, workspaceID, id pgtype.UUID) string {
	prog, err := h.Queries.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: workspaceID,
		ID:          id,
	})
	if err != nil {
		return ""
	}
	return prog.Name
}

func programRunToResponse(r db.ProgramRun) ProgramRunResponse {
	var exitCode *int32
	if r.ResultExitcode.Valid {
		v := r.ResultExitcode.Int32
		exitCode = &v
	}
	return ProgramRunResponse{
		ID:                uuidToString(r.ID),
		WorkspaceID:       uuidToString(r.WorkspaceID),
		ProgramID:         uuidToString(r.ProgramID),
		ProgramVersion:    r.ProgramVersion,
		SourceSHA256:      r.SourceSha256,
		ProjectID:         uuidToString(r.ProjectID),
		ProjectResourceID: uuidToString(r.ProjectResourceID),
		DaemonID:          r.DaemonID,
		SourceKind:        r.SourceKind,
		SourceID:          r.SourceID,
		EventID:           r.EventID,
		IssueID:           uuidToPtr(r.IssueID),
		InitiatorType:     r.InitiatorActorType,
		InitiatorID:       uuidToString(r.InitiatorActorID),
		State:             r.State,
		Reason:            r.ResultReason,
		StdoutTruncated:   r.ResultStdoutTruncated,
		StderrTruncated:   r.ResultStderrTruncated,
		Result: ProgramRunResultResponse{
			Stdout:   r.ResultStdout,
			Stderr:   r.ResultStderr,
			ExitCode: exitCode,
		},
		CancelRequestedAt: timestampToPtr(r.CancelRequestedAt),
		StartedAt:         timestampToPtr(r.StartedAt),
		FinishedAt:        timestampToPtr(r.FinishedAt),
		CreatedAt:         r.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		UpdatedAt:         r.UpdatedAt.Time.UTC().Format(time.RFC3339Nano),
	}
}

type programCallerContext struct {
	wsUUID     pgtype.UUID
	wsID       string
	userUUID   pgtype.UUID
	actorType  string
	actorUUID  pgtype.UUID
	role       string
	principals []pgtype.UUID
}

// resolveProgramCallerFromRequest validates non-guest workspace membership for
// the caller and every delegated principal (for agent task tokens), computing
// the capped workspace role so a delegated request cannot exceed its principals.
// Shared by manual Program HTTP endpoints and Issue/comment Program triggers.
func (h *Handler) resolveProgramCallerFromRequest(ctx context.Context, q *db.Queries, r *http.Request, wsIDRaw string) (programCallerContext, error) {
	userID := requestUserID(r)
	if userID == "" {
		return programCallerContext{}, &programHTTPError{status: http.StatusUnauthorized, code: "unauthorized", message: "unauthorized"}
	}
	wsUUID, err := util.ParseUUID(wsIDRaw)
	if err != nil {
		return programCallerContext{}, &programHTTPError{status: http.StatusBadRequest, code: "invalid_request", message: "invalid workspace_id"}
	}
	userUUID, err := util.ParseUUID(userID)
	if err != nil {
		return programCallerContext{}, &programHTTPError{status: http.StatusBadRequest, code: "invalid_request", message: "invalid user_id"}
	}
	member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      userUUID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return programCallerContext{}, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "workspace not found"}
		}
		return programCallerContext{}, err
	}
	if projectaccess.IsGuestRole(member.Role) {
		return programCallerContext{}, &programHTTPError{status: http.StatusForbidden, code: "guest_forbidden", message: "guests cannot access workspace programs"}
	}

	wsID := uuidToString(wsUUID)
	actorType, actorIDStr := h.resolveActor(r, userID, wsID)
	actorUUID, err := util.ParseUUID(actorIDStr)
	if err != nil {
		return programCallerContext{}, &programHTTPError{status: http.StatusForbidden, code: "ambiguous_identity", message: "unable to resolve caller identity"}
	}

	principals := []pgtype.UUID{userUUID}
	addPrincipal := func(id pgtype.UUID) {
		if id.Valid && !slices.Contains(principals, id) {
			principals = append(principals, id)
		}
	}
	effectiveRole := member.Role

	if run, isRun := middleware.TaskRunFromContext(ctx); isRun {
		capped, capErr := run.CapRole(ctx, q, member)
		if capErr != nil {
			return programCallerContext{}, &programHTTPError{status: http.StatusForbidden, code: "access_revoked", message: "a principal behind this agent run is no longer a workspace member"}
		}
		if projectaccess.IsGuestRole(capped.Role) {
			return programCallerContext{}, &programHTTPError{status: http.StatusForbidden, code: "guest_forbidden", message: "guests cannot access workspace programs"}
		}
		effectiveRole = capped.Role
		for _, p := range run.People() {
			addPrincipal(p)
		}
	}
	if actorType == "agent" {
		ag, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{
			ID:          actorUUID,
			WorkspaceID: wsUUID,
		})
		if err != nil || ag.ArchivedAt.Valid {
			return programCallerContext{}, &programHTTPError{status: http.StatusForbidden, code: "access_revoked", message: "acting agent is unavailable"}
		}
		if ag.OwnerID.Valid {
			addPrincipal(ag.OwnerID)
		}
	}

	// Verify every principal is a current non-guest workspace member.
	for _, p := range principals {
		pm, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
			UserID:      p,
			WorkspaceID: wsUUID,
		})
		if err != nil || projectaccess.IsGuestRole(pm.Role) {
			return programCallerContext{}, &programHTTPError{status: http.StatusForbidden, code: "access_revoked", message: "delegated principal lacks workspace access"}
		}
	}

	return programCallerContext{
		wsUUID:     wsUUID,
		wsID:       wsID,
		userUUID:   userUUID,
		actorType:  actorType,
		actorUUID:  actorUUID,
		role:       effectiveRole,
		principals: principals,
	}, nil
}

// resolveProgramCaller validates non-guest workspace membership for the caller
// and every delegated principal (for agent task tokens), computing the capped
// workspace role so a delegated request cannot exceed its principals.
func (h *Handler) resolveProgramCaller(w http.ResponseWriter, r *http.Request) (programCallerContext, bool) {
	if _, ok := requireUserID(w, r); !ok {
		return programCallerContext{}, false
	}
	wsID := h.resolveWorkspaceID(r)
	if _, ok := parseUUIDOrBadRequest(w, wsID, "workspace_id"); !ok {
		return programCallerContext{}, false
	}
	caller, err := h.resolveProgramCallerFromRequest(r.Context(), h.Queries, r, wsID)
	if err != nil {
		if writeProgramHTTPErr(w, err) {
			return programCallerContext{}, false
		}
		writeError(w, http.StatusInternalServerError, "failed to verify workspace membership")
		return programCallerContext{}, false
	}
	return caller, true
}

func isProgramManager(caller programCallerContext, prog db.Program) bool {
	if roleAllowed(caller.role, "owner", "admin") {
		return true
	}
	// A delegated agent run counts as the creator only when every principal
	// behind the run is the creator.
	for _, p := range caller.principals {
		if p != prog.CreatedBy {
			return false
		}
	}
	return len(caller.principals) > 0 && caller.userUUID == prog.CreatedBy
}

type parsedProgramLocalDir struct {
	DaemonID      string
	LocalPath     string
	ExecutionMode string
	Fingerprint   string
}

func parseProgramLocalDirResource(pr db.ProjectResource) (parsedProgramLocalDir, error) {
	if pr.ResourceType != "local_directory" {
		return parsedProgramLocalDir{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "invalid_project_resource",
			message: "project resource must be a local_directory",
		}
	}
	var ref struct {
		DaemonID      string `json:"daemon_id"`
		LocalPath     string `json:"local_path"`
		ExecutionMode string `json:"execution_mode"`
	}
	if err := json.Unmarshal([]byte(pr.ResourceRef), &ref); err != nil {
		return parsedProgramLocalDir{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "invalid_project_resource",
			message: "project resource_ref is malformed",
		}
	}
	daemonID := strings.TrimSpace(ref.DaemonID)
	localPath := strings.TrimSpace(ref.LocalPath)
	mode := strings.TrimSpace(ref.ExecutionMode)
	if daemonID == "" || localPath == "" || !filepath.IsAbs(localPath) {
		return parsedProgramLocalDir{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "invalid_project_resource",
			message: "project local_directory resource must have daemon_id and absolute local_path",
		}
	}
	if mode == "" {
		mode = "in_place"
	}
	if mode != "in_place" && mode != "worktree" {
		return parsedProgramLocalDir{}, &programHTTPError{
			status:  http.StatusConflict,
			code:    "unsupported_execution_mode",
			message: "unsupported local_directory execution_mode",
		}
	}
	cleanPath := filepath.Clean(localPath)
	return parsedProgramLocalDir{
		DaemonID:      daemonID,
		LocalPath:     cleanPath,
		ExecutionMode: mode,
		Fingerprint:   programsecret.ResourceFingerprint(pr.ResourceType, daemonID, cleanPath, mode),
	}, nil
}

func daemonAllowsPrincipal(d db.ProgramDaemon, userID pgtype.UUID) bool {
	if !userID.Valid || !d.OwnerID.Valid {
		return false
	}
	if d.OwnerID == userID {
		return true
	}
	if d.Visibility == "public" {
		return true
	}
	return d.Visibility == "private" && slices.Contains(d.SharedWith, userID)
}

func daemonAuthorizesPath(d db.ProgramDaemon, cleanLocalPath string) bool {
	target := filepath.Clean(strings.TrimSpace(cleanLocalPath))
	if target == "" {
		return false
	}
	for _, allowed := range d.AuthorizedPaths {
		if filepath.Clean(strings.TrimSpace(allowed)) == target {
			return true
		}
	}
	return false
}

// verifyPrincipalsProgramExecution checks current workspace membership,
// projectaccess (even for admins), positive daemon owner directory approval,
// and per-principal machine execution permission under transactional queries.
func verifyPrincipalsProgramExecution(
	ctx context.Context,
	q *db.Queries,
	workspaceID, projectID pgtype.UUID,
	pr db.ProjectResource,
	principals []pgtype.UUID,
	concealProject bool,
) (parsedProgramLocalDir, db.ProgramDaemon, error) {
	if len(principals) == 0 {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "ambiguous_identity",
			message: "no initiating principal",
		}
	}

	// 1. Project existence and visibility for every initiating principal
	//    (projectaccess applies even to workspace administrators).
	project, err := q.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{
		ID:          projectID,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
				status:  http.StatusNotFound,
				code:    "not_found",
				message: "project not found",
			}
		}
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, err
	}
	for _, p := range principals {
		member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
			UserID:      p,
			WorkspaceID: workspaceID,
		})
		if err != nil {
			if concealProject {
				return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "project not found"}
			}
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusForbidden, code: "access_revoked", message: "principal membership revoked"}
		}
		if projectaccess.IsGuestRole(member.Role) {
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusForbidden, code: "guest_forbidden", message: "guests cannot execute programs"}
		}
		hidden, err := projectaccess.ForMember(ctx, q, member)
		if err != nil {
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, err
		}
		if !hidden.CanSeeProject(project.ID) {
			if concealProject {
				return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "project not found"}
			}
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusForbidden, code: "project_access_revoked", message: "principal lacks project visibility"}
		}
	}
	if project.ArchivedAt.Valid {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusConflict, code: "project_archived", message: "project is archived"}
	}

	// 2. Resource binding validation.
	if pr.WorkspaceID != workspaceID || pr.ProjectID != project.ID {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "project resource not found"}
	}
	parsedDir, err := parseProgramLocalDirResource(pr)
	if err != nil {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, err
	}

	// 3. Target daemon Bash registration, owner standing, positive directory
	//    authorization, and per-principal machine execution permission.
	pd, err := q.GetProgramDaemon(ctx, db.GetProgramDaemonParams{
		WorkspaceID: workspaceID,
		DaemonID:    parsedDir.DaemonID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
				status:  http.StatusForbidden,
				code:    "daemon_not_authorized",
				message: "target daemon has not authorized bash program execution in this workspace",
			}
		}
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, err
	}
	if !pd.BashSupported {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "daemon_bash_unsupported",
			message: "target daemon does not advertise bash program support",
		}
	}

	// Verify daemon owner still holds non-guest workspace membership and project visibility.
	ownerMember, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      pd.OwnerID,
		WorkspaceID: workspaceID,
	})
	if err != nil || projectaccess.IsGuestRole(ownerMember.Role) {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "daemon_owner_access_revoked",
			message: "daemon owner no longer holds workspace membership",
		}
	}
	ownerHidden, err := projectaccess.ForMember(ctx, q, ownerMember)
	if err != nil {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, err
	}
	if !ownerHidden.CanSeeProject(project.ID) {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "daemon_owner_project_access_revoked",
			message: "daemon owner lacks project visibility",
		}
	}

	// Require positive directory authorization from the daemon owner.
	if !daemonAuthorizesPath(pd, parsedDir.LocalPath) {
		return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
			status:  http.StatusForbidden,
			code:    "directory_not_authorized",
			message: "daemon owner has not authorized program execution in this directory",
		}
	}

	// Require machine execution permission for every initiating principal.
	for _, p := range principals {
		if !daemonAllowsPrincipal(pd, p) {
			return parsedProgramLocalDir{}, db.ProgramDaemon{}, &programHTTPError{
				status:  http.StatusForbidden,
				code:    "daemon_access_denied",
				message: "caller is not permitted to execute programs on the target daemon",
			}
		}
	}

	return parsedDir, pd, nil
}

// ── Program Management HTTP Handlers ────────────────────────────────────────

// ListPrograms handles GET /api/programs.
// Never returns script source bytes.
func (h *Handler) ListPrograms(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	var nameQuery pgtype.Text
	if rawName := strings.TrimSpace(r.URL.Query().Get("name")); rawName != "" {
		nameQuery = pgtype.Text{String: strings.ToLower(rawName), Valid: true}
	}
	includeDisabled := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_disabled")), "true")
	limit := int32(50)
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 100 {
			limit = int32(v)
		}
	}
	offset := int32(0)
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			offset = int32(v)
		}
	}

	rows, err := h.Queries.ListProgramsInWorkspace(r.Context(), db.ListProgramsInWorkspaceParams{
		WorkspaceID:     caller.wsUUID,
		NameQuery:       nameQuery,
		IncludeDisabled: includeDisabled,
		Limit:           limit,
		Offset:          offset,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list programs")
		return
	}
	out := make([]ProgramSummaryResponse, 0, len(rows))
	for _, p := range rows {
		out = append(out, programToSummary(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"programs": out,
		"total":    len(out),
	})
}

// CreateProgram handles POST /api/programs.
func (h *Handler) CreateProgram(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	if !h.ProgramSecrets.HasKey() {
		writeProgramJSONError(w, http.StatusServiceUnavailable, "program_encryption_unavailable", "program script encryption key is not configured")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxProgramRequestBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProgramJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size")
			return
		}
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req CreateProgramRequest
	if !requireValidProgramJSONText(w, body) {
		return
	}
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	if k := strings.TrimSpace(req.Kind); k != "" && k != "bash" {
		writeProgramJSONError(w, http.StatusBadRequest, "unsupported_program_kind", "only bash programs are supported")
		return
	}

	displayName, normName, err := programsecret.ValidateName(req.Name)
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_name", err.Error())
		return
	}
	desc := strings.TrimSpace(req.Description)
	if len([]rune(desc)) > programsecret.MaxDescRunes {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_description", "description exceeds maximum length")
		return
	}
	shaHex, err := programsecret.ValidateScript(req.Script)
	if err != nil {
		code := "invalid_script"
		if errors.Is(err, programsecret.ErrScriptTooBig) {
			code = "script_too_large"
		}
		writeProgramJSONError(w, http.StatusBadRequest, code, err.Error())
		return
	}

	progID := dbid.NewV7()
	verID := dbid.NewV7()
	sealed, err := h.ProgramSecrets.Seal(caller.wsUUID, progID, 1, []byte(req.Script))
	if err != nil {
		writeProgramJSONError(w, http.StatusServiceUnavailable, "program_encryption_unavailable", "failed to seal program script")
		return
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	prog, err := qtx.CreateProgram(ctx, db.CreateProgramParams{
		ID:             progID,
		WorkspaceID:    caller.wsUUID,
		Name:           displayName,
		NormalizedName: normName,
		Description:    desc,
		CreatedBy:      caller.userUUID,
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeProgramJSONError(w, http.StatusConflict, "program_name_taken", "a program with this name already exists in this workspace")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create program")
		return
	}
	ver, err := qtx.CreateProgramVersion(ctx, db.CreateProgramVersionParams{
		ID:           verID,
		WorkspaceID:  caller.wsUUID,
		ProgramID:    prog.ID,
		Version:      1,
		SourceSealed: sealed,
		SourceSha256: shaHex,
		SourceBytes:  int32(len(req.Script)),
		CreatedBy:    caller.userUUID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to store program script version")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit program creation")
		return
	}

	writeJSON(w, http.StatusCreated, ProgramDetailResponse{
		ProgramSummaryResponse: programToSummary(prog),
		SourceSHA256:           ver.SourceSha256,
		SourceBytes:            ver.SourceBytes,
	})
}

// GetProgram handles GET /api/programs/{id}.
// Omits script source unless ?include_source=true AND caller is a manager.
func (h *Handler) GetProgram(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	progID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "program_id")
	if !ok {
		return
	}
	includeSource := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_source")), "true")

	ctx := r.Context()
	prog, err := h.Queries.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: caller.wsUUID,
		ID:          progID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "program not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load program")
		return
	}
	ver, err := h.Queries.GetProgramVersion(ctx, db.GetProgramVersionParams{
		WorkspaceID: caller.wsUUID,
		ProgramID:   prog.ID,
		Version:     prog.CurrentVersion,
	})
	if err != nil {
		writeProgramJSONError(w, http.StatusConflict, "program_version_unavailable", "pinned program script version is unavailable")
		return
	}

	resp := ProgramDetailResponse{
		ProgramSummaryResponse: programToSummary(prog),
		SourceSHA256:           ver.SourceSha256,
		SourceBytes:            ver.SourceBytes,
	}

	if includeSource {
		if !isProgramManager(caller, prog) {
			writeProgramJSONError(w, http.StatusForbidden, "program_source_forbidden", "only program managers may read script source")
			return
		}
		plain, err := h.ProgramSecrets.Open(caller.wsUUID, prog.ID, ver.Version, ver.SourceSealed)
		if err != nil {
			writeProgramJSONError(w, http.StatusServiceUnavailable, "program_encryption_unavailable", "program script could not be decrypted")
			return
		}
		src := string(plain)
		if sum, vErr := programsecret.ValidateScript(src); vErr != nil || sum != ver.SourceSha256 {
			writeProgramJSONError(w, http.StatusInternalServerError, "program_integrity_error", "program script failed integrity verification")
			return
		}
		resp.Script = &src
	}

	writeJSON(w, http.StatusOK, resp)
}

// UpdateProgram handles PUT /api/programs/{id}.
// Manager-only; requires expected_revision; rename preserves current_version;
// changed script atomically allocates a new immutable version.
func (h *Handler) UpdateProgram(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	progID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "program_id")
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxProgramRequestBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProgramJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size")
			return
		}
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req UpdateProgramRequest
	if !requireValidProgramJSONText(w, body) {
		return
	}
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	if req.ExpectedRevision == nil || *req.ExpectedRevision < 1 {
		writeProgramJSONError(w, http.StatusBadRequest, "expected_revision_required", "expected_revision must be >= 1")
		return
	}
	if req.Name == nil && req.Description == nil && req.Script == nil {
		writeProgramJSONError(w, http.StatusBadRequest, "no_changes", "at least one of name, description, or script must be provided")
		return
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	prog, err := qtx.GetProgramInWorkspaceForUpdate(ctx, db.GetProgramInWorkspaceForUpdateParams{
		WorkspaceID: caller.wsUUID,
		ID:          progID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "program not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to lock program")
		return
	}
	if !isProgramManager(caller, prog) {
		writeProgramJSONError(w, http.StatusForbidden, "program_manage_forbidden", "only the program creator or a workspace admin/owner may edit this program")
		return
	}
	if prog.DisabledAt.Valid {
		writeProgramJSONError(w, http.StatusConflict, "program_disabled", "cannot edit a disabled program")
		return
	}
	if prog.Revision != *req.ExpectedRevision {
		writeProgramJSONError(w, http.StatusConflict, "revision_conflict", "program revision changed; reload and retry")
		return
	}

	nextName := prog.Name
	nextNorm := prog.NormalizedName
	if req.Name != nil {
		disp, norm, err := programsecret.ValidateName(*req.Name)
		if err != nil {
			writeProgramJSONError(w, http.StatusBadRequest, "invalid_name", err.Error())
			return
		}
		nextName = disp
		nextNorm = norm
	}

	nextDesc := prog.Description
	if req.Description != nil {
		d := strings.TrimSpace(*req.Description)
		if len([]rune(d)) > programsecret.MaxDescRunes {
			writeProgramJSONError(w, http.StatusBadRequest, "invalid_description", "description exceeds maximum length")
			return
		}
		nextDesc = d
	}

	curVer, err := qtx.GetProgramVersion(ctx, db.GetProgramVersionParams{
		WorkspaceID: caller.wsUUID,
		ProgramID:   prog.ID,
		Version:     prog.CurrentVersion,
	})
	if err != nil {
		writeProgramJSONError(w, http.StatusConflict, "program_version_unavailable", "current program version is unavailable")
		return
	}

	nextVersion := prog.CurrentVersion
	activeVer := curVer
	if req.Script != nil {
		shaHex, err := programsecret.ValidateScript(*req.Script)
		if err != nil {
			code := "invalid_script"
			if errors.Is(err, programsecret.ErrScriptTooBig) {
				code = "script_too_large"
			}
			writeProgramJSONError(w, http.StatusBadRequest, code, err.Error())
			return
		}
		if shaHex != curVer.SourceSha256 {
			if !h.ProgramSecrets.HasKey() {
				writeProgramJSONError(w, http.StatusServiceUnavailable, "program_encryption_unavailable", "program script encryption key is not configured")
				return
			}
			nextVersion = prog.CurrentVersion + 1
			sealed, err := h.ProgramSecrets.Seal(caller.wsUUID, prog.ID, nextVersion, []byte(*req.Script))
			if err != nil {
				writeProgramJSONError(w, http.StatusServiceUnavailable, "program_encryption_unavailable", "failed to seal program script")
				return
			}
			newVer, err := qtx.CreateProgramVersion(ctx, db.CreateProgramVersionParams{
				ID:           dbid.NewV7(),
				WorkspaceID:  caller.wsUUID,
				ProgramID:    prog.ID,
				Version:      nextVersion,
				SourceSealed: sealed,
				SourceSha256: shaHex,
				SourceBytes:  int32(len(*req.Script)),
				CreatedBy:    caller.userUUID,
			})
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to store new program version")
				return
			}
			activeVer = newVer
		}
	}

	updated, err := qtx.UpdateProgramMetadata(ctx, db.UpdateProgramMetadataParams{
		WorkspaceID:    caller.wsUUID,
		ID:             prog.ID,
		Name:           nextName,
		NormalizedName: nextNorm,
		Description:    nextDesc,
		CurrentVersion: nextVersion,
		UpdatedBy:      caller.userUUID,
		Revision:       *req.ExpectedRevision,
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeProgramJSONError(w, http.StatusConflict, "program_name_taken", "a program with this name already exists in this workspace")
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			writeProgramJSONError(w, http.StatusConflict, "revision_conflict", "program revision changed; reload and retry")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update program")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit program update")
		return
	}

	writeJSON(w, http.StatusOK, ProgramDetailResponse{
		ProgramSummaryResponse: programToSummary(updated),
		SourceSHA256:           activeVer.SourceSha256,
		SourceBytes:            activeVer.SourceBytes,
	})
}

// DisableProgram handles POST /api/programs/{id}/disable.
func (h *Handler) DisableProgram(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	progID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "program_id")
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req DisableProgramRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	if req.ExpectedRevision == nil || *req.ExpectedRevision < 1 {
		writeProgramJSONError(w, http.StatusBadRequest, "expected_revision_required", "expected_revision must be >= 1")
		return
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	prog, err := qtx.GetProgramInWorkspaceForUpdate(ctx, db.GetProgramInWorkspaceForUpdateParams{
		WorkspaceID: caller.wsUUID,
		ID:          progID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "program not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to lock program")
		return
	}
	if !isProgramManager(caller, prog) {
		writeProgramJSONError(w, http.StatusForbidden, "program_manage_forbidden", "only the program creator or a workspace admin/owner may disable this program")
		return
	}
	if prog.DisabledAt.Valid {
		writeProgramJSONError(w, http.StatusConflict, "program_disabled", "program is already disabled")
		return
	}
	if prog.Revision != *req.ExpectedRevision {
		writeProgramJSONError(w, http.StatusConflict, "revision_conflict", "program revision changed; reload and retry")
		return
	}

	disabled, err := qtx.DisableProgram(ctx, db.DisableProgramParams{
		WorkspaceID: caller.wsUUID,
		ID:          prog.ID,
		DisabledBy:  caller.userUUID,
		Revision:    *req.ExpectedRevision,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeProgramJSONError(w, http.StatusConflict, "revision_conflict", "program revision changed")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to disable program")
		return
	}

	// Fence all queued and unstarted claimed runs immediately, and signal running runs to cancel.
	if _, err := qtx.CancelQueuedRunsForDisabledProgram(ctx, db.CancelQueuedRunsForDisabledProgramParams{
		WorkspaceID:        caller.wsUUID,
		ProgramID:          prog.ID,
		CancelledByActorID: caller.actorUUID,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to fence queued runs")
		return
	}
	if _, err := qtx.RequestCancelRunningRunsForDisabledProgram(ctx, db.RequestCancelRunningRunsForDisabledProgramParams{
		WorkspaceID:        caller.wsUUID,
		ProgramID:          prog.ID,
		CancelledByActorID: caller.actorUUID,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to request cancel on running runs")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit program disable")
		return
	}
	h.publishPendingProgramResultsBestEffort(ctx)

	writeJSON(w, http.StatusOK, programToSummary(disabled))
}

// ── Shared Transactional Run Admission & Run HTTP Handlers ──────────────────

// AdmitProgramRunWithQueries is the transaction-aware Run admission core shared
// by manual execution and enclosing Issue / comment transactions. It never
// opens or commits a transaction and uses conflict-safe insertion so a
// concurrent origin replay never aborts the caller's surrounding transaction.
// Returns (run, replayed, error).
func (h *Handler) AdmitProgramRunWithQueries(ctx context.Context, qtx *db.Queries, in AdmitProgramRunInput) (db.ProgramRun, bool, error) {
	switch in.SourceKind {
	case "manual":
		if in.IssueID.Valid {
			return db.ProgramRun{}, false, &programHTTPError{status: http.StatusBadRequest, code: "invalid_source", message: "manual runs must not carry an issue_id"}
		}
	case "issue":
		if !in.IssueID.Valid {
			return db.ProgramRun{}, false, &programHTTPError{status: http.StatusBadRequest, code: "invalid_source", message: "issue runs require an issue_id"}
		}
	case "workflow", "autopilot":
		// issue_id is optional for workflow/autopilot
	default:
		return db.ProgramRun{}, false, &programHTTPError{status: http.StatusBadRequest, code: "invalid_source", message: "unsupported source_kind"}
	}

	sourceID := strings.TrimSpace(in.SourceID)
	eventID := strings.TrimSpace(in.EventID)
	if sourceID == "" || len(sourceID) > programsecret.MaxEventIDBytes || eventID == "" || len(eventID) > programsecret.MaxEventIDBytes {
		return db.ProgramRun{}, false, &programHTTPError{status: http.StatusBadRequest, code: "invalid_event_id", message: "source_id and event_id must be 1..255 bytes"}
	}

	issueIDStr := ""
	if in.IssueID.Valid {
		issueIDStr = uuidToString(in.IssueID)
	}
	targetFP := programsecret.TargetFingerprint(
		uuidToString(in.ProgramID),
		uuidToString(in.ProjectID),
		uuidToString(in.ProjectResourceID),
		issueIDStr,
	)

	// 1. Validate project, resource, daemon ownership, positive directory
	//    authorization, and every initiating principal's authority BEFORE
	//    checking for an existing event replay (AC04/AC05).
	pr, err := qtx.GetProjectResourceInWorkspace(ctx, db.GetProjectResourceInWorkspaceParams{
		ID:          in.ProjectResourceID,
		WorkspaceID: in.WorkspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ProgramRun{}, false, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "project resource not found"}
		}
		return db.ProgramRun{}, false, err
	}
	parsedDir, pd, err := verifyPrincipalsProgramExecution(ctx, qtx, in.WorkspaceID, in.ProjectID, pr, in.Principals, true)
	if err != nil {
		return db.ProgramRun{}, false, err
	}

	// If an issue_id is supplied (Issue/Workflow/Autopilot origins), verify
	// it belongs to this workspace and project.
	if in.IssueID.Valid {
		iss, err := qtx.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
			ID:          in.IssueID,
			WorkspaceID: in.WorkspaceID,
		})
		if err != nil || !iss.ProjectID.Valid || iss.ProjectID != in.ProjectID {
			return db.ProgramRun{}, false, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "issue not found"}
		}
	}

	// 2. Check event deduplication AFTER authorization.
	if existing, err := qtx.GetProgramRunByOriginEvent(ctx, db.GetProgramRunByOriginEventParams{
		WorkspaceID: in.WorkspaceID,
		SourceKind:  in.SourceKind,
		SourceID:    sourceID,
		EventID:     eventID,
	}); err == nil {
		if !bytes.Equal(existing.TargetFingerprint, targetFP) {
			return db.ProgramRun{}, false, &programHTTPError{
				status:  http.StatusConflict,
				code:    "event_target_conflict",
				message: "event identity was already used for a different program or target",
			}
		}
		return existing, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return db.ProgramRun{}, false, err
	}

	// 3. Validate Program exists, is enabled, and its current pinned version
	//    exists and passes encryption/integrity verification.
	prog, err := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: in.WorkspaceID,
		ID:          in.ProgramID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ProgramRun{}, false, &programHTTPError{status: http.StatusNotFound, code: "not_found", message: "program not found"}
		}
		return db.ProgramRun{}, false, err
	}
	if prog.DisabledAt.Valid {
		return db.ProgramRun{}, false, &programHTTPError{status: http.StatusConflict, code: "program_disabled", message: "program is disabled"}
	}
	ver, err := qtx.GetProgramVersion(ctx, db.GetProgramVersionParams{
		WorkspaceID: in.WorkspaceID,
		ProgramID:   prog.ID,
		Version:     prog.CurrentVersion,
	})
	if err != nil {
		return db.ProgramRun{}, false, &programHTTPError{status: http.StatusConflict, code: "program_version_unavailable", message: "pinned program version is unavailable"}
	}
	plain, err := h.ProgramSecrets.Open(in.WorkspaceID, prog.ID, ver.Version, ver.SourceSealed)
	if err != nil {
		return db.ProgramRun{}, false, &programHTTPError{status: http.StatusServiceUnavailable, code: "program_encryption_unavailable", message: "program script version cannot be decrypted"}
	}
	if sha, vErr := programsecret.ValidateScript(string(plain)); vErr != nil || sha != ver.SourceSha256 {
		return db.ProgramRun{}, false, &programHTTPError{status: http.StatusConflict, code: "program_integrity_error", message: "program script version failed integrity check"}
	}

	// 4. Conflict-safe durable insert pinned to prog.CurrentVersion. On a
	//    concurrent duplicate of (workspace_id, source_kind, source_id, event_id),
	//    ON CONFLICT DO NOTHING returns pgx.ErrNoRows without aborting an
	//    enclosing transaction, and we reload and check target_fingerprint.
	run, err := qtx.InsertProgramRunOrNothing(ctx, db.InsertProgramRunOrNothingParams{
		ID:                     dbid.NewV7(),
		WorkspaceID:            in.WorkspaceID,
		ProgramID:              prog.ID,
		ProgramVersion:         ver.Version,
		SourceSha256:           ver.SourceSha256,
		ProjectID:              in.ProjectID,
		ProjectResourceID:      pr.ID,
		ResourceFingerprint:    parsedDir.Fingerprint,
		DaemonID:               parsedDir.DaemonID,
		DaemonOwnerID:          pd.OwnerID,
		SourceKind:             in.SourceKind,
		SourceID:               sourceID,
		EventID:                eventID,
		IssueID:                in.IssueID,
		AssignmentGeneration:   in.AssignmentGeneration,
		TargetFingerprint:      targetFP,
		InitiatorActorType:     in.ActorType,
		InitiatorActorID:       in.ActorID,
		InitiatorUserID:        in.UserID,
		InitiatingPrincipalIds: in.Principals,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		existing, getErr := qtx.GetProgramRunByOriginEvent(ctx, db.GetProgramRunByOriginEventParams{
			WorkspaceID: in.WorkspaceID,
			SourceKind:  in.SourceKind,
			SourceID:    sourceID,
			EventID:     eventID,
		})
		if getErr != nil {
			return db.ProgramRun{}, false, getErr
		}
		if !bytes.Equal(existing.TargetFingerprint, targetFP) {
			return db.ProgramRun{}, false, &programHTTPError{
				status:  http.StatusConflict,
				code:    "event_target_conflict",
				message: "event identity was already used for a different program or target",
			}
		}
		return existing, true, nil
	}
	if err != nil {
		return db.ProgramRun{}, false, err
	}
	return run, false, nil
}

// AdmitProgramRun is the standalone transactional wrapper around
// AdmitProgramRunWithQueries used by the manual API.
func (h *Handler) AdmitProgramRun(ctx context.Context, in AdmitProgramRunInput) (db.ProgramRun, bool, error) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return db.ProgramRun{}, false, err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	run, replayed, err := h.AdmitProgramRunWithQueries(ctx, qtx, in)
	if err != nil {
		return db.ProgramRun{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.ProgramRun{}, false, err
	}
	return run, replayed, nil
}

// CreateProgramRun handles POST /api/programs/{id}/runs (manual execution).
func (h *Handler) CreateProgramRun(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	progID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "program_id")
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req CreateProgramRunRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	projectUUID, ok := parseUUIDOrBadRequest(w, req.ProjectID, "project_id")
	if !ok {
		return
	}
	var resourceUUID pgtype.UUID
	if strings.TrimSpace(req.ProjectResourceID) != "" {
		resourceUUID, ok = parseUUIDOrBadRequest(w, req.ProjectResourceID, "project_resource_id")
		if !ok {
			return
		}
	} else {
		// When project_resource_id is omitted, allow unambiguous auto-resolution
		// only if the project has exactly one local_directory resource.
		resources, rErr := h.Queries.ListProjectResourcesInWorkspace(r.Context(), db.ListProjectResourcesInWorkspaceParams{
			ProjectID:   projectUUID,
			WorkspaceID: caller.wsUUID,
		})
		if rErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to load project resources")
			return
		}
		var localDirs []db.ProjectResource
		for _, pr := range resources {
			if pr.ResourceType == "local_directory" {
				localDirs = append(localDirs, pr)
			}
		}
		if len(localDirs) != 1 {
			writeProgramJSONError(w, http.StatusBadRequest, "project_resource_id_required", "project_resource_id is required unless the project has exactly one local_directory resource")
			return
		}
		resourceUUID = localDirs[0].ID
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey == "" {
		idemKey = strings.TrimSpace(req.IdempotencyKey)
	}
	if idemKey == "" {
		writeProgramJSONError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header or idempotency_key field is required so a repeated request returns the original run")
		return
	}
	if len(idemKey) > programsecret.MaxEventIDBytes {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key header or idempotency_key field must be <= 255 bytes")
		return
	}

	run, replayed, err := h.AdmitProgramRun(r.Context(), AdmitProgramRunInput{
		WorkspaceID:       caller.wsUUID,
		ProgramID:         progID,
		ProjectID:         projectUUID,
		ProjectResourceID: resourceUUID,
		SourceKind:        "manual",
		SourceID:          caller.actorType + ":" + uuidToString(caller.actorUUID),
		EventID:           idemKey,
		ActorType:         caller.actorType,
		ActorID:           caller.actorUUID,
		UserID:            caller.userUUID,
		Principals:        caller.principals,
	})
	if err != nil {
		if writeProgramHTTPErr(w, err) {
			return
		}
		slog.Warn("admit program run failed", "program_id", uuidToString(progID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to admit program run")
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, programRunToResponse(run))
}

// ListProgramRuns handles GET /api/programs/{id}/runs.
func (h *Handler) ListProgramRuns(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	progID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "program_id")
	if !ok {
		return
	}
	ctx := r.Context()
	if _, err := h.Queries.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: caller.wsUUID,
		ID:          progID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "program not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load program")
		return
	}

	limit := int32(50)
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 100 {
			limit = int32(v)
		}
	}
	offset := int32(0)
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			offset = int32(v)
		}
	}

	hidden, ok := h.requestHiddenProjects(w, r, caller.wsID)
	if !ok {
		return
	}

	rows, err := h.Queries.ListProgramRunsByProgram(ctx, db.ListProgramRunsByProgramParams{
		WorkspaceID: caller.wsUUID,
		ProgramID:   progID,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list program runs")
		return
	}

	out := make([]ProgramRunResponse, 0, len(rows))
	for _, row := range rows {
		if !h.canReadProgramRun(ctx, h.Queries, hidden, row) {
			continue
		}
		out = append(out, programRunToResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"runs":  out,
		"total": len(out),
	})
}

// canReadProgramRun enforces the intersection of original Run project access
// and current Issue visibility for Issue-linked Runs (AC05).
func (h *Handler) canReadProgramRun(ctx context.Context, q *db.Queries, hidden projectaccess.Hidden, run db.ProgramRun) bool {
	if !hidden.CanSeeProject(run.ProjectID) {
		return false
	}
	if !run.IssueID.Valid {
		return true
	}
	issue, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID:          run.IssueID,
		WorkspaceID: run.WorkspaceID,
	})
	if err != nil {
		// If the Issue was deleted, original Run project visibility still gates
		// historical Run inspection; any DB error fails closed.
		return errors.Is(err, pgx.ErrNoRows)
	}
	return hidden.CanSeeProject(issue.ProjectID)
}

// GetProgramRun handles GET /api/program-runs/{id}.
func (h *Handler) GetProgramRun(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	runID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "run_id")
	if !ok {
		return
	}
	ctx := r.Context()
	run, err := h.Queries.GetProgramRunInWorkspace(ctx, db.GetProgramRunInWorkspaceParams{
		WorkspaceID: caller.wsUUID,
		ID:          runID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "program run not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load program run")
		return
	}
	hidden, ok := h.requestHiddenProjects(w, r, caller.wsID)
	if !ok {
		return
	}
	if !h.canReadProgramRun(ctx, h.Queries, hidden, run) {
		writeError(w, http.StatusNotFound, "program run not found")
		return
	}
	writeJSON(w, http.StatusOK, programRunToResponse(run))
}

// CancelProgramRun handles POST /api/program-runs/{id}/cancel.
func (h *Handler) CancelProgramRun(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.resolveProgramCaller(w, r)
	if !ok {
		return
	}
	runID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "run_id")
	if !ok {
		return
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	locked, err := qtx.GetProgramRunInWorkspaceForUpdate(ctx, db.GetProgramRunInWorkspaceForUpdateParams{
		WorkspaceID: caller.wsUUID,
		ID:          runID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "program run not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to lock program run")
		return
	}

	// Verify current project visibility AND current Issue visibility (for
	// Issue-linked Runs) for every caller principal under lock (AC05).
	var linkedIssue *db.Issue
	if locked.IssueID.Valid {
		if iss, issErr := qtx.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
			ID:          locked.IssueID,
			WorkspaceID: caller.wsUUID,
		}); issErr == nil {
			linkedIssue = &iss
		} else if !errors.Is(issErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to check issue scope")
			return
		}
	}
	for _, p := range caller.principals {
		m, mErr := qtx.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
			UserID:      p,
			WorkspaceID: caller.wsUUID,
		})
		if mErr != nil {
			writeError(w, http.StatusNotFound, "program run not found")
			return
		}
		hidden, hErr := projectaccess.ForMember(ctx, qtx, m)
		if hErr != nil || !hidden.CanSeeProject(locked.ProjectID) {
			writeError(w, http.StatusNotFound, "program run not found")
			return
		}
		if linkedIssue != nil && !hidden.CanSeeProject(linkedIssue.ProjectID) {
			writeError(w, http.StatusNotFound, "program run not found")
			return
		}
	}

	prog, err := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: caller.wsUUID,
		ID:          locked.ProgramID,
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "program run not found")
		return
	}

	isRequester := caller.userUUID == locked.InitiatorUserID
	if !isRequester && !isProgramManager(caller, prog) {
		writeProgramJSONError(w, http.StatusForbidden, "program_cancel_forbidden", "only the requester or a program manager may cancel this run")
		return
	}

	// Expire an overdue started run before checking terminal state.
	if locked.State == "running" && (locked.LeaseExpired || locked.ExecutionExpired) {
		reason := "execution_lease_expired"
		if locked.ExecutionExpired {
			reason = "execution_deadline_exceeded"
		}
		expired, err := qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  caller.wsUUID,
			ID:           locked.ID,
			State:        "expired",
			ResultReason: reason,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to settle expired run")
			return
		}
		if err := markProgramWorkflowEntryPendingInTx(ctx, qtx, expired.WorkspaceID, expired.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to mark program workflow entry pending")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit")
			return
		}
		if programRunNeedsAfterSettle(expired.IssueID, expired.SourceKind) {
			h.afterProgramRunSettled(ctx, expired.WorkspaceID, expired.ID)
		}
		writeJSON(w, http.StatusOK, programRunToResponse(expired))
		return
	}

	// Terminal runs remain immutable; repeated cancellation is harmless.
	switch locked.State {
	case "succeeded", "failed", "cancelled", "expired":
		if err := tx.Commit(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit")
			return
		}
		writeJSON(w, http.StatusOK, programRunToResponse(lockedRowToProgramRun(locked)))
		return

	case "queued", "claimed":
		cancelled, err := qtx.CancelQueuedOrUnstartedProgramRun(ctx, db.CancelQueuedOrUnstartedProgramRunParams{
			WorkspaceID:          caller.wsUUID,
			ID:                   locked.ID,
			CancelledByActorType: pgtype.Text{String: caller.actorType, Valid: true},
			CancelledByActorID:   caller.actorUUID,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to cancel run")
			return
		}
		if err := markProgramWorkflowEntryPendingInTx(ctx, qtx, cancelled.WorkspaceID, cancelled.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to mark program workflow entry pending")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit cancel")
			return
		}
		if programRunNeedsAfterSettle(cancelled.IssueID, cancelled.SourceKind) {
			h.afterProgramRunSettled(ctx, cancelled.WorkspaceID, cancelled.ID)
		}
		writeJSON(w, http.StatusOK, programRunToResponse(cancelled))
		return

	case "running":
		updated, err := qtx.RequestCancelRunningProgramRun(ctx, db.RequestCancelRunningProgramRunParams{
			WorkspaceID:          caller.wsUUID,
			ID:                   locked.ID,
			CancelledByActorType: pgtype.Text{String: caller.actorType, Valid: true},
			CancelledByActorID:   caller.actorUUID,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to request cancel")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to commit cancel request")
			return
		}
		writeJSON(w, http.StatusOK, programRunToResponse(updated))
		return
	}

	writeError(w, http.StatusInternalServerError, "unexpected run state")
}

func lockedRowToProgramRun(r db.GetProgramRunInWorkspaceForUpdateRow) db.ProgramRun {
	return db.ProgramRun{
		ID:                     r.ID,
		WorkspaceID:            r.WorkspaceID,
		ProgramID:              r.ProgramID,
		ProgramVersion:         r.ProgramVersion,
		SourceSha256:           r.SourceSha256,
		ProjectID:              r.ProjectID,
		ProjectResourceID:      r.ProjectResourceID,
		ResourceFingerprint:    r.ResourceFingerprint,
		DaemonID:               r.DaemonID,
		DaemonOwnerID:          r.DaemonOwnerID,
		SourceKind:             r.SourceKind,
		SourceID:               r.SourceID,
		EventID:                r.EventID,
		IssueID:                r.IssueID,
		TargetFingerprint:      r.TargetFingerprint,
		InitiatorActorType:     r.InitiatorActorType,
		InitiatorActorID:       r.InitiatorActorID,
		InitiatorUserID:        r.InitiatorUserID,
		InitiatingPrincipalIds: r.InitiatingPrincipalIds,
		State:                  r.State,
		ClaimID:                r.ClaimID,
		ClaimRequestID:         r.ClaimRequestID,
		LeaseTokenHash:         r.LeaseTokenHash,
		LeaseClaimedAt:         r.LeaseClaimedAt,
		LeaseExpiresAt:         r.LeaseExpiresAt,
		StartConsumedAt:        r.StartConsumedAt,
		ExecutionDeadlineAt:    r.ExecutionDeadlineAt,
		CancelRequestedAt:      r.CancelRequestedAt,
		CancelledByActorType:   r.CancelledByActorType,
		CancelledByActorID:     r.CancelledByActorID,
		StartedAt:              r.StartedAt,
		FinishedAt:             r.FinishedAt,
		ResultStdout:           r.ResultStdout,
		ResultStderr:           r.ResultStderr,
		ResultExitcode:         r.ResultExitcode,
		ResultStdoutTruncated:  r.ResultStdoutTruncated,
		ResultStderrTruncated:  r.ResultStderrTruncated,
		ResultReason:           r.ResultReason,
		ResultDigest:           r.ResultDigest,
		ResultCommentID:        r.ResultCommentID,
		ResultPublishedAt:      r.ResultPublishedAt,
		AssignmentGeneration:   r.AssignmentGeneration,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	}
}

func newProgramLeaseToken() (raw, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	raw = "mpl_" + hex.EncodeToString(b)
	return raw, programsecret.HashToken(raw), nil
}

// RecoverProgramRuns expires overdue started runs (never blindly re-running
// them) and requeues overdue unstarted claims with cleared leases. Safe and
// idempotent to invoke on startup and periodically.
func (h *Handler) RecoverProgramRuns(ctx context.Context) (expiredStarted int64, requeuedUnstarted int64, err error) {
	expiredStarted, err = h.Queries.ExpireOverdueStartedProgramRuns(ctx)
	if err != nil {
		return 0, 0, err
	}
	requeuedUnstarted, err = h.Queries.RequeueOverdueUnstartedProgramRuns(ctx)
	if err != nil {
		return expiredStarted, 0, err
	}
	if _, err := h.DrainProgramWorkflowTransitions(ctx); err != nil {
		return expiredStarted, requeuedUnstarted, err
	}
	if _, err := h.DrainProgramAutopilotSettlements(ctx); err != nil {
		return expiredStarted, requeuedUnstarted, err
	}
	if _, err := h.PublishPendingProgramResults(ctx); err != nil {
		return expiredStarted, requeuedUnstarted, err
	}
	return expiredStarted, requeuedUnstarted, nil
}
