package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/programsecret"
)

func TestLoadConfigAllowsZeroModelBashOnlyDaemon(t *testing.T) {
	// Ensure no user-installed agent CLI is discovered on PATH.
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", "http://127.0.0.1:18080")
	t.Setenv("MULTICA_DAEMON_ID", "prog-only-daemon")
	t.Setenv("MULTICA_PROGRAM_AUTHORIZED_DIRS", "")
	t.Setenv("MULTICA_PROGRAM_BASH_ENABLED", "")

	// Without agents AND without Program opt-in, LoadConfig must still fail.
	if _, err := LoadConfig(Overrides{}); err == nil {
		t.Fatalf("expected LoadConfig to fail when neither agents nor Program are configured")
	}

	// With ProgramAuthorizedDirs configured, LoadConfig must succeed with zero agents.
	authDir := makeProgramTempDir(t)
	cfg, err := LoadConfig(Overrides{
		ProgramAuthorizedDirs: []string{authDir},
	})
	if err != nil {
		t.Fatalf("expected Bash-only LoadConfig to succeed, got: %v", err)
	}
	if !cfg.ProgramBashEnabled || len(cfg.Agents) != 0 {
		t.Fatalf("expected ProgramBashEnabled=true and 0 agents, got enabled=%v agents=%d", cfg.ProgramBashEnabled, len(cfg.Agents))
	}
	if len(cfg.ProgramAuthorizedDirs) != 1 || cfg.ProgramAuthorizedDirs[0] != authDir {
		t.Fatalf("unexpected ProgramAuthorizedDirs: %v", cfg.ProgramAuthorizedDirs)
	}
}

func TestDaemonProgramRunnerLifecycleAndResultRetry(t *testing.T) {
	authDir := makeProgramTempDir(t)
	if err := os.WriteFile(filepath.Join(authDir, "input.txt"), []byte("real-runner-data"), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	script := "cat input.txt && echo done > runner-marker.txt"
	shaHex, err := programsecret.ValidateScript(script)
	if err != nil {
		t.Fatalf("validate script: %v", err)
	}
	ref, fp := makeLocalDirRef(t, "daemon-prog-1", authDir, "in_place")

	var (
		mu              sync.Mutex
		registered      int
		claimed         int
		started         int
		resultAttempts  int
		submittedResult SubmitProgramRunResultPayload
		resultDelivered = make(chan struct{})
		deliveredOnce   sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/workspaces":
			_ = json.NewEncoder(w).Encode([]WorkspaceInfo{{ID: "ws-1", Name: "Test WS"}})
		case "/api/daemon/program-runs/register":
			mu.Lock()
			registered++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/daemon/program-runs/claim":
			mu.Lock()
			claimed++
			c := claimed
			mu.Unlock()
			if c == 1 {
				_ = json.NewEncoder(w).Encode(ClaimedProgramRun{
					RunID:               "run-1",
					WorkspaceID:         "ws-1",
					ProgramID:           "prog-1",
					ProgramVersion:      1,
					SourceSHA256:        shaHex,
					ProjectID:           "proj-1",
					ProjectResourceID:   "res-1",
					ResourceType:        "local_directory",
					ResourceRef:         ref,
					ResourceFingerprint: fp,
					DaemonID:            "daemon-prog-1",
					ClaimID:             "claim-1",
					LeaseToken:          "lease-secret-1234567890",
					LeaseExpiresAt:      time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
					Script:              script,
				})
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/api/daemon/program-runs/run-1/start":
			mu.Lock()
			started++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(StartProgramRunAck{
				RunID:               "run-1",
				State:               "running",
				StartedAt:           time.Now().UTC().Format(time.RFC3339Nano),
				LeaseExpiresAt:      time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
				ExecutionDeadlineAt: time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
		case "/api/daemon/program-runs/run-1/heartbeat":
			_ = json.NewEncoder(w).Encode(HeartbeatProgramRunAck{RunID: "run-1", Active: true})
		case "/api/daemon/program-runs/run-1/result":
			var payload SubmitProgramRunResultPayload
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			resultAttempts++
			attempt := resultAttempts
			submittedResult = payload
			mu.Unlock()
			if attempt == 1 {
				// Simulate a lost ack / transient 503 on first result delivery attempt.
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			deliveredOnce.Do(func() { close(resultDelivered) })
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerBaseURL:            srv.URL,
		DaemonID:                 "daemon-prog-1",
		DeviceName:               "test-host",
		WorkspacesRoot:           t.TempDir(),
		MaxConcurrentTasks:       2,
		ProgramBashEnabled:       true,
		ProgramAuthorizedDirs:    []string{authDir},
		ProgramPollInterval:      25 * time.Millisecond,
		ProgramHeartbeatInterval: 100 * time.Millisecond,
		ProgramExecTimeout:       30 * time.Second,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := New(cfg, logger)
	d.client.SetToken("test-token")

	if err := d.syncWorkspacesFromAPI(context.Background(), false); err != nil {
		t.Fatalf("syncWorkspacesFromAPI with zero agents failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		d.programPollLoop(ctx)
	}()

	select {
	case <-resultDelivered:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for program result delivery")
	}
	cancel()
	<-pollDone
	d.programWG.Wait()

	mu.Lock()
	defer mu.Unlock()
	if registered < 1 || started != 1 || resultAttempts != 2 {
		t.Fatalf("unexpected counts: registered=%d started=%d resultAttempts=%d", registered, started, resultAttempts)
	}
	if !submittedResult.TerminatedNormally || submittedResult.ExitCode == nil || *submittedResult.ExitCode != 0 {
		t.Fatalf("unexpected submitted result: %+v", submittedResult)
	}
	if strings.TrimSpace(submittedResult.Stdout) != "real-runner-data" {
		t.Fatalf("unexpected stdout: %q", submittedResult.Stdout)
	}
	marker, err := os.ReadFile(filepath.Join(authDir, "runner-marker.txt"))
	if err != nil || strings.TrimSpace(string(marker)) != "done" {
		t.Fatalf("marker file missing or wrong: err=%v content=%q", err, string(marker))
	}
}

func TestDaemonProgramRunnerPreStartInvalidDirNeverCallsStart(t *testing.T) {
	authDir := makeProgramTempDir(t)
	otherDir := makeProgramTempDir(t)
	script := "echo SHOULD_NOT_RUN > escaped.txt"
	shaHex, _ := programsecret.ValidateScript(script)
	unauthRef, unauthFP := makeLocalDirRef(t, "daemon-prog-2", otherDir, "in_place")

	var (
		startCalls atomic.Int32
		resultCh   = make(chan SubmitProgramRunResultPayload, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/program-runs/run-bad-dir/start":
			startCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/api/daemon/program-runs/run-bad-dir/result":
			var payload SubmitProgramRunResultPayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			resultCh <- payload
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerBaseURL:         srv.URL,
		DaemonID:              "daemon-prog-2",
		WorkspacesRoot:        t.TempDir(),
		ProgramBashEnabled:    true,
		ProgramAuthorizedDirs: []string{authDir},
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.client.SetToken("test-token")

	d.executeClaimedProgramRun(context.Background(), &ClaimedProgramRun{
		RunID:               "run-bad-dir",
		WorkspaceID:         "ws-1",
		SourceSHA256:        shaHex,
		ResourceType:        "local_directory",
		ResourceRef:         unauthRef,
		ResourceFingerprint: unauthFP,
		DaemonID:            "daemon-prog-2",
		ClaimID:             "claim-2",
		LeaseToken:          "lease-token-222222",
		Script:              script,
	})

	if startCalls.Load() != 0 {
		t.Fatalf("expected /start never to be called for unauthorized dir, got %d", startCalls.Load())
	}
	select {
	case res := <-resultCh:
		if res.TerminatedNormally || res.ExitCode != nil {
			t.Fatalf("expected abnormal null-exitcode failure, got %+v", res)
		}
		if !strings.Contains(res.AbnormalReason, "invalid_directory") {
			t.Fatalf("expected invalid_directory reason, got %q", res.AbnormalReason)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected pre-start failure result to be submitted")
	}
	if _, err := os.Stat(filepath.Join(otherDir, "escaped.txt")); !os.IsNotExist(err) {
		t.Fatalf("bash executed in unauthorized directory!")
	}
}

func TestDaemonProgramRunnerHeartbeatCancelStopsRunningBash(t *testing.T) {
	authDir := makeProgramTempDir(t)
	script := "sleep 30"
	shaHex, _ := programsecret.ValidateScript(script)
	ref, fp := makeLocalDirRef(t, "daemon-prog-3", authDir, "in_place")

	var hbCalls atomic.Int32
	resultCh := make(chan SubmitProgramRunResultPayload, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/program-runs/run-cancel/start":
			_ = json.NewEncoder(w).Encode(StartProgramRunAck{
				RunID:               "run-cancel",
				State:               "running",
				StartedAt:           time.Now().UTC().Format(time.RFC3339Nano),
				LeaseExpiresAt:      time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
				ExecutionDeadlineAt: time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
		case "/api/daemon/program-runs/run-cancel/heartbeat":
			hbCalls.Add(1)
			_ = json.NewEncoder(w).Encode(HeartbeatProgramRunAck{
				RunID:     "run-cancel",
				Active:    false,
				Cancelled: true,
				Reason:    "cancelled",
			})
		case "/api/daemon/program-runs/run-cancel/result":
			var payload SubmitProgramRunResultPayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			resultCh <- payload
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerBaseURL:            srv.URL,
		DaemonID:                 "daemon-prog-3",
		WorkspacesRoot:           t.TempDir(),
		ProgramBashEnabled:       true,
		ProgramAuthorizedDirs:    []string{authDir},
		ProgramHeartbeatInterval: 40 * time.Millisecond,
		ProgramExecTimeout:       30 * time.Second,
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.client.SetToken("test-token")

	start := time.Now()
	d.executeClaimedProgramRun(context.Background(), &ClaimedProgramRun{
		RunID:               "run-cancel",
		WorkspaceID:         "ws-1",
		SourceSHA256:        shaHex,
		ResourceType:        "local_directory",
		ResourceRef:         ref,
		ResourceFingerprint: fp,
		DaemonID:            "daemon-prog-3",
		ClaimID:             "claim-3",
		LeaseToken:          "lease-token-333333",
		Script:              script,
	})
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("heartbeat cancellation took too long: %s", elapsed)
	}
	if hbCalls.Load() < 1 {
		t.Fatalf("expected heartbeat to be called")
	}
	select {
	case res := <-resultCh:
		if res.TerminatedNormally || res.ExitCode != nil || res.AbnormalReason != "cancelled" {
			t.Fatalf("expected cancelled abnormal result, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected cancelled result submission")
	}
}
