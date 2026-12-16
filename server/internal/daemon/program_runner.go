package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/programsecret"
)

const (
	defaultProgramPollInterval      = 500 * time.Millisecond
	defaultProgramHeartbeatInterval = 5 * time.Second
)

var errProgramCancelledByServer = errors.New("program run cancelled by server")
var errProgramLeaseExpired = errors.New("program run lease or execution deadline expired")

// ── Start receipt and lease supervision ─────────────────────────────────────

// programStartWindow is the authority a start receipt grants to keep executing.
type programStartWindow struct {
	lease             time.Time
	executionDeadline time.Time
}

// programStartWindowFromAck fails closed unless the receipt belongs to the
// requested Run, explicitly reports state == "running", and grants a lease and
// execution deadline that are both still in the future; an invalid or expired
// receipt must never launch Bash.
func programStartWindowFromAck(now time.Time, expectedRunID string, ack *StartProgramRunAck) (programStartWindow, bool) {
	if ack == nil {
		return programStartWindow{}, false
	}
	expected := strings.TrimSpace(expectedRunID)
	if expected == "" || strings.TrimSpace(ack.RunID) != expected {
		return programStartWindow{}, false
	}
	if strings.TrimSpace(ack.State) != "running" {
		return programStartWindow{}, false
	}
	lease, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ack.LeaseExpiresAt))
	if err != nil {
		return programStartWindow{}, false
	}
	deadline, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ack.ExecutionDeadlineAt))
	if err != nil {
		return programStartWindow{}, false
	}
	if !lease.After(now) || !deadline.After(now) {
		return programStartWindow{}, false
	}
	return programStartWindow{lease: lease.UTC(), executionDeadline: deadline.UTC()}, true
}

// programLeaseWatch stops execution at the earlier of the last valid lease and
// the execution deadline, so failed renewals cannot let Bash outlive its grant.
type programLeaseWatch struct {
	mu        sync.Mutex
	lease     time.Time
	deadline  time.Time
	renewed   chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
}

func newProgramLeaseWatch(w programStartWindow) *programLeaseWatch {
	return &programLeaseWatch{
		lease:    w.lease,
		deadline: w.executionDeadline,
		renewed:  make(chan struct{}, 1),
		stopped:  make(chan struct{}),
	}
}

func (w *programLeaseWatch) stopAt() (time.Time, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.deadline.Before(w.lease) {
		return w.deadline, "execution_deadline_exceeded"
	}
	return w.lease, "execution_lease_expired"
}

func (w *programLeaseWatch) renew(ack *HeartbeatProgramRunAck) {
	if ack == nil {
		return
	}
	w.mu.Lock()
	updated := false
	if ack.LeaseExpiresAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*ack.LeaseExpiresAt)); err == nil && t.After(w.lease) {
			w.lease = t.UTC()
			updated = true
		}
	}
	if ack.ExecutionDeadlineAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*ack.ExecutionDeadlineAt)); err == nil {
			w.deadline = t.UTC()
			updated = true
		}
	}
	w.mu.Unlock()
	if updated {
		select {
		case w.renewed <- struct{}{}:
		default:
		}
	}
}

// wait blocks until the run context ends or the tracked authority lapses and
// reports the abnormal reason when it fired.
func (w *programLeaseWatch) wait(ctx context.Context) (string, bool) {
	for {
		stopAt, reason := w.stopAt()
		wait := time.Until(stopAt)
		if wait <= 0 {
			return reason, true
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false
		case <-w.stopped:
			timer.Stop()
			return "", false
		case <-w.renewed:
			timer.Stop()
		case <-timer.C:
			return reason, true
		}
	}
}

func (w *programLeaseWatch) stop() {
	w.closeOnce.Do(func() { close(w.stopped) })
}

// ── Result transport budget ─────────────────────────────────────────────────

func encodedProgramResultLen(p SubmitProgramRunResultPayload) int {
	data, err := json.Marshal(p)
	if err != nil {
		return math.MaxInt
	}
	return len(data)
}

func truncateProgramStreamBytes(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	b := []byte(s[:max])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b), true
}

// fitProgramResultPayload bounds the encoded envelope rather than the raw
// stream bytes: JSON escaping and metadata count against the server's transport
// budget, so a stream that only fits before escaping is trimmed (and marked
// truncated) instead of losing the whole terminal outcome to a 413.
func fitProgramResultPayload(payload SubmitProgramRunResultPayload, maxBytes int) SubmitProgramRunResultPayload {
	if encodedProgramResultLen(payload) <= maxBytes {
		return payload
	}

	stripped := payload
	stripped.Stdout = ""
	stripped.Stderr = ""
	stripped.StdoutTruncated = payload.StdoutTruncated || payload.Stdout != ""
	stripped.StderrTruncated = payload.StderrTruncated || payload.Stderr != ""
	if encodedProgramResultLen(stripped) > maxBytes {
		return stripped
	}

	lo, hi := 0, max(len(payload.Stdout), len(payload.Stderr))
	best := 0
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := payload
		var outTrunc, errTrunc bool
		candidate.Stdout, outTrunc = truncateProgramStreamBytes(payload.Stdout, mid)
		candidate.Stderr, errTrunc = truncateProgramStreamBytes(payload.Stderr, mid)
		candidate.StdoutTruncated = payload.StdoutTruncated || outTrunc
		candidate.StderrTruncated = payload.StderrTruncated || errTrunc
		if encodedProgramResultLen(candidate) <= maxBytes {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	fitted := payload
	var outTrunc, errTrunc bool
	fitted.Stdout, outTrunc = truncateProgramStreamBytes(payload.Stdout, best)
	fitted.Stderr, errTrunc = truncateProgramStreamBytes(payload.Stderr, best)
	fitted.StdoutTruncated = payload.StdoutTruncated || outTrunc
	fitted.StderrTruncated = payload.StderrTruncated || errTrunc
	return fitted
}

// ── Daemon Wire Structs for Program Execution ───────────────────────────────

type RegisterProgramDaemonPayload struct {
	WorkspaceID           string   `json:"workspace_id"`
	DaemonID              string   `json:"daemon_id"`
	DeviceName            string   `json:"device_name,omitempty"`
	BashSupported         bool     `json:"bash_supported"`
	Visibility            string   `json:"visibility,omitempty"`
	SharedWith            []string `json:"shared_with,omitempty"`
	AuthorizedDirectories []string `json:"authorized_directories"`
}

type ClaimProgramRunPayload struct {
	DaemonID       string   `json:"daemon_id"`
	WorkspaceIDs   []string `json:"workspace_ids"`
	BashSupported  bool     `json:"bash_supported"`
	ClaimRequestID string   `json:"claim_request_id,omitempty"`
}

type ClaimedProgramRun struct {
	RunID               string `json:"run_id"`
	WorkspaceID         string `json:"workspace_id"`
	ProgramID           string `json:"program_id"`
	ProgramVersion      int32  `json:"program_version"`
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

type StartProgramRunPayload struct {
	WorkspaceID string `json:"workspace_id"`
	DaemonID    string `json:"daemon_id"`
	ClaimID     string `json:"claim_id"`
	LeaseToken  string `json:"lease_token"`
}

type StartProgramRunAck struct {
	RunID               string `json:"run_id"`
	State               string `json:"state"`
	StartedAt           string `json:"started_at"`
	LeaseExpiresAt      string `json:"lease_expires_at"`
	ExecutionDeadlineAt string `json:"execution_deadline_at"`
}

type HeartbeatProgramRunPayload struct {
	WorkspaceID string `json:"workspace_id"`
	DaemonID    string `json:"daemon_id"`
	ClaimID     string `json:"claim_id"`
	LeaseToken  string `json:"lease_token"`
}

type HeartbeatProgramRunAck struct {
	RunID               string  `json:"run_id"`
	Active              bool    `json:"active"`
	Cancelled           bool    `json:"cancelled"`
	Reason              string  `json:"reason,omitempty"`
	LeaseExpiresAt      *string `json:"lease_expires_at,omitempty"`
	ExecutionDeadlineAt *string `json:"execution_deadline_at,omitempty"`
}

type SubmitProgramRunResultPayload struct {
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

// ── Client Methods ──────────────────────────────────────────────────────────

func (c *Client) RegisterProgramDaemon(ctx context.Context, payload RegisterProgramDaemonPayload) error {
	return c.postJSON(ctx, "/api/daemon/program-runs/register", payload, nil)
}

func (c *Client) ClaimProgramRun(ctx context.Context, payload ClaimProgramRunPayload) (*ClaimedProgramRun, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/daemon/program-runs/claim", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	c.setIdentityHeaders(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &requestError{
			Method:     http.MethodPost,
			Path:       "/api/daemon/program-runs/claim",
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(body)),
		}
	}
	var out ClaimedProgramRun
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidResponseBody, err)
	}
	return &out, nil
}

func (c *Client) StartProgramRun(ctx context.Context, runID string, payload StartProgramRunPayload) (*StartProgramRunAck, error) {
	var ack StartProgramRunAck
	if err := c.postJSON(ctx, "/api/daemon/program-runs/"+runID+"/start", payload, &ack); err != nil {
		return nil, err
	}
	return &ack, nil
}

func (c *Client) HeartbeatProgramRun(ctx context.Context, runID string, payload HeartbeatProgramRunPayload) (*HeartbeatProgramRunAck, error) {
	var ack HeartbeatProgramRunAck
	if err := c.postJSON(ctx, "/api/daemon/program-runs/"+runID+"/heartbeat", payload, &ack); err != nil {
		return nil, err
	}
	return &ack, nil
}

func (c *Client) SubmitProgramRunResult(ctx context.Context, runID string, payload SubmitProgramRunResultPayload) error {
	return c.postJSON(ctx, "/api/daemon/program-runs/"+runID+"/result", payload, nil)
}

// ── Daemon Integration ──────────────────────────────────────────────────────

func (d *Daemon) programExecutionEnabled() bool {
	return d.cfg.ProgramBashEnabled || len(d.cfg.ProgramAuthorizedDirs) > 0
}

func (d *Daemon) programPollInterval() time.Duration {
	if d.cfg.ProgramPollInterval > 0 {
		return d.cfg.ProgramPollInterval
	}
	return defaultProgramPollInterval
}

func (d *Daemon) programHeartbeatInterval() time.Duration {
	if d.cfg.ProgramHeartbeatInterval > 0 {
		return d.cfg.ProgramHeartbeatInterval
	}
	return defaultProgramHeartbeatInterval
}

func (d *Daemon) programExecTimeout() time.Duration {
	if d.cfg.ProgramExecTimeout > 0 {
		return d.cfg.ProgramExecTimeout
	}
	return defaultProgramExecTimeout
}

func (d *Daemon) resolveProgramAuthorizedDirs() []string {
	dirs, err := CanonicalizeAuthorizedProgramDirs(d.cfg.ProgramAuthorizedDirs)
	if err != nil {
		d.logger.Warn("some configured program authorized directories were invalid; ignoring invalid entries", "error", err)
		var out []string
		for _, raw := range d.cfg.ProgramAuthorizedDirs {
			if single, sErr := CanonicalizeAuthorizedProgramDirs([]string{raw}); sErr == nil && len(single) == 1 {
				out = append(out, single[0])
			}
		}
		return out
	}
	return dirs
}

func (d *Daemon) registerProgramDaemonForWorkspace(ctx context.Context, workspaceID string) bool {
	if !d.programExecutionEnabled() {
		return false
	}
	bashPath, err := ResolveProgramBashBinary(d.cfg.ProgramBashPath)
	bashSupported := err == nil && bashPath != ""
	if !bashSupported {
		d.logger.Warn("program bash executor unavailable on this host", "error", err)
	}
	authDirs := d.resolveProgramAuthorizedDirs()
	if authDirs == nil {
		authDirs = []string{}
	}
	vis := strings.TrimSpace(d.cfg.ProgramVisibility)
	if vis == "" {
		vis = "private"
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = d.client.RegisterProgramDaemon(reqCtx, RegisterProgramDaemonPayload{
		WorkspaceID:           workspaceID,
		DaemonID:              d.cfg.DaemonID,
		DeviceName:            d.cfg.DeviceName,
		BashSupported:         bashSupported,
		Visibility:            vis,
		SharedWith:            d.cfg.ProgramSharedWith,
		AuthorizedDirectories: authDirs,
	})
	if err != nil {
		d.logger.Warn("failed to register program daemon capability", "workspace_id", workspaceID, "error", err)
		return false
	}

	d.programMu.Lock()
	if d.programWorkspaces == nil {
		d.programWorkspaces = make(map[string]struct{})
	}
	d.programWorkspaces[workspaceID] = struct{}{}
	d.programAuthorizedDirs = authDirs
	d.programMu.Unlock()
	d.logger.Info("registered program bash capability", "workspace_id", workspaceID, "daemon_id", d.cfg.DaemonID, "authorized_dirs", len(authDirs))
	return true
}

func (d *Daemon) programWorkspaceIDs() []string {
	d.programMu.Lock()
	defer d.programMu.Unlock()
	if len(d.programWorkspaces) == 0 {
		return nil
	}
	ids := make([]string, 0, len(d.programWorkspaces))
	for id := range d.programWorkspaces {
		ids = append(ids, id)
	}
	return ids
}

func (d *Daemon) programAuthorizedDirsSnapshot() []string {
	d.programMu.Lock()
	defer d.programMu.Unlock()
	if len(d.programAuthorizedDirs) > 0 {
		out := make([]string, len(d.programAuthorizedDirs))
		copy(out, d.programAuthorizedDirs)
		return out
	}
	return d.resolveProgramAuthorizedDirs()
}

func (d *Daemon) hasProgramWorkspaces() bool {
	d.programMu.Lock()
	defer d.programMu.Unlock()
	return len(d.programWorkspaces) > 0
}

func (d *Daemon) removeProgramWorkspace(workspaceID string) {
	d.programMu.Lock()
	delete(d.programWorkspaces, workspaceID)
	d.programMu.Unlock()
}

func (d *Daemon) pruneProgramWorkspaces(active map[string]WorkspaceInfo) {
	d.programMu.Lock()
	for id := range d.programWorkspaces {
		if _, ok := active[id]; !ok {
			delete(d.programWorkspaces, id)
		}
	}
	d.programMu.Unlock()
}

// programPollLoop claims and executes Bash Program Runs independently of AI
// agent runtimes, while respecting bounded concurrency and local run-ID dedup.
func (d *Daemon) programPollLoop(ctx context.Context) {
	if !d.programExecutionEnabled() {
		return
	}
	maxConc := d.cfg.MaxConcurrentTasks
	if maxConc <= 0 {
		maxConc = 4
	}
	sem := make(chan struct{}, maxConc)
	interval := d.programPollInterval()
	timer := time.NewTimer(10 * time.Millisecond)
	defer timer.Stop()

	var pendingClaimReqID string
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		wsIDs := d.programWorkspaceIDs()
		if len(wsIDs) == 0 {
			timer.Reset(interval)
			continue
		}

		bashPath, bashErr := ResolveProgramBashBinary(d.cfg.ProgramBashPath)
		if bashErr != nil || bashPath == "" {
			timer.Reset(interval)
			continue
		}

		// Acquire a concurrency slot before claiming so we never claim work we
		// cannot start promptly.
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		default:
			timer.Reset(interval)
			continue
		}

		if pendingClaimReqID == "" {
			pendingClaimReqID = uuid.NewString()
		}
		claimCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		grant, err := d.client.ClaimProgramRun(claimCtx, ClaimProgramRunPayload{
			DaemonID:       d.cfg.DaemonID,
			WorkspaceIDs:   wsIDs,
			BashSupported:  true,
			ClaimRequestID: pendingClaimReqID,
		})
		cancel()

		if err != nil {
			<-sem
			// Keep pendingClaimReqID across transient errors so the retry
			// replays the same idempotency key rather than double-claiming.
			var reqErr *requestError
			if errors.As(err, &reqErr) && reqErr.StatusCode >= 400 && reqErr.StatusCode < 500 {
				pendingClaimReqID = ""
			}
			d.logger.Debug("program run claim failed", "error", err)
			timer.Reset(interval)
			continue
		}

		pendingClaimReqID = ""
		if grant == nil {
			<-sem
			timer.Reset(interval)
			continue
		}

		// Local in-flight deduplication by run ID.
		d.programMu.Lock()
		if d.programInFlight == nil {
			d.programInFlight = make(map[string]struct{})
		}
		if _, dup := d.programInFlight[grant.RunID]; dup {
			d.programMu.Unlock()
			<-sem
			timer.Reset(interval)
			continue
		}
		d.programInFlight[grant.RunID] = struct{}{}
		d.programMu.Unlock()

		d.programWG.Add(1)
		go func(g *ClaimedProgramRun) {
			defer d.programWG.Done()
			defer func() {
				d.programMu.Lock()
				delete(d.programInFlight, g.RunID)
				d.programMu.Unlock()
				<-sem
			}()
			d.executeClaimedProgramRun(ctx, g)
		}(grant)

		// Check immediately for additional queued work.
		timer.Reset(10 * time.Millisecond)
	}
}

func (d *Daemon) executeClaimedProgramRun(ctx context.Context, grant *ClaimedProgramRun) {
	extraSecrets := []string{d.client.Token(), grant.LeaseToken}

	submitPreStartFailure := func(reason string) {
		d.submitProgramRunResultWithRetry(grant, programExecResult{
			TerminatedNormally: false,
			ExitCode:           nil,
			AbnormalReason:     programsecret.SanitizeReason(reason),
		})
	}

	bashPath, err := ResolveProgramBashBinary(d.cfg.ProgramBashPath)
	if err != nil {
		submitPreStartFailure("bash_unavailable: " + err.Error())
		return
	}

	// Verify script integrity matches pinned SHA-256 before anything runs.
	shaHex, err := programsecret.ValidateScript(grant.Script)
	if err != nil || shaHex != grant.SourceSHA256 {
		submitPreStartFailure("script_integrity_mismatch")
		return
	}

	target, err := ResolveProgramDirectory(
		grant.ResourceType,
		grant.ResourceRef,
		d.cfg.DaemonID,
		grant.ResourceFingerprint,
		d.programAuthorizedDirsSnapshot(),
	)
	if err != nil {
		submitPreStartFailure("invalid_directory: " + err.Error())
		return
	}

	execDir := target.RealPath
	var cleanup func()
	switch target.ExecutionMode {
	case localDirectoryModeInPlace:
		if d.localPathLocks != nil {
			release, lockErr := d.localPathLocks.Acquire(ctx, target.RealPath, "program-run:"+grant.RunID, nil)
			if lockErr != nil {
				return
			}
			cleanup = release
		}
	case localDirectoryModeWorktree:
		wtBase := filepath.Join(d.cfg.WorkspacesRoot, ".program-worktrees")
		wtDir, wtCleanup, wtErr := prepareProgramWorktree(ctx, target.RealPath, wtBase)
		if wtErr != nil {
			submitPreStartFailure("worktree_prepare_failed: " + wtErr.Error())
			return
		}
		execDir = wtDir
		cleanup = wtCleanup
	default:
		submitPreStartFailure("unsupported_execution_mode")
		return
	}
	if cleanup != nil {
		defer cleanup()
	}

	// Atomically consume one-time start permission BEFORE spawning Bash.
	startCtx, startCancel := context.WithTimeout(ctx, 15*time.Second)
	startAck, err := d.client.StartProgramRun(startCtx, grant.RunID, StartProgramRunPayload{
		WorkspaceID: grant.WorkspaceID,
		DaemonID:    d.cfg.DaemonID,
		ClaimID:     grant.ClaimID,
		LeaseToken:  grant.LeaseToken,
	})
	startCancel()
	if err != nil {
		d.logger.Info("program run start rejected; skipping execution", "run_id", grant.RunID, "error", err)
		return
	}
	window, launchable := programStartWindowFromAck(time.Now(), grant.RunID, startAck)
	if !launchable {
		d.logger.Warn("program run start receipt does not authorize execution; skipping launch", "run_id", grant.RunID)
		return
	}

	timeout := d.programExecTimeout()
	if rem := time.Until(window.executionDeadline); rem > 0 && rem < timeout {
		timeout = rem
	}

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)

	timeoutTimer := time.AfterFunc(timeout, func() {
		cancelRun(context.DeadlineExceeded)
	})
	defer timeoutTimer.Stop()

	// Authority to keep running lapses at the earlier of the last valid lease
	// and the execution deadline; a failed renewal must stop the process tree
	// there instead of letting Bash finish without a lease.
	var serverCancelReason atomic.Value
	leaseWatch := newProgramLeaseWatch(window)
	defer leaseWatch.stop()
	go func() {
		reason, ok := leaseWatch.wait(runCtx)
		if !ok {
			return
		}
		serverCancelReason.Store(reason)
		cancelRun(errProgramLeaseExpired)
	}()

	// Heartbeat & cancellation poller while Bash is running.
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		hbTicker := time.NewTicker(d.programHeartbeatInterval())
		defer hbTicker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-hbTicker.C:
				hbCtx, hbCancel := context.WithTimeout(runCtx, 10*time.Second)
				ack, hbErr := d.client.HeartbeatProgramRun(hbCtx, grant.RunID, HeartbeatProgramRunPayload{
					WorkspaceID: grant.WorkspaceID,
					DaemonID:    d.cfg.DaemonID,
					ClaimID:     grant.ClaimID,
					LeaseToken:  grant.LeaseToken,
				})
				hbCancel()
				if hbErr != nil {
					var reqErr *requestError
					if errors.As(hbErr, &reqErr) && (reqErr.StatusCode == http.StatusForbidden || reqErr.StatusCode == http.StatusNotFound || reqErr.StatusCode == http.StatusConflict) {
						serverCancelReason.Store("cancelled")
						cancelRun(errProgramCancelledByServer)
						return
					}
					continue
				}
				if ack != nil && (!ack.Active || ack.Cancelled) {
					reason := strings.TrimSpace(ack.Reason)
					if reason == "" {
						reason = "cancelled"
					}
					serverCancelReason.Store(reason)
					cancelRun(errProgramCancelledByServer)
					return
				}
				if ack != nil {
					leaseWatch.renew(ack)
				}
			}
		}
	}()

	res := ExecuteBashProgram(runCtx, bashPath, execDir, grant.Script, extraSecrets)

	cancelRun(nil)
	<-hbDone

	if v := serverCancelReason.Load(); v != nil {
		if reason, ok := v.(string); ok && reason != "" {
			res.TerminatedNormally = false
			res.ExitCode = nil
			res.AbnormalReason = reason
		}
	}

	d.submitProgramRunResultWithRetry(grant, res)
}

func (d *Daemon) submitProgramRunResultWithRetry(grant *ClaimedProgramRun, res programExecResult) {
	payload := fitProgramResultPayload(SubmitProgramRunResultPayload{
		WorkspaceID:        grant.WorkspaceID,
		DaemonID:           d.cfg.DaemonID,
		ClaimID:            grant.ClaimID,
		LeaseToken:         grant.LeaseToken,
		Stdout:             res.Stdout,
		Stderr:             res.Stderr,
		ExitCode:           res.ExitCode,
		StdoutTruncated:    res.StdoutTruncated,
		StderrTruncated:    res.StderrTruncated,
		TerminatedNormally: res.TerminatedNormally,
		AbnormalReason:     res.AbnormalReason,
	}, programsecret.MaxResultBodyBytes)

	backoffs := []time.Duration{
		0,
		100 * time.Millisecond,
		300 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
	}
	for _, wait := range backoffs {
		if wait > 0 {
			time.Sleep(wait)
		}
		// Use a bounded background context so result delivery completes even if
		// daemon shutdown started just as Bash finished.
		reqCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := d.client.SubmitProgramRunResult(reqCtx, grant.RunID, payload)
		cancel()
		if err == nil {
			return
		}
		var reqErr *requestError
		if errors.As(err, &reqErr) && reqErr.StatusCode >= 400 && reqErr.StatusCode < 500 {
			d.logger.Info("program run result submission rejected by server (non-retryable)",
				"run_id", grant.RunID, "status", reqErr.StatusCode, "body", reqErr.Body)
			return
		}
		d.logger.Warn("program run result submission failed; retrying", "run_id", grant.RunID, "error", err)
	}
}
