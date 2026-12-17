package handler

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/datakey"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// ── Daemon Wire Types ───────────────────────────────────────────────────────

// maxProgramExitCode is the largest status a normally exiting process can report.
const maxProgramExitCode = 255

// programClaimCandidatePageSize matches the SQL LIMIT on claimable keyset pages.
const programClaimCandidatePageSize = 32

// maxProgramClaimCandidatePagesPerCall bounds the number of keyset pages a single
// ClaimProgramRun call inspects before persisting the scan cursor and yielding.
// Combining a small per-call budget with a persistent ring cursor on program_daemon
// ensures every poll stays bounded while guaranteeing forward progress across
// arbitrarily large queues of temporarily unclaimable Runs without re-scanning
// the same prefix.
const maxProgramClaimCandidatePagesPerCall = 16

func programRunKeyAfter(createdAt time.Time, id pgtype.UUID, cursorCreatedAt time.Time, cursorID pgtype.UUID) bool {
	if createdAt.After(cursorCreatedAt) {
		return true
	}
	if createdAt.Before(cursorCreatedAt) {
		return false
	}
	return bytes.Compare(id.Bytes[:], cursorID.Bytes[:]) > 0
}

func programDaemonAllowedPrincipals(pd db.ProgramDaemon) []pgtype.UUID {
	allowed := make([]pgtype.UUID, 0, 1+len(pd.SharedWith))
	if pd.OwnerID.Valid {
		allowed = append(allowed, pd.OwnerID)
	}
	for _, id := range pd.SharedWith {
		if id.Valid && !slices.Contains(allowed, id) {
			allowed = append(allowed, id)
		}
	}
	return allowed
}

type programLookupCacheEntry struct {
	prog   db.Program
	exists bool
}

type projectResourceLookupCacheEntry struct {
	pr     db.ProjectResource
	exists bool
}

// programClaimScanCache memoizes read-only metadata and temporary (non-permanent)
// authorization denials within a single tryClaimProgramRunInWorkspace transaction.
// It is never shared across requests and never caches positive grants, so every
// granted Run still runs full live authorization checks.
type programClaimScanCache struct {
	programs       map[pgtype.UUID]programLookupCacheEntry
	resources      map[pgtype.UUID]projectResourceLookupCacheEntry
	tempAuthDenied map[string]bool
}

func newProgramClaimScanCache() *programClaimScanCache {
	return &programClaimScanCache{
		programs:       make(map[pgtype.UUID]programLookupCacheEntry),
		resources:      make(map[pgtype.UUID]projectResourceLookupCacheEntry),
		tempAuthDenied: make(map[string]bool),
	}
}

func programAuthDenialCacheKey(projectID, projectResourceID pgtype.UUID, principals []pgtype.UUID) string {
	var b strings.Builder
	b.Grow(72 + len(principals)*37)
	b.WriteString(uuidToString(projectID))
	b.WriteByte('|')
	b.WriteString(uuidToString(projectResourceID))
	for _, p := range principals {
		b.WriteByte('|')
		b.WriteString(uuidToString(p))
	}
	return b.String()
}

type RegisterProgramDaemonRequest struct {
	WorkspaceID           string   `json:"workspace_id"`
	DaemonID              string   `json:"daemon_id"`
	DeviceName            string   `json:"device_name,omitempty"`
	BashSupported         bool     `json:"bash_supported"`
	Visibility            string   `json:"visibility,omitempty"`
	SharedWith            []string `json:"shared_with,omitempty"`
	AuthorizedDirectories []string `json:"authorized_directories"`
}

type ClaimProgramRunRequest struct {
	DaemonID       string   `json:"daemon_id"`
	WorkspaceIDs   []string `json:"workspace_ids"`
	BashSupported  bool     `json:"bash_supported"`
	ClaimRequestID string   `json:"claim_request_id,omitempty"`
}

type ClaimProgramRunResponse struct {
	RunID               string `json:"run_id"`
	WorkspaceID         string `json:"workspace_id"`
	ProgramID           string `json:"program_id"`
	ProgramVersion      int64  `json:"program_version"`
	SourceSHA256        string `json:"source_sha256"`
	ProjectID           string `json:"project_id"`
	ProjectResourceID   string `json:"project_resource_id"`
	ResourceType        string `json:"resource_type"`
	ResourceRef         string `json:"resource_ref"`
	ResourceFingerprint string `json:"resource_fingerprint"`
	DaemonID            string `json:"daemon_id"`
	ClaimID             string `json:"claim_id"`
	LeaseToken          string `json:"lease_token"`
	LeaseExpiresAt      string `json:"lease_expires_at"`
	Script              string `json:"script"`
}

type StartProgramRunRequest struct {
	WorkspaceID string `json:"workspace_id"`
	DaemonID    string `json:"daemon_id"`
	ClaimID     string `json:"claim_id"`
	LeaseToken  string `json:"lease_token"`
}

type StartProgramRunResponse struct {
	RunID               string `json:"run_id"`
	State               string `json:"state"`
	StartedAt           string `json:"started_at"`
	LeaseExpiresAt      string `json:"lease_expires_at"`
	ExecutionDeadlineAt string `json:"execution_deadline_at"`
}

type HeartbeatProgramRunRequest struct {
	WorkspaceID string `json:"workspace_id"`
	DaemonID    string `json:"daemon_id"`
	ClaimID     string `json:"claim_id"`
	LeaseToken  string `json:"lease_token"`
}

type HeartbeatProgramRunResponse struct {
	RunID               string  `json:"run_id"`
	Active              bool    `json:"active"`
	Cancelled           bool    `json:"cancelled"`
	Reason              string  `json:"reason,omitempty"`
	LeaseExpiresAt      *string `json:"lease_expires_at,omitempty"`
	ExecutionDeadlineAt *string `json:"execution_deadline_at,omitempty"`
}

type SubmitProgramRunResultRequest struct {
	WorkspaceID        string `json:"workspace_id"`
	DaemonID           string `json:"daemon_id"`
	ClaimID            string `json:"claim_id"`
	LeaseToken         string `json:"lease_token"`
	Stdout             string `json:"stdout"`
	Stderr             string `json:"stderr"`
	ExitCode           *int   `json:"exitcode"`
	StdoutTruncated    bool   `json:"stdout_truncated"`
	StderrTruncated    bool   `json:"stderr_truncated"`
	TerminatedNormally bool   `json:"terminated_normally"`
	AbnormalReason     string `json:"abnormal_reason,omitempty"`
}

// ── Daemon Auth Helpers ─────────────────────────────────────────────────────

type programDaemonAuth struct {
	wsUUID   pgtype.UUID
	wsID     string
	daemonID string
	ownerID  pgtype.UUID
}

func (h *Handler) resolveProgramDaemonCaller(w http.ResponseWriter, r *http.Request, wsIDRaw, daemonIDRaw string) (programDaemonAuth, bool) {
	wsUUID, ok := parseUUIDOrBadRequest(w, strings.TrimSpace(wsIDRaw), "workspace_id")
	if !ok {
		return programDaemonAuth{}, false
	}
	wsID := uuidToString(wsUUID)
	daemonID := strings.TrimSpace(daemonIDRaw)
	if daemonID == "" {
		writeProgramJSONError(w, http.StatusBadRequest, "daemon_id_required", "daemon_id is required")
		return programDaemonAuth{}, false
	}

	if !h.requireDaemonWorkspaceAccess(w, r, wsID) {
		return programDaemonAuth{}, false
	}

	var ownerID pgtype.UUID
	if tokenWs := middleware.DaemonWorkspaceIDFromContext(r.Context()); tokenWs != "" {
		if tokenWs != wsID {
			writeError(w, http.StatusNotFound, "workspace not found")
			return programDaemonAuth{}, false
		}
		if tokenDaemon := middleware.DaemonIDFromContext(r.Context()); tokenDaemon == "" || tokenDaemon != daemonID {
			writeProgramJSONError(w, http.StatusForbidden, "daemon_identity_mismatch", "daemon identity does not match credential")
			return programDaemonAuth{}, false
		}
		if isQoderManagedDaemonID(daemonID) {
			writeProgramJSONError(w, http.StatusForbidden, "managed_daemon_forbidden", "managed cloud daemons cannot execute local bash programs")
			return programDaemonAuth{}, false
		}
		tokenOwner := middleware.DaemonTokenOwnerIDFromContext(r.Context())
		if tokenOwner == "" {
			writeProgramJSONError(w, http.StatusForbidden, "daemon_owner_required", "daemon token must be bound to an owner")
			return programDaemonAuth{}, false
		}
		parsedOwner, err := util.ParseUUID(tokenOwner)
		if err != nil {
			writeProgramJSONError(w, http.StatusForbidden, "daemon_owner_required", "invalid daemon token owner")
			return programDaemonAuth{}, false
		}
		ownerID = parsedOwner
	} else {
		userID := requestUserID(r)
		parsedOwner, err := util.ParseUUID(userID)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return programDaemonAuth{}, false
		}
		ownerID = parsedOwner
	}

	// Verify current non-guest membership for the daemon owner.
	member, err := h.Queries.GetMemberByUserAndWorkspace(r.Context(), db.GetMemberByUserAndWorkspaceParams{
		UserID:      ownerID,
		WorkspaceID: wsUUID,
	})
	if err != nil || projectaccess.IsGuestRole(member.Role) {
		writeProgramJSONError(w, http.StatusForbidden, "daemon_owner_access_revoked", "daemon owner lacks workspace membership")
		return programDaemonAuth{}, false
	}

	return programDaemonAuth{
		wsUUID:   wsUUID,
		wsID:     wsID,
		daemonID: daemonID,
		ownerID:  ownerID,
	}, true
}

// ── Daemon HTTP Handlers ────────────────────────────────────────────────────

// RegisterProgramDaemon handles POST /api/daemon/program-runs/register.
// Allows a Bash-capable CLI daemon (even with zero AI providers configured)
// to register its positive directory authorization and sharing scope.
func (h *Handler) RegisterProgramDaemon(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req RegisterProgramDaemonRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	authInfo, ok := h.resolveProgramDaemonCaller(w, r, req.WorkspaceID, req.DaemonID)
	if !ok {
		return
	}

	vis := strings.TrimSpace(req.Visibility)
	if vis == "" {
		vis = "private"
	}
	if vis != "private" && vis != "public" {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_visibility", "visibility must be private or public")
		return
	}

	sharedWith := make([]pgtype.UUID, 0, len(req.SharedWith))
	for _, rawID := range req.SharedWith {
		uid, ok := parseUUIDOrBadRequest(w, rawID, "shared_with")
		if !ok {
			return
		}
		if !slices.Contains(sharedWith, uid) {
			sharedWith = append(sharedWith, uid)
		}
	}

	authDirs := make([]string, 0, len(req.AuthorizedDirectories))
	for _, dir := range req.AuthorizedDirectories {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" || !filepath.IsAbs(trimmed) {
			writeProgramJSONError(w, http.StatusBadRequest, "invalid_authorized_directory", "authorized_directories must contain absolute paths")
			return
		}
		cleaned := filepath.Clean(trimmed)
		if !slices.Contains(authDirs, cleaned) {
			authDirs = append(authDirs, cleaned)
		}
	}

	ctx := r.Context()
	// Prevent hijacking a daemon_id owned by another user in agent_runtime.
	otherCount, err := h.Queries.CountDaemonOtherOwnerRuntimes(ctx, db.CountDaemonOtherOwnerRuntimesParams{
		WorkspaceID: authInfo.wsUUID,
		DaemonID:    pgtype.Text{String: authInfo.daemonID, Valid: true},
		OwnerID:     authInfo.ownerID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to verify daemon ownership")
		return
	}
	if otherCount > 0 {
		writeProgramJSONError(w, http.StatusForbidden, "daemon_owned_by_another_user", "daemon_id belongs to another user in this workspace")
		return
	}

	row, err := h.Queries.UpsertProgramDaemon(ctx, db.UpsertProgramDaemonParams{
		WorkspaceID:     authInfo.wsUUID,
		DaemonID:        authInfo.daemonID,
		OwnerID:         authInfo.ownerID,
		DeviceName:      strings.TrimSpace(req.DeviceName),
		BashSupported:   req.BashSupported,
		Visibility:      vis,
		SharedWith:      sharedWith,
		AuthorizedPaths: authDirs,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeProgramJSONError(w, http.StatusForbidden, "daemon_owned_by_another_user", "daemon_id belongs to another user in this workspace")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to register program daemon")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"workspace_id":           uuidToString(row.WorkspaceID),
		"daemon_id":              row.DaemonID,
		"owner_id":               uuidToString(row.OwnerID),
		"bash_supported":         row.BashSupported,
		"visibility":             row.Visibility,
		"authorized_directories": row.AuthorizedPaths,
	})
}

// ClaimProgramRun handles POST /api/daemon/program-runs/claim.
func (h *Handler) ClaimProgramRun(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req ClaimProgramRunRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	if !req.BashSupported {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(req.WorkspaceIDs) == 0 {
		writeProgramJSONError(w, http.StatusBadRequest, "workspace_ids_required", "at least one workspace_id is required")
		return
	}
	claimReqID := strings.TrimSpace(req.ClaimRequestID)
	if len(claimReqID) > 255 {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_claim_request_id", "claim_request_id must be <= 255 bytes")
		return
	}

	ctx := r.Context()
	// Recover expired started runs (never reclaim!) and overdue unstarted leases
	// using database time before claiming.
	if _, _, recErr := h.RecoverProgramRuns(ctx); recErr != nil {
		slog.Warn("program run recovery before claim failed", "error", recErr)
	}

	for _, rawWS := range req.WorkspaceIDs {
		authInfo, ok := h.resolveProgramDaemonCaller(w, r, rawWS, req.DaemonID)
		if !ok {
			return
		}

		claimResp, found, err := h.tryClaimProgramRunInWorkspace(ctx, authInfo, claimReqID)
		if err != nil {
			if writeProgramHTTPErr(w, err) {
				return
			}
			slog.Warn("claim program run failed", "workspace_id", authInfo.wsID, "daemon_id", authInfo.daemonID, "error", err)
			writeError(w, http.StatusInternalServerError, "failed to claim program run")
			return
		}
		if found {
			writeJSON(w, http.StatusOK, claimResp)
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) tryClaimProgramRunInWorkspace(ctx context.Context, authInfo programDaemonAuth, claimReqID string) (ClaimProgramRunResponse, bool, error) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return ClaimProgramRunResponse{}, false, err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	// One claim request may bind at most one Run across every workspace the
	// daemon polls, permanently persisted in program_claim_request so expiry,
	// recovery, reclaim, or handler restarts can never rebind the key to a
	// second Run.
	if claimReqID != "" {
		if err := qtx.LockProgramClaimRequest(ctx, db.LockProgramClaimRequestParams{
			DaemonID:       authInfo.daemonID,
			ClaimRequestID: claimReqID,
		}); err != nil {
			return ClaimProgramRunResponse{}, false, err
		}
		binding, err := qtx.GetProgramClaimRequest(ctx, db.GetProgramClaimRequestParams{
			DaemonID:       authInfo.daemonID,
			DaemonOwnerID:  authInfo.ownerID,
			ClaimRequestID: claimReqID,
		})
		if err == nil {
			if binding.WorkspaceID != authInfo.wsUUID {
				// Bound in another workspace of this daemon: never bind a second Run here.
				return ClaimProgramRunResponse{}, false, nil
			}
			pd, pdErr := qtx.GetProgramDaemon(ctx, db.GetProgramDaemonParams{
				WorkspaceID: authInfo.wsUUID,
				DaemonID:    authInfo.daemonID,
			})
			if pdErr != nil {
				if errors.Is(pdErr, pgx.ErrNoRows) {
					return ClaimProgramRunResponse{}, false, nil
				}
				return ClaimProgramRunResponse{}, false, pdErr
			}
			if !pd.BashSupported || pd.OwnerID != authInfo.ownerID {
				return ClaimProgramRunResponse{}, false, nil
			}
			// Lock order: issue (FOR KEY SHARE) BEFORE program_run (FOR UPDATE).
			if scope, sErr := qtx.GetProgramRunIssueScope(ctx, db.GetProgramRunIssueScopeParams{
				WorkspaceID: authInfo.wsUUID,
				ID:          binding.RunID,
			}); sErr == nil && scope.IssueID.Valid {
				_, _ = qtx.LockIssueForKeyShare(ctx, db.LockIssueForKeyShareParams{
					ID:          scope.IssueID,
					WorkspaceID: authInfo.wsUUID,
				})
			}
			locked, lockErr := qtx.GetProgramRunInWorkspaceForUpdate(ctx, db.GetProgramRunInWorkspaceForUpdateParams{
				WorkspaceID: authInfo.wsUUID,
				ID:          binding.RunID,
			})
			if lockErr != nil {
				if errors.Is(lockErr, pgx.ErrNoRows) {
					return ClaimProgramRunResponse{}, false, nil
				}
				return ClaimProgramRunResponse{}, false, lockErr
			}
			if locked.State != "claimed" || !locked.ClaimID.Valid || locked.ClaimID != binding.ClaimID ||
				locked.StartConsumedAt.Valid || locked.CancelRequestedAt.Valid || locked.LeaseExpired {
				// Expired/recovered, started, cancelled, settled, or reclaimed by a newer request:
				// never rebind this claim_request_id to another Run or resurrect the old grant.
				if err := tx.Commit(ctx); err != nil {
					return ClaimProgramRunResponse{}, false, err
				}
				return ClaimProgramRunResponse{}, false, nil
			}
			grant, granted, settled, prepErr := h.prepareAndFinalizeProgramGrant(ctx, qtx, lockedRowToProgramRun(locked), pd, binding.ClaimID, claimReqID, true, nil)
			if prepErr != nil {
				return ClaimProgramRunResponse{}, false, prepErr
			}
			if err := tx.Commit(ctx); err != nil {
				return ClaimProgramRunResponse{}, false, err
			}
			if settled && programRunNeedsAfterSettle(locked.IssueID, locked.SourceKind) {
				h.afterProgramRunSettled(ctx, authInfo.wsUUID, locked.ID)
			}
			if !granted {
				return ClaimProgramRunResponse{}, false, nil
			}
			return grant, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return ClaimProgramRunResponse{}, false, err
		}
	}

	pd, err := qtx.GetProgramDaemon(ctx, db.GetProgramDaemonParams{
		WorkspaceID: authInfo.wsUUID,
		DaemonID:    authInfo.daemonID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ClaimProgramRunResponse{}, false, nil
		}
		return ClaimProgramRunResponse{}, false, err
	}
	if !pd.BashSupported || pd.OwnerID != authInfo.ownerID {
		return ClaimProgramRunResponse{}, false, nil
	}

	// Walk eligible claimable candidates in strict (created_at, id) keyset order
	// with a bounded per-call page budget and a persistent ring-scan cursor on
	// program_daemon. Daemon-level principal eligibility is pre-filtered in SQL
	// (while still re-verifying full authorization in Go before every grant), and
	// any non-sharing temporary denials advance the persistent cursor across polls
	// so no prefix is re-scanned and later authorized Runs are always reachable.
	type candidateKey struct {
		id        pgtype.UUID
		createdAt pgtype.Timestamptz
		issueID   pgtype.UUID
	}
	daemonIsPublic := pd.Visibility == "public"
	allowedPrincipals := programDaemonAllowedPrincipals(pd)
	fetchKeyPage := func(after bool, afterCreatedAt pgtype.Timestamptz, afterID pgtype.UUID) ([]candidateKey, error) {
		if !after {
			rows, err := qtx.ListClaimableProgramRunKeysFirstPage(ctx, db.ListClaimableProgramRunKeysFirstPageParams{
				WorkspaceID:         authInfo.wsUUID,
				DaemonID:            authInfo.daemonID,
				DaemonIsPublic:      daemonIsPublic,
				DaemonOwnerID:       pd.OwnerID,
				AllowedPrincipalIds: allowedPrincipals,
			})
			if err != nil {
				return nil, err
			}
			keys := make([]candidateKey, len(rows))
			for i, r := range rows {
				keys[i] = candidateKey{id: r.ID, createdAt: r.CreatedAt, issueID: r.IssueID}
			}
			return keys, nil
		}
		rows, err := qtx.ListClaimableProgramRunKeysAfter(ctx, db.ListClaimableProgramRunKeysAfterParams{
			WorkspaceID:         authInfo.wsUUID,
			DaemonID:            authInfo.daemonID,
			DaemonIsPublic:      daemonIsPublic,
			DaemonOwnerID:       pd.OwnerID,
			AllowedPrincipalIds: allowedPrincipals,
			AfterCreatedAt:      afterCreatedAt,
			AfterID:             afterID,
		})
		if err != nil {
			return nil, err
		}
		keys := make([]candidateKey, len(rows))
		for i, r := range rows {
			keys[i] = candidateKey{id: r.ID, createdAt: r.CreatedAt, issueID: r.IssueID}
		}
		return keys, nil
	}

	start := candidateKey{id: pd.ClaimScanCursorID, createdAt: pd.ClaimScanCursorCreatedAt}
	cursor := start
	scanCache := newProgramClaimScanCache()
	skippedAny := false
	settledIssueRunIDs := make([]pgtype.UUID, 0)
	tryCandidate := func(k candidateKey) (ClaimProgramRunResponse, bool, error) {
		// Lock order: issue (FOR KEY SHARE) BEFORE program_run (FOR UPDATE SKIP LOCKED).
		if k.issueID.Valid {
			_, _ = qtx.LockIssueForKeyShare(ctx, db.LockIssueForKeyShareParams{
				ID:          k.issueID,
				WorkspaceID: authInfo.wsUUID,
			})
		}
		run, lockErr := qtx.LockClaimableProgramRunForUpdateSkipLocked(ctx, db.LockClaimableProgramRunForUpdateSkipLockedParams{
			WorkspaceID: authInfo.wsUUID,
			ID:          k.id,
			DaemonID:    authInfo.daemonID,
		})
		if lockErr != nil {
			if errors.Is(lockErr, pgx.ErrNoRows) {
				return ClaimProgramRunResponse{}, false, nil
			}
			return ClaimProgramRunResponse{}, false, lockErr
		}
		newClaimID := dbid.NewV7()
		grant, granted, settled, prepErr := h.prepareAndFinalizeProgramGrant(ctx, qtx, run, pd, newClaimID, claimReqID, false, scanCache)
		if prepErr != nil {
			return ClaimProgramRunResponse{}, false, prepErr
		}
		if granted {
			if claimReqID != "" {
				if _, err := qtx.InsertProgramClaimRequest(ctx, db.InsertProgramClaimRequestParams{
					DaemonID:       authInfo.daemonID,
					DaemonOwnerID:  authInfo.ownerID,
					ClaimRequestID: claimReqID,
					WorkspaceID:    authInfo.wsUUID,
					RunID:          run.ID,
					ClaimID:        newClaimID,
				}); err != nil {
					return ClaimProgramRunResponse{}, false, err
				}
			}
			return grant, true, nil
		}
		if settled && programRunNeedsAfterSettle(run.IssueID, run.SourceKind) {
			settledIssueRunIDs = append(settledIssueRunIDs, run.ID)
		}
		if !settled {
			skippedAny = true
		}
		return ClaimProgramRunResponse{}, false, nil
	}

	// A zero cursor means the next page starts at the head. Record that
	// transition immediately on a short or empty page, even on the last
	// iteration. After wrapping, stop at the original cursor.
	var grant ClaimProgramRunResponse
	var granted, wrapped bool
scan:
	for range maxProgramClaimCandidatePagesPerCall {
		if err := ctx.Err(); err != nil {
			return ClaimProgramRunResponse{}, false, err
		}
		keys, err := fetchKeyPage(cursor.id.Valid, cursor.createdAt, cursor.id)
		if err != nil {
			return ClaimProgramRunResponse{}, false, err
		}
		for _, key := range keys {
			if wrapped && programRunKeyAfter(key.createdAt.Time, key.id, start.createdAt.Time, start.id) {
				cursor = candidateKey{}
				break scan
			}
			grant, granted, err = tryCandidate(key)
			if err != nil {
				return ClaimProgramRunResponse{}, false, err
			}
			cursor = key
			if granted {
				if !skippedAny && !start.id.Valid {
					cursor = candidateKey{}
				}
				break scan
			}
			if wrapped && key.id == start.id {
				cursor = candidateKey{}
				break scan
			}
		}
		if len(keys) < programClaimCandidatePageSize {
			cursor = candidateKey{}
			if wrapped || !start.id.Valid {
				break
			}
			wrapped = true
		}
	}
	if cursor.id != start.id {
		if err := qtx.UpdateProgramDaemonClaimScanCursor(ctx, db.UpdateProgramDaemonClaimScanCursorParams{
			WorkspaceID: pd.WorkspaceID, DaemonID: pd.DaemonID,
			ClaimScanCursorCreatedAt: cursor.createdAt, ClaimScanCursorID: cursor.id,
		}); err != nil {
			return ClaimProgramRunResponse{}, false, err
		}
	}
	if !daemonIsPublic {
		if err := checkUnsharedProgramResources(ctx, qtx, pd, allowedPrincipals, scanCache); err != nil {
			return ClaimProgramRunResponse{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ClaimProgramRunResponse{}, false, err
	}
	for _, rid := range settledIssueRunIDs {
		h.afterProgramRunSettled(ctx, authInfo.wsUUID, rid)
	}
	return grant, granted, nil
}

// The grant query skips unshared Runs. Inspect one independent page even
// when a grant was found, so a revoked principal cannot hide a broken target.
// This path can only settle a Run, never issue a lease or load its script.
func checkUnsharedProgramResources(ctx context.Context, qtx *db.Queries, pd db.ProgramDaemon, allowed []pgtype.UUID, cache *programClaimScanCache) error {
	page, err := qtx.ListProgramRunResourceScanPage(ctx, db.ListProgramRunResourceScanPageParams{
		WorkspaceID: pd.WorkspaceID, DaemonID: pd.DaemonID, AllowedPrincipalIds: allowed,
		AfterCreatedAt: pd.ResourceScanCursorCreatedAt, AfterID: pd.ResourceScanCursorID,
		PageSize: programClaimCandidatePageSize,
	})
	if err != nil {
		return err
	}
	for _, key := range page {
		if !key.SharingRevoked.Bool {
			continue
		}
		run, err := qtx.LockClaimableProgramRunForUpdateSkipLocked(ctx, db.LockClaimableProgramRunForUpdateSkipLockedParams{
			WorkspaceID: pd.WorkspaceID, DaemonID: pd.DaemonID, ID: key.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, _, err := checkProgramRunResource(ctx, qtx, run, cache); err != nil {
			return err
		}
	}
	next := db.UpdateProgramDaemonResourceScanCursorParams{WorkspaceID: pd.WorkspaceID, DaemonID: pd.DaemonID}
	if len(page) == programClaimCandidatePageSize {
		last := page[len(page)-1]
		next.ResourceScanCursorCreatedAt, next.ResourceScanCursorID = last.CreatedAt, last.ID
	}
	if next.ResourceScanCursorID == pd.ResourceScanCursorID {
		return nil
	}
	return qtx.UpdateProgramDaemonResourceScanCursor(ctx, next)
}

// checkProgramRunIssueScope re-verifies Issue existence, original project
// binding, and (for assignment Runs) active assignment generation under lock.
// A workflow Run must also still belong to a current entry whose step the
// issue still sits on. Mention Runs have AssignmentGeneration unset and stay
// independent of owner changes. Returns (terminalState, reason, fenced, err).
func checkProgramRunIssueScope(ctx context.Context, qtx *db.Queries, run db.ProgramRun, checkAssignmentGeneration bool) (string, string, bool, error) {
	if !run.IssueID.Valid {
		return "", "", false, nil
	}
	iss, err := qtx.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID:          run.IssueID,
		WorkspaceID: run.WorkspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "cancelled", "issue_deleted", true, nil
		}
		return "", "", false, err
	}
	if !iss.ProjectID.Valid || iss.ProjectID != run.ProjectID {
		return "failed", "issue_project_changed", true, nil
	}
	if checkAssignmentGeneration && run.AssignmentGeneration.Valid {
		if !iss.AssigneeType.Valid || iss.AssigneeType.String != "program" ||
			!iss.AssigneeID.Valid || iss.AssigneeID != run.ProgramID ||
			!iss.ProgramAssignmentGeneration.Valid || iss.ProgramAssignmentGeneration != run.AssignmentGeneration {
			return "cancelled", "assignment_superseded", true, nil
		}
	}
	// Pre-start only: a workflow Run whose entry is no longer current must not
	// start. A report that arrives later still settles against its own entry;
	// the drain is what refuses to move an issue that has left the step.
	if checkAssignmentGeneration && run.SourceKind == "workflow" {
		entry, err := qtx.GetProgramWorkflowEntryByRun(ctx, db.GetProgramWorkflowEntryByRunParams{
			WorkspaceID: run.WorkspaceID,
			RunID:       run.ID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", "", false, err
		}
		if errors.Is(err, pgx.ErrNoRows) || entry.State != programEntryStateCurrent || entry.StatusKey != iss.Status {
			return "cancelled", "step_left", true, nil
		}
	}
	return "", "", false, nil
}

// settleUndeliverableProgramRun terminates a queued Run that can never be
// delivered against the current server state, with a safe reason and a null
// exitcode, so it cannot block later queued work.
func settleUndeliverableProgramRun(ctx context.Context, qtx *db.Queries, run db.ProgramRun, reason string) error {
	_, err := qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
		WorkspaceID:  run.WorkspaceID,
		ID:           run.ID,
		State:        "failed",
		ResultReason: programsecret.SanitizeReason(reason),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

// permanentProgramGrantDenial reports whether an execution recheck failure is a
// terminal condition for this Run. Authorization that depends on membership,
// project visibility or daemon registration can be restored and stays queued;
// a missing or structurally changed target never becomes deliverable again.
func permanentProgramGrantDenial(err error) (string, bool) {
	var pe *programHTTPError
	if !errors.As(err, &pe) {
		return "", false
	}
	switch pe.code {
	case "not_found", "invalid_project_resource", "unsupported_execution_mode", "ambiguous_identity":
		return pe.code, true
	default:
		return "", false
	}
}

// checkProgramRunResource compares the locked Run with its original binding
// before any recoverable authorization denial. A permanent mismatch settles it.
func checkProgramRunResource(ctx context.Context, qtx *db.Queries, run db.ProgramRun, cache *programClaimScanCache) (db.ProjectResource, bool, error) {
	var entry projectResourceLookupCacheEntry
	var cached bool
	if cache != nil {
		entry, cached = cache.resources[run.ProjectResourceID]
	}
	if !cached {
		pr, err := qtx.GetProjectResourceInWorkspace(ctx, db.GetProjectResourceInWorkspaceParams{
			ID: run.ProjectResourceID, WorkspaceID: run.WorkspaceID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return db.ProjectResource{}, false, err
		}
		entry = projectResourceLookupCacheEntry{pr: pr, exists: err == nil}
		if cache != nil {
			cache.resources[run.ProjectResourceID] = entry
		}
	}
	pr := entry.pr
	reason := "resource_changed"
	if !entry.exists {
		reason = "resource_unavailable"
	} else if pr.WorkspaceID == run.WorkspaceID && pr.ProjectID == run.ProjectID {
		dir, err := parseProgramLocalDirResource(pr)
		if err == nil && dir.Fingerprint == run.ResourceFingerprint && dir.DaemonID == run.DaemonID {
			return pr, false, nil
		}
		if code, permanent := permanentProgramGrantDenial(err); permanent {
			reason = code
		}
	}
	return db.ProjectResource{}, true, settleUndeliverableProgramRun(ctx, qtx, run, reason)
}

func (h *Handler) prepareAndFinalizeProgramGrant(
	ctx context.Context,
	qtx *db.Queries,
	run db.ProgramRun,
	pd db.ProgramDaemon,
	claimID pgtype.UUID,
	claimReqID string,
	isReplay bool,
	scanCache *programClaimScanCache,
) (ClaimProgramRunResponse, bool, bool, error) {
	if run.DaemonOwnerID != pd.OwnerID {
		if err := settleUndeliverableProgramRun(ctx, qtx, run, "daemon_binding_changed"); err != nil {
			return ClaimProgramRunResponse{}, false, false, err
		}
		return ClaimProgramRunResponse{}, false, true, nil
	}
	// Recheck Program exists and is enabled.
	var prog db.Program
	var progExists bool
	if scanCache != nil {
		if cached, ok := scanCache.programs[run.ProgramID]; ok {
			prog, progExists = cached.prog, cached.exists
		} else {
			p, err := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
				WorkspaceID: run.WorkspaceID,
				ID:          run.ProgramID,
			})
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					return ClaimProgramRunResponse{}, false, false, err
				}
				scanCache.programs[run.ProgramID] = programLookupCacheEntry{exists: false}
			} else {
				prog, progExists = p, true
				scanCache.programs[run.ProgramID] = programLookupCacheEntry{prog: p, exists: true}
			}
		}
	} else {
		p, err := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
			WorkspaceID: run.WorkspaceID,
			ID:          run.ProgramID,
		})
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return ClaimProgramRunResponse{}, false, false, err
			}
		} else {
			prog, progExists = p, true
		}
	}
	if !progExists {
		if err := settleUndeliverableProgramRun(ctx, qtx, run, "program_unavailable"); err != nil {
			return ClaimProgramRunResponse{}, false, false, err
		}
		return ClaimProgramRunResponse{}, false, true, nil
	}
	if prog.DisabledAt.Valid {
		// Fence queued/unstarted work for disabled program.
		_, _ = qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  run.WorkspaceID,
			ID:           run.ID,
			State:        "cancelled",
			ResultReason: "program_disabled",
		})
		return ClaimProgramRunResponse{}, false, true, nil
	}

	// Recheck Issue scope and active assignment generation before granting a claim.
	if termState, reason, fenced, scopeErr := checkProgramRunIssueScope(ctx, qtx, run, true); scopeErr != nil {
		return ClaimProgramRunResponse{}, false, false, scopeErr
	} else if fenced {
		_, _ = qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  run.WorkspaceID,
			ID:           run.ID,
			State:        termState,
			ResultReason: reason,
		})
		if reason == "issue_deleted" {
			_, _ = qtx.MarkProgramRunResultSkipped(ctx, db.MarkProgramRunResultSkippedParams{
				WorkspaceID: run.WorkspaceID,
				ID:          run.ID,
			})
		}
		return ClaimProgramRunResponse{}, false, true, nil
	}

	pr, settled, err := checkProgramRunResource(ctx, qtx, run, scanCache)
	if err != nil || settled {
		return ClaimProgramRunResponse{}, false, settled, err
	}
	var authCacheKey string
	if scanCache != nil {
		authCacheKey = programAuthDenialCacheKey(run.ProjectID, run.ProjectResourceID, run.InitiatingPrincipalIds)
		if scanCache.tempAuthDenied[authCacheKey] {
			return ClaimProgramRunResponse{}, false, false, nil
		}
	}
	_, currentPD, authErr := verifyPrincipalsProgramExecution(ctx, qtx, run.WorkspaceID, run.ProjectID, pr, run.InitiatingPrincipalIds, false)
	if authErr != nil {
		var pe *programHTTPError
		if !errors.As(authErr, &pe) {
			return ClaimProgramRunResponse{}, false, false, authErr
		}
		if reason, permanent := permanentProgramGrantDenial(authErr); permanent {
			if err := settleUndeliverableProgramRun(ctx, qtx, run, reason); err != nil {
				return ClaimProgramRunResponse{}, false, false, err
			}
			return ClaimProgramRunResponse{}, false, true, nil
		}
		if scanCache != nil {
			scanCache.tempAuthDenied[authCacheKey] = true
		}
		return ClaimProgramRunResponse{}, false, false, nil
	}
	if currentPD.OwnerID != run.DaemonOwnerID {
		if err := settleUndeliverableProgramRun(ctx, qtx, run, "daemon_binding_changed"); err != nil {
			return ClaimProgramRunResponse{}, false, false, err
		}
		return ClaimProgramRunResponse{}, false, true, nil
	}

	// Load and decrypt exact pinned script version; never substitute another version.
	ver, err := qtx.GetProgramVersion(ctx, db.GetProgramVersionParams{
		WorkspaceID: run.WorkspaceID,
		ProgramID:   run.ProgramID,
		Version:     run.ProgramVersion,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := settleUndeliverableProgramRun(ctx, qtx, run, "program_version_unavailable"); err != nil {
				return ClaimProgramRunResponse{}, false, false, err
			}
			return ClaimProgramRunResponse{}, false, true, nil
		}
		return ClaimProgramRunResponse{}, false, false, nil
	}
	plain, err := h.ProgramSecrets.Open(run.WorkspaceID, run.ProgramID, ver.Version, ver.SourceSealed)
	if err != nil {
		if errors.Is(err, datakey.ErrMalformed) || errors.Is(err, datakey.ErrDecrypt) {
			// The stored version can never decrypt to its pinned digest.
			if err := settleUndeliverableProgramRun(ctx, qtx, run, "program_integrity_error"); err != nil {
				return ClaimProgramRunResponse{}, false, false, err
			}
			return ClaimProgramRunResponse{}, false, true, nil
		}
		// A missing or not-yet-loaded key is a temporary server condition; keep the Run queued.
		return ClaimProgramRunResponse{}, false, false, nil
	}
	if sha, vErr := programsecret.ValidateScript(string(plain)); vErr != nil || sha != run.SourceSha256 || sha != ver.SourceSha256 {
		if err := settleUndeliverableProgramRun(ctx, qtx, run, "program_integrity_error"); err != nil {
			return ClaimProgramRunResponse{}, false, false, err
		}
		return ClaimProgramRunResponse{}, false, true, nil
	}

	leaseToken, leaseHash, err := newProgramLeaseToken()
	if err != nil {
		return ClaimProgramRunResponse{}, false, false, err
	}

	var claimReqParam pgtype.Text
	if claimReqID != "" {
		claimReqParam = pgtype.Text{String: claimReqID, Valid: true}
	}

	var claimed db.ProgramRun
	if isReplay {
		// Refresh lease token hash on the exact same unstarted claim grant using DB time.
		c, err := qtx.RefreshUnstartedProgramRunClaimLease(ctx, db.RefreshUnstartedProgramRunClaimLeaseParams{
			WorkspaceID:    run.WorkspaceID,
			ID:             run.ID,
			ClaimID:        claimID,
			LeaseTokenHash: pgtype.Text{String: leaseHash, Valid: true},
			LeaseSeconds:   h.programLeaseSeconds(),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ClaimProgramRunResponse{}, false, false, nil
			}
			return ClaimProgramRunResponse{}, false, false, err
		}
		claimed = c
	} else {
		c, err := qtx.ClaimProgramRun(ctx, db.ClaimProgramRunParams{
			WorkspaceID:    run.WorkspaceID,
			ID:             run.ID,
			ClaimID:        claimID,
			ClaimRequestID: claimReqParam,
			LeaseTokenHash: pgtype.Text{String: leaseHash, Valid: true},
			LeaseSeconds:   h.programLeaseSeconds(),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ClaimProgramRunResponse{}, false, false, nil
			}
			return ClaimProgramRunResponse{}, false, false, err
		}
		claimed = c
	}

	return ClaimProgramRunResponse{
		RunID:               uuidToString(run.ID),
		WorkspaceID:         uuidToString(run.WorkspaceID),
		ProgramID:           uuidToString(run.ProgramID),
		ProgramVersion:      run.ProgramVersion,
		SourceSHA256:        run.SourceSha256,
		ProjectID:           uuidToString(run.ProjectID),
		ProjectResourceID:   uuidToString(run.ProjectResourceID),
		ResourceType:        pr.ResourceType,
		ResourceRef:         string(pr.ResourceRef),
		ResourceFingerprint: run.ResourceFingerprint,
		DaemonID:            run.DaemonID,
		ClaimID:             uuidToString(claimed.ClaimID),
		LeaseToken:          leaseToken,
		LeaseExpiresAt:      claimed.LeaseExpiresAt.Time.UTC().Format(time.RFC3339Nano),
		Script:              string(plain),
	}, true, false, nil
}

// StartProgramRun handles POST /api/daemon/program-runs/{id}/start.
// Atomically consumes the lease's one-time start permission before Bash spawns.
func (h *Handler) StartProgramRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "run_id")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req StartProgramRunRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	authInfo, ok := h.resolveProgramDaemonCaller(w, r, req.WorkspaceID, req.DaemonID)
	if !ok {
		return
	}
	claimID, ok := parseUUIDOrBadRequest(w, req.ClaimID, "claim_id")
	if !ok {
		return
	}
	leaseToken := strings.TrimSpace(req.LeaseToken)
	if leaseToken == "" {
		writeProgramJSONError(w, http.StatusBadRequest, "lease_token_required", "lease_token is required")
		return
	}
	leaseHash := programsecret.HashToken(leaseToken)

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	// Lock order: issue (FOR KEY SHARE) BEFORE program_run (FOR UPDATE) so
	// concurrent Issue reassignment/deletion and Run start can never deadlock.
	if scope, sErr := qtx.GetProgramRunIssueScope(ctx, db.GetProgramRunIssueScopeParams{
		WorkspaceID: authInfo.wsUUID,
		ID:          runID,
	}); sErr == nil && scope.IssueID.Valid {
		_, _ = qtx.LockIssueForKeyShare(ctx, db.LockIssueForKeyShareParams{
			ID:          scope.IssueID,
			WorkspaceID: authInfo.wsUUID,
		})
	}

	locked, err := qtx.GetProgramRunInWorkspaceForUpdate(ctx, db.GetProgramRunInWorkspaceForUpdateParams{
		WorkspaceID: authInfo.wsUUID,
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

	if locked.DaemonID != authInfo.daemonID || locked.DaemonOwnerID != authInfo.ownerID {
		writeProgramJSONError(w, http.StatusForbidden, "daemon_mismatch", "daemon is not bound to this run")
		return
	}
	if !locked.ClaimID.Valid || locked.ClaimID != claimID || !locked.LeaseTokenHash.Valid ||
		subtle.ConstantTimeCompare([]byte(locked.LeaseTokenHash.String), []byte(leaseHash)) != 1 {
		writeProgramJSONError(w, http.StatusForbidden, "invalid_lease", "claim_id or lease_token is invalid")
		return
	}
	if locked.StartConsumedAt.Valid {
		writeProgramJSONError(w, http.StatusConflict, "start_already_consumed", "start permission was already consumed for this run")
		return
	}
	if locked.State != "claimed" || locked.CancelRequestedAt.Valid {
		writeProgramJSONError(w, http.StatusConflict, "run_not_startable", "run is no longer startable")
		return
	}
	if locked.LeaseExpired {
		writeProgramJSONError(w, http.StatusConflict, "lease_expired", "claim lease has expired")
		return
	}

	// Recheck enabled Program, pinned version integrity, resource identity, and authority.
	prog, err := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: authInfo.wsUUID,
		ID:          locked.ProgramID,
	})
	if err != nil || prog.DisabledAt.Valid {
		_, _ = qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  authInfo.wsUUID,
			ID:           locked.ID,
			State:        "cancelled",
			ResultReason: "program_disabled",
		})
		_ = markProgramWorkflowEntryPendingInTx(ctx, qtx, authInfo.wsUUID, locked.ID)
		_ = tx.Commit(ctx)
		if programRunNeedsAfterSettle(locked.IssueID, locked.SourceKind) {
			h.afterProgramRunSettled(ctx, authInfo.wsUUID, locked.ID)
		}
		writeProgramJSONError(w, http.StatusConflict, "program_disabled", "program was disabled before start")
		return
	}
	if termState, reason, fenced, scopeErr := checkProgramRunIssueScope(ctx, qtx, lockedRowToProgramRun(locked), true); scopeErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to verify issue scope")
		return
	} else if fenced {
		_, _ = qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  authInfo.wsUUID,
			ID:           locked.ID,
			State:        termState,
			ResultReason: reason,
		})
		if reason == "issue_deleted" {
			_, _ = qtx.MarkProgramRunResultSkipped(ctx, db.MarkProgramRunResultSkippedParams{
				WorkspaceID: authInfo.wsUUID,
				ID:          locked.ID,
			})
		}
		_ = markProgramWorkflowEntryPendingInTx(ctx, qtx, authInfo.wsUUID, locked.ID)
		_ = tx.Commit(ctx)
		if programRunNeedsAfterSettle(locked.IssueID, locked.SourceKind) && reason != "issue_deleted" {
			h.afterProgramRunSettled(ctx, authInfo.wsUUID, locked.ID)
		}
		writeProgramJSONError(w, http.StatusConflict, reason, "issue scope or assignment changed before start")
		return
	}
	pr, err := qtx.GetProjectResourceInWorkspace(ctx, db.GetProjectResourceInWorkspaceParams{
		ID:          locked.ProjectResourceID,
		WorkspaceID: authInfo.wsUUID,
	})
	if err != nil {
		writeProgramJSONError(w, http.StatusConflict, "resource_changed", "project resource no longer exists")
		return
	}
	parsedDir, _, authErr := verifyPrincipalsProgramExecution(ctx, qtx, authInfo.wsUUID, locked.ProjectID, pr, locked.InitiatingPrincipalIds, false)
	if authErr != nil {
		if writeProgramHTTPErr(w, authErr) {
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to re-authorize start")
		return
	}
	if parsedDir.Fingerprint != locked.ResourceFingerprint {
		writeProgramJSONError(w, http.StatusConflict, "resource_changed", "project resource configuration changed after admission")
		return
	}
	ver, err := qtx.GetProgramVersion(ctx, db.GetProgramVersionParams{
		WorkspaceID: authInfo.wsUUID,
		ProgramID:   locked.ProgramID,
		Version:     locked.ProgramVersion,
	})
	if err != nil {
		writeProgramJSONError(w, http.StatusConflict, "program_version_unavailable", "pinned program version is unavailable")
		return
	}
	plain, err := h.ProgramSecrets.Open(authInfo.wsUUID, locked.ProgramID, ver.Version, ver.SourceSealed)
	if err != nil {
		writeProgramJSONError(w, http.StatusServiceUnavailable, "program_encryption_unavailable", "pinned script version cannot be decrypted")
		return
	}
	if sha, vErr := programsecret.ValidateScript(string(plain)); vErr != nil || sha != locked.SourceSha256 {
		writeProgramJSONError(w, http.StatusConflict, "program_integrity_error", "pinned script version failed integrity check")
		return
	}

	started, err := qtx.StartProgramRun(ctx, db.StartProgramRunParams{
		WorkspaceID:    authInfo.wsUUID,
		ID:             locked.ID,
		DaemonID:       authInfo.daemonID,
		ClaimID:        claimID,
		LeaseTokenHash: pgtype.Text{String: leaseHash, Valid: true},
		LeaseSeconds:   h.programLeaseSeconds(),
		TimeoutSeconds: h.programTimeoutSeconds(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeProgramJSONError(w, http.StatusConflict, "run_not_startable", "start permission could not be consumed")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to start program run")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit start")
		return
	}

	writeJSON(w, http.StatusOK, StartProgramRunResponse{
		RunID:               uuidToString(started.ID),
		State:               started.State,
		StartedAt:           started.StartedAt.Time.UTC().Format(time.RFC3339Nano),
		LeaseExpiresAt:      started.LeaseExpiresAt.Time.UTC().Format(time.RFC3339Nano),
		ExecutionDeadlineAt: started.ExecutionDeadlineAt.Time.UTC().Format(time.RFC3339Nano),
	})
}

// HeartbeatProgramRun handles POST /api/daemon/program-runs/{id}/heartbeat.
// Renews lease within execution_deadline_at and reports cancellation, disablement,
// or lost authority so the daemon stops the process tree immediately.
func (h *Handler) HeartbeatProgramRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "run_id")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req HeartbeatProgramRunRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}
	authInfo, ok := h.resolveProgramDaemonCaller(w, r, req.WorkspaceID, req.DaemonID)
	if !ok {
		return
	}
	claimID, ok := parseUUIDOrBadRequest(w, req.ClaimID, "claim_id")
	if !ok {
		return
	}
	leaseHash := programsecret.HashToken(strings.TrimSpace(req.LeaseToken))

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	// Lock order: issue (FOR KEY SHARE) BEFORE program_run (FOR UPDATE).
	if scope, sErr := qtx.GetProgramRunIssueScope(ctx, db.GetProgramRunIssueScopeParams{
		WorkspaceID: authInfo.wsUUID,
		ID:          runID,
	}); sErr == nil && scope.IssueID.Valid {
		_, _ = qtx.LockIssueForKeyShare(ctx, db.LockIssueForKeyShareParams{
			ID:          scope.IssueID,
			WorkspaceID: authInfo.wsUUID,
		})
	}

	locked, err := qtx.GetProgramRunInWorkspaceForUpdate(ctx, db.GetProgramRunInWorkspaceForUpdateParams{
		WorkspaceID: authInfo.wsUUID,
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
	if locked.DaemonID != authInfo.daemonID || locked.DaemonOwnerID != authInfo.ownerID ||
		!locked.ClaimID.Valid || locked.ClaimID != claimID || !locked.LeaseTokenHash.Valid ||
		subtle.ConstantTimeCompare([]byte(locked.LeaseTokenHash.String), []byte(leaseHash)) != 1 {
		writeProgramJSONError(w, http.StatusForbidden, "invalid_lease", "invalid lease")
		return
	}

	stopResp := func(cancelled bool, reason string) {
		_ = tx.Commit(ctx)
		writeJSON(w, http.StatusOK, HeartbeatProgramRunResponse{
			RunID:     uuidToString(locked.ID),
			Active:    false,
			Cancelled: cancelled,
			Reason:    reason,
		})
	}

	if locked.State != "running" {
		stopResp(locked.State == "cancelled", locked.ResultReason)
		return
	}
	if locked.CancelRequestedAt.Valid {
		stopResp(true, "cancelled")
		return
	}
	if locked.ExecutionExpired || locked.LeaseExpired {
		reason := "execution_lease_expired"
		if locked.ExecutionExpired {
			reason = "execution_deadline_exceeded"
		}
		_, _ = qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  authInfo.wsUUID,
			ID:           locked.ID,
			State:        "expired",
			ResultReason: reason,
		})
		_ = markProgramWorkflowEntryPendingInTx(ctx, qtx, authInfo.wsUUID, locked.ID)
		_ = tx.Commit(ctx)
		if programRunNeedsAfterSettle(locked.IssueID, locked.SourceKind) {
			h.afterProgramRunSettled(ctx, authInfo.wsUUID, locked.ID)
		}
		writeJSON(w, http.StatusOK, HeartbeatProgramRunResponse{
			RunID:     uuidToString(locked.ID),
			Active:    false,
			Cancelled: true,
			Reason:    reason,
		})
		return
	}

	// Recheck Issue scope & active assignment generation mid-run.
	if _, reason, fenced, scopeErr := checkProgramRunIssueScope(ctx, qtx, lockedRowToProgramRun(locked), true); scopeErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to check issue scope")
		return
	} else if fenced {
		stopResp(true, reason)
		return
	}

	// Check disablement or lost authority mid-run.
	prog, pErr := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: authInfo.wsUUID,
		ID:          locked.ProgramID,
	})
	if pErr != nil || prog.DisabledAt.Valid {
		stopResp(true, "program_disabled")
		return
	}
	pr, rErr := qtx.GetProjectResourceInWorkspace(ctx, db.GetProjectResourceInWorkspaceParams{
		ID:          locked.ProjectResourceID,
		WorkspaceID: authInfo.wsUUID,
	})
	if rErr != nil {
		stopResp(true, "resource_changed")
		return
	}
	if parsedDir, _, authErr := verifyPrincipalsProgramExecution(ctx, qtx, authInfo.wsUUID, locked.ProjectID, pr, locked.InitiatingPrincipalIds, false); authErr != nil || parsedDir.Fingerprint != locked.ResourceFingerprint {
		stopResp(true, "authority_revoked")
		return
	}

	renewed, err := qtx.RenewProgramRunLease(ctx, db.RenewProgramRunLeaseParams{
		WorkspaceID:    authInfo.wsUUID,
		ID:             locked.ID,
		DaemonID:       authInfo.daemonID,
		ClaimID:        claimID,
		LeaseTokenHash: pgtype.Text{String: leaseHash, Valid: true},
		LeaseSeconds:   h.programLeaseSeconds(),
	})
	if err != nil {
		stopResp(true, "lease_expired")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit heartbeat")
		return
	}

	writeJSON(w, http.StatusOK, HeartbeatProgramRunResponse{
		RunID:               uuidToString(renewed.ID),
		Active:              true,
		Cancelled:           false,
		LeaseExpiresAt:      timestampToPtr(renewed.LeaseExpiresAt),
		ExecutionDeadlineAt: timestampToPtr(renewed.ExecutionDeadlineAt),
	})
}

// SubmitProgramRunResult handles POST /api/daemon/program-runs/{id}/result.
// Independently redacts & bounds streams, derives terminal state strictly from
// actual process exit semantics, and enforces single immutable settlement.
func (h *Handler) SubmitProgramRunResult(w http.ResponseWriter, r *http.Request) {
	runID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "run_id")
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, programsecret.MaxResultBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProgramJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "result payload exceeds 256 KiB limit")
			return
		}
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read result body")
		return
	}
	var req SubmitProgramRunResultRequest
	if err := decodeStrictProgramJSON(body, &req); err != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "malformed_result", "invalid result payload: "+err.Error())
		return
	}
	authInfo, ok := h.resolveProgramDaemonCaller(w, r, req.WorkspaceID, req.DaemonID)
	if !ok {
		return
	}
	claimID, ok := parseUUIDOrBadRequest(w, req.ClaimID, "claim_id")
	if !ok {
		return
	}
	leaseToken := strings.TrimSpace(req.LeaseToken)
	if leaseToken == "" {
		writeProgramJSONError(w, http.StatusBadRequest, "lease_token_required", "lease_token is required")
		return
	}
	if req.TerminatedNormally && req.ExitCode == nil {
		writeProgramJSONError(w, http.StatusBadRequest, "malformed_result", "terminated_normally requires an integer exitcode")
		return
	}
	if !req.TerminatedNormally && req.ExitCode != nil {
		writeProgramJSONError(w, http.StatusBadRequest, "malformed_result", "abnormal termination must report null exitcode")
		return
	}
	// A normal Bash exit is 0..255; anything else is a fabricated or corrupted
	// report and must be rejected before it can overflow the stored int32.
	if req.ExitCode != nil && (*req.ExitCode < 0 || *req.ExitCode > maxProgramExitCode) {
		writeProgramJSONError(w, http.StatusBadRequest, "invalid_exitcode", "exitcode must be between 0 and 255")
		return
	}

	// Independently redact and bound streams on the server before persistence.
	stdout, serverOutTrunc := programsecret.RedactAndBoundStream(req.Stdout, programsecret.MaxStreamBytes)
	stderr, serverErrTrunc := programsecret.RedactAndBoundStream(req.Stderr, programsecret.MaxStreamBytes)
	stdoutTruncated := req.StdoutTruncated || serverOutTrunc
	stderrTruncated := req.StderrTruncated || serverErrTrunc
	abnormalReason := programsecret.SanitizeReason(req.AbnormalReason)

	leaseHash := programsecret.HashToken(leaseToken)
	resultDigest := programsecret.ResultDigest(
		stdout, stderr, req.ExitCode, stdoutTruncated, stderrTruncated, req.TerminatedNormally, abnormalReason,
	)

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin transaction")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)

	// Lock order: issue (FOR KEY SHARE) BEFORE program_run (FOR UPDATE).
	if scope, sErr := qtx.GetProgramRunIssueScope(ctx, db.GetProgramRunIssueScopeParams{
		WorkspaceID: authInfo.wsUUID,
		ID:          runID,
	}); sErr == nil && scope.IssueID.Valid {
		_, _ = qtx.LockIssueForKeyShare(ctx, db.LockIssueForKeyShareParams{
			ID:          scope.IssueID,
			WorkspaceID: authInfo.wsUUID,
		})
	}

	locked, err := qtx.GetProgramRunInWorkspaceForUpdate(ctx, db.GetProgramRunInWorkspaceForUpdateParams{
		WorkspaceID: authInfo.wsUUID,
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

	if locked.DaemonID != authInfo.daemonID || locked.DaemonOwnerID != authInfo.ownerID {
		writeProgramJSONError(w, http.StatusForbidden, "daemon_mismatch", "daemon is not bound to this run")
		return
	}
	if !locked.ClaimID.Valid || locked.ClaimID != claimID || !locked.LeaseTokenHash.Valid ||
		subtle.ConstantTimeCompare([]byte(locked.LeaseTokenHash.String), []byte(leaseHash)) != 1 {
		writeProgramJSONError(w, http.StatusForbidden, "invalid_lease", "invalid claim_id or lease_token")
		return
	}

	// Re-verify continuing authorization of daemon owner and initiating principals
	// even before accepting a result or replay (AC04).
	pr, prErr := qtx.GetProjectResourceInWorkspace(ctx, db.GetProjectResourceInWorkspaceParams{
		ID:          locked.ProjectResourceID,
		WorkspaceID: authInfo.wsUUID,
	})
	if prErr != nil {
		writeProgramJSONError(w, http.StatusForbidden, "access_revoked", "project resource is no longer available")
		return
	}
	parsedDir, _, authErr := verifyPrincipalsProgramExecution(ctx, qtx, authInfo.wsUUID, locked.ProjectID, pr, locked.InitiatingPrincipalIds, false)
	if authErr != nil {
		if writeProgramHTTPErr(w, authErr) {
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to re-authorize result submission")
		return
	}
	// The resource this Run was admitted against must still be the resource it
	// reports against, exactly as the heartbeat rechecks it mid-run.
	if parsedDir.Fingerprint != locked.ResourceFingerprint || parsedDir.DaemonID != locked.DaemonID {
		writeProgramJSONError(w, http.StatusConflict, "resource_changed", "project resource configuration changed after admission")
		return
	}

	// Check terminal state for idempotent replay vs conflict (AC13).
	switch locked.State {
	case "succeeded", "failed", "cancelled", "expired":
		if locked.ResultDigest.Valid && locked.ResultDigest.String == resultDigest {
			if err := tx.Commit(ctx); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to commit result replay")
				return
			}
			writeJSON(w, http.StatusOK, programRunToResponse(lockedRowToProgramRun(locked)))
			return
		}
		writeProgramJSONError(w, http.StatusConflict, "conflicting_result", "run is already settled with a different terminal outcome")
		return
	}

	// A claimed (unstarted) run may only settle with a pre-start abnormal failure
	// (e.g. invalid directory or missing bash); normal execution requires StartProgramRun first.
	if locked.State == "claimed" && req.TerminatedNormally {
		writeProgramJSONError(w, http.StatusConflict, "start_not_consumed", "normal execution result requires start permission to be consumed first")
		return
	}

	// Fence expired leases/deadlines before settling.
	if locked.LeaseExpired || locked.ExecutionExpired {
		reason := "execution_lease_expired"
		if locked.ExecutionExpired {
			reason = "execution_deadline_exceeded"
		}
		_, _ = qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
			WorkspaceID:  authInfo.wsUUID,
			ID:           locked.ID,
			State:        "expired",
			ResultReason: reason,
		})
		_ = markProgramWorkflowEntryPendingInTx(ctx, qtx, authInfo.wsUUID, locked.ID)
		_ = tx.Commit(ctx)
		if programRunNeedsAfterSettle(locked.IssueID, locked.SourceKind) {
			h.afterProgramRunSettled(ctx, authInfo.wsUUID, locked.ID)
		}
		writeProgramJSONError(w, http.StatusConflict, "lease_expired", "run lease or deadline has expired")
		return
	}

	// Recheck Issue existence and original project before establishing success
	// on an Issue-linked Run (AC06). Assignment supersession does NOT reject a
	// report outright (cancel_requested_at already forces cancelled if requested);
	// a project move or deletion prevents establishing success.
	issueScopeFencedReason := ""
	if _, reason, fenced, scopeErr := checkProgramRunIssueScope(ctx, qtx, lockedRowToProgramRun(locked), false); scopeErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to check issue scope")
		return
	} else if fenced {
		issueScopeFencedReason = reason
	}

	// Derive terminal outcome strictly on the server from process exit semantics,
	// never from stdout/stderr text or embedded JSON.
	var finalState string
	var finalExit pgtype.Int4
	finalReason := abnormalReason

	prog, progErr := qtx.GetProgramInWorkspace(ctx, db.GetProgramInWorkspaceParams{
		WorkspaceID: authInfo.wsUUID,
		ID:          locked.ProgramID,
	})
	programDisabled := progErr != nil || prog.DisabledAt.Valid

	switch {
	case issueScopeFencedReason == "issue_deleted":
		finalState = "cancelled"
		finalExit = pgtype.Int4{Valid: false}
		finalReason = "issue_deleted"
	case issueScopeFencedReason == "issue_project_changed":
		finalState = "failed"
		finalExit = pgtype.Int4{Valid: false}
		finalReason = "issue_project_changed"
	case programDisabled:
		// AC03: unfinished disabled work cannot report success.
		finalState = "cancelled"
		finalExit = pgtype.Int4{Valid: false}
		if finalReason == "" {
			finalReason = "program_disabled"
		}
	case locked.CancelRequestedAt.Valid:
		// Cancellation was requested while running; do not report success.
		finalState = "cancelled"
		finalExit = pgtype.Int4{Valid: false}
		if finalReason == "" {
			finalReason = "cancelled"
		}
	case req.TerminatedNormally && req.ExitCode != nil:
		finalExit = pgtype.Int4{Int32: int32(*req.ExitCode), Valid: true}
		if *req.ExitCode == 0 {
			finalState = "succeeded"
			finalReason = ""
		} else {
			finalState = "failed"
		}
	default:
		// Abnormal termination without a normal exit code (startup error,
		// directory error, signal, timeout, cancellation).
		finalExit = pgtype.Int4{Valid: false}
		switch abnormalReason {
		case "cancelled":
			finalState = "cancelled"
		case "timed_out", "execution_deadline_exceeded":
			finalState = "expired"
		default:
			finalState = "failed"
			if finalReason == "" {
				finalReason = "abnormal_termination"
			}
		}
	}

	settled, err := qtx.SettleProgramRunTerminal(ctx, db.SettleProgramRunTerminalParams{
		WorkspaceID:           authInfo.wsUUID,
		ID:                    locked.ID,
		State:                 finalState,
		ResultStdout:          stdout,
		ResultStderr:          stderr,
		ResultExitcode:        finalExit,
		ResultStdoutTruncated: stdoutTruncated,
		ResultStderrTruncated: stderrTruncated,
		ResultReason:          finalReason,
		ResultDigest:          pgtype.Text{String: resultDigest, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeProgramJSONError(w, http.StatusConflict, "run_already_terminal", "run was already settled")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to settle program run")
		return
	}
	if err := markProgramWorkflowEntryPendingInTx(ctx, qtx, settled.WorkspaceID, settled.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to mark program workflow entry pending")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit result settlement")
		return
	}
	if programRunNeedsAfterSettle(settled.IssueID, settled.SourceKind) {
		h.afterProgramRunSettled(ctx, authInfo.wsUUID, settled.ID)
	}

	writeJSON(w, http.StatusOK, programRunToResponse(settled))
}
