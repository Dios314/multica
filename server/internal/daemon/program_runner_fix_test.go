package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/programsecret"
)

// F02: an expired start receipt must never launch Bash.
func TestDaemonProgramRunnerExpiredStartReceiptNeverLaunches(t *testing.T) {
	authDir := makeProgramTempDir(t)
	script := "echo SHOULD_NOT_RUN > expired-receipt.txt"
	shaHex, err := programsecret.ValidateScript(script)
	if err != nil {
		t.Fatalf("validate script: %v", err)
	}
	ref, fp := makeLocalDirRef(t, "daemon-fix-expired", authDir, "in_place")

	var startCalls atomic.Int32
	resultCh := make(chan SubmitProgramRunResultPayload, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/program-runs/run-expired/start":
			startCalls.Add(1)
			_ = json.NewEncoder(w).Encode(StartProgramRunAck{
				RunID:               "run-expired",
				State:               "running",
				StartedAt:           time.Now().UTC().Format(time.RFC3339Nano),
				LeaseExpiresAt:      time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano),
				ExecutionDeadlineAt: time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
		case "/api/daemon/program-runs/run-expired/result":
			var payload SubmitProgramRunResultPayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			select {
			case resultCh <- payload:
			default:
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerBaseURL:         srv.URL,
		DaemonID:              "daemon-fix-expired",
		WorkspacesRoot:        t.TempDir(),
		ProgramBashEnabled:    true,
		ProgramAuthorizedDirs: []string{authDir},
		ProgramExecTimeout:    30 * time.Second,
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.client.SetToken("test-token")

	d.executeClaimedProgramRun(t.Context(), &ClaimedProgramRun{
		RunID:               "run-expired",
		WorkspaceID:         "ws-1",
		SourceSHA256:        shaHex,
		ResourceType:        "local_directory",
		ResourceRef:         ref,
		ResourceFingerprint: fp,
		DaemonID:            "daemon-fix-expired",
		ClaimID:             "claim-expired",
		LeaseToken:          "lease-token-expired",
		Script:              script,
	})

	if startCalls.Load() != 1 {
		t.Fatalf("expected exactly one start attempt, got %d", startCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(authDir, "expired-receipt.txt")); !os.IsNotExist(err) {
		t.Fatalf("bash executed despite an expired start receipt")
	}
	select {
	case payload := <-resultCh:
		t.Fatalf("expired receipt must not report a result, got %+v", payload)
	default:
	}
}

// F02: when every renewal fails, execution must stop at the earlier of the last
// valid lease and the execution deadline instead of running to completion.
func TestDaemonProgramRunnerStopsBashWhenLeaseRenewalFails(t *testing.T) {
	authDir := makeProgramTempDir(t)
	script := "sleep 0.6\necho done > lease-marker.txt\nexit 0"
	shaHex, err := programsecret.ValidateScript(script)
	if err != nil {
		t.Fatalf("validate script: %v", err)
	}
	ref, fp := makeLocalDirRef(t, "daemon-fix-lease", authDir, "in_place")

	var heartbeatCalls atomic.Int32
	resultCh := make(chan SubmitProgramRunResultPayload, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/program-runs/run-lease/start":
			_ = json.NewEncoder(w).Encode(StartProgramRunAck{
				RunID:               "run-lease",
				State:               "running",
				StartedAt:           time.Now().UTC().Format(time.RFC3339Nano),
				LeaseExpiresAt:      time.Now().Add(150 * time.Millisecond).UTC().Format(time.RFC3339Nano),
				ExecutionDeadlineAt: time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
		case "/api/daemon/program-runs/run-lease/heartbeat":
			heartbeatCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/api/daemon/program-runs/run-lease/result":
			var payload SubmitProgramRunResultPayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			select {
			case resultCh <- payload:
			default:
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerBaseURL:            srv.URL,
		DaemonID:                 "daemon-fix-lease",
		WorkspacesRoot:           t.TempDir(),
		ProgramBashEnabled:       true,
		ProgramAuthorizedDirs:    []string{authDir},
		ProgramHeartbeatInterval: 30 * time.Millisecond,
		ProgramExecTimeout:       30 * time.Second,
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.client.SetToken("test-token")

	started := time.Now()
	d.executeClaimedProgramRun(t.Context(), &ClaimedProgramRun{
		RunID:               "run-lease",
		WorkspaceID:         "ws-1",
		SourceSHA256:        shaHex,
		ResourceType:        "local_directory",
		ResourceRef:         ref,
		ResourceFingerprint: fp,
		DaemonID:            "daemon-fix-lease",
		ClaimID:             "claim-lease",
		LeaseToken:          "lease-token-lease",
		Script:              script,
	})
	elapsed := time.Since(started)

	if heartbeatCalls.Load() < 1 {
		t.Fatalf("expected at least one heartbeat attempt")
	}
	if _, err := os.Stat(filepath.Join(authDir, "lease-marker.txt")); !os.IsNotExist(err) {
		t.Fatalf("bash completed its work after the lease expired")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("lease supervision took too long: %s", elapsed)
	}
	select {
	case res := <-resultCh:
		if res.TerminatedNormally || res.ExitCode != nil {
			t.Fatalf("expected abnormal null-exitcode result, got %+v", res)
		}
		if res.AbnormalReason != "execution_lease_expired" {
			t.Fatalf("expected execution_lease_expired reason, got %q", res.AbnormalReason)
		}
	default:
		t.Fatalf("expected an abnormal result to be submitted")
	}
}

// F06: the encoded envelope, not just the raw stream bytes, must fit the
// server transport budget while preserving the terminal outcome.
func TestDaemonProgramRunnerResultFitsTransportBudget(t *testing.T) {
	authDir := makeProgramTempDir(t)
	script := "printf '<%.0s' $(seq 1 65536)\nexit 7"
	shaHex, err := programsecret.ValidateScript(script)
	if err != nil {
		t.Fatalf("validate script: %v", err)
	}
	ref, fp := makeLocalDirRef(t, "daemon-fix-budget", authDir, "in_place")

	resultCh := make(chan SubmitProgramRunResultPayload, 1)
	var bodyBytes atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/program-runs/run-budget/start":
			_ = json.NewEncoder(w).Encode(StartProgramRunAck{
				RunID:               "run-budget",
				State:               "running",
				StartedAt:           time.Now().UTC().Format(time.RFC3339Nano),
				LeaseExpiresAt:      time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
				ExecutionDeadlineAt: time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
		case "/api/daemon/program-runs/run-budget/heartbeat":
			_ = json.NewEncoder(w).Encode(HeartbeatProgramRunAck{RunID: "run-budget", Active: true})
		case "/api/daemon/program-runs/run-budget/result":
			body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, programsecret.MaxResultBodyBytes))
			if int64(len(body)) > programsecret.MaxResultBodyBytes {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			bodyBytes.Store(int64(len(body)))
			var payload SubmitProgramRunResultPayload
			_ = json.Unmarshal(body, &payload)
			select {
			case resultCh <- payload:
			default:
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		ServerBaseURL:            srv.URL,
		DaemonID:                 "daemon-fix-budget",
		WorkspacesRoot:           t.TempDir(),
		ProgramBashEnabled:       true,
		ProgramAuthorizedDirs:    []string{authDir},
		ProgramHeartbeatInterval: 200 * time.Millisecond,
		ProgramExecTimeout:       30 * time.Second,
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.client.SetToken("test-token")

	d.executeClaimedProgramRun(t.Context(), &ClaimedProgramRun{
		RunID:               "run-budget",
		WorkspaceID:         "ws-1",
		SourceSHA256:        shaHex,
		ResourceType:        "local_directory",
		ResourceRef:         ref,
		ResourceFingerprint: fp,
		DaemonID:            "daemon-fix-budget",
		ClaimID:             "claim-budget",
		LeaseToken:          "lease-token-budget",
		Script:              script,
	})

	select {
	case res := <-resultCh:
		if !res.TerminatedNormally || res.ExitCode == nil || *res.ExitCode != 7 {
			t.Fatalf("terminal outcome must survive bounding, got %+v", res)
		}
		if !res.StdoutTruncated {
			t.Fatalf("an oversized encoded stream must be marked truncated")
		}
		if !strings.HasPrefix(res.Stdout, "<") || len(res.Stdout) == 0 {
			t.Fatalf("unexpected bounded stdout: %q", res.Stdout)
		}
	default:
		t.Fatalf("result was never delivered within the transport budget")
	}
	if got := bodyBytes.Load(); got <= 0 || got > programsecret.MaxResultBodyBytes {
		t.Fatalf("result body size %d outside the transport budget", got)
	}
}

func TestFitProgramResultPayloadBoundsEncodedEnvelope(t *testing.T) {
	exitSeven := 7
	payload := SubmitProgramRunResultPayload{
		WorkspaceID:        "ws-1",
		DaemonID:           "daemon-1",
		ClaimID:            "claim-1",
		LeaseToken:         "lease-1",
		Stdout:             strings.Repeat("<", programsecret.MaxStreamBytes),
		Stderr:             strings.Repeat("&", programsecret.MaxStreamBytes),
		ExitCode:           &exitSeven,
		TerminatedNormally: true,
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if len(raw) <= programsecret.MaxResultBodyBytes {
		t.Fatalf("fixture must exceed the transport budget before fitting, got %d bytes", len(raw))
	}

	fitted := fitProgramResultPayload(payload, programsecret.MaxResultBodyBytes)
	encoded, err := json.Marshal(fitted)
	if err != nil {
		t.Fatalf("marshal fitted payload: %v", err)
	}
	if len(encoded) > programsecret.MaxResultBodyBytes {
		t.Fatalf("fitted payload still exceeds budget: %d bytes", len(encoded))
	}
	if fitted.ExitCode == nil || *fitted.ExitCode != 7 || !fitted.TerminatedNormally {
		t.Fatalf("fitting must preserve the terminal outcome, got %+v", fitted)
	}
	if !fitted.StdoutTruncated || !fitted.StderrTruncated {
		t.Fatalf("trimmed streams must be marked truncated, got %+v", fitted)
	}
	for _, s := range []string{fitted.Stdout, fitted.Stderr} {
		if s == "" || strings.ContainsRune(s, 0xFFFD) {
			t.Fatalf("trimmed stream must stay valid and non-empty, got %q", s)
		}
	}

	small := SubmitProgramRunResultPayload{WorkspaceID: "ws-1", Stdout: "ok", ExitCode: &exitSeven, TerminatedNormally: true}
	if got := fitProgramResultPayload(small, programsecret.MaxResultBodyBytes); got.Stdout != "ok" || got.StdoutTruncated {
		t.Fatalf("a payload that already fits must be unchanged, got %+v", got)
	}
}

// F02 (AC07/11): before spawning Bash, the daemon must verify that the start
// receipt belongs to the requested Run, reports state == "running", and grants
// a live lease and execution deadline. Empty state, missing Run ID, wrong Run
// ID, non-running state, and expired deadlines must fail closed without writing
// any marker; a valid receipt must still execute Bash normally.
func TestDaemonProgramRunnerStartReceiptValidation(t *testing.T) {
	now := time.Now().UTC()
	futureLease := now.Add(time.Minute).Format(time.RFC3339Nano)
	futureDeadline := now.Add(5 * time.Minute).Format(time.RFC3339Nano)
	pastDeadline := now.Add(-time.Second).Format(time.RFC3339Nano)

	cases := []struct {
		name       string
		runID      string
		ack        StartProgramRunAck
		wantLaunch bool
	}{
		{
			name:  "empty_state_rejected",
			runID: "run-f02-empty-state",
			ack: StartProgramRunAck{
				RunID:               "run-f02-empty-state",
				State:               "",
				StartedAt:           now.Format(time.RFC3339Nano),
				LeaseExpiresAt:      futureLease,
				ExecutionDeadlineAt: futureDeadline,
			},
			wantLaunch: false,
		},
		{
			name:  "non_running_state_rejected",
			runID: "run-f02-non-running",
			ack: StartProgramRunAck{
				RunID:               "run-f02-non-running",
				State:               "queued",
				StartedAt:           now.Format(time.RFC3339Nano),
				LeaseExpiresAt:      futureLease,
				ExecutionDeadlineAt: futureDeadline,
			},
			wantLaunch: false,
		},
		{
			name:  "missing_run_id_rejected",
			runID: "run-f02-missing-id",
			ack: StartProgramRunAck{
				RunID:               "",
				State:               "running",
				StartedAt:           now.Format(time.RFC3339Nano),
				LeaseExpiresAt:      futureLease,
				ExecutionDeadlineAt: futureDeadline,
			},
			wantLaunch: false,
		},
		{
			name:  "wrong_run_id_rejected",
			runID: "run-f02-expected-id",
			ack: StartProgramRunAck{
				RunID:               "run-f02-different-id",
				State:               "running",
				StartedAt:           now.Format(time.RFC3339Nano),
				LeaseExpiresAt:      futureLease,
				ExecutionDeadlineAt: futureDeadline,
			},
			wantLaunch: false,
		},
		{
			name:  "expired_execution_deadline_rejected",
			runID: "run-f02-expired-deadline",
			ack: StartProgramRunAck{
				RunID:               "run-f02-expired-deadline",
				State:               "running",
				StartedAt:           now.Format(time.RFC3339Nano),
				LeaseExpiresAt:      futureLease,
				ExecutionDeadlineAt: pastDeadline,
			},
			wantLaunch: false,
		},
		{
			name:  "valid_receipt_launches_bash",
			runID: "run-f02-valid",
			ack: StartProgramRunAck{
				RunID:               "run-f02-valid",
				State:               "running",
				StartedAt:           now.Format(time.RFC3339Nano),
				LeaseExpiresAt:      futureLease,
				ExecutionDeadlineAt: futureDeadline,
			},
			wantLaunch: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			authDir := makeProgramTempDir(t)
			markerFile := "f02-marker.txt"
			script := "echo " + tc.runID + " > " + markerFile + "\nexit 0"
			shaHex, err := programsecret.ValidateScript(script)
			if err != nil {
				t.Fatalf("validate script: %v", err)
			}
			daemonID := "daemon-f02-" + tc.name
			ref, fp := makeLocalDirRef(t, daemonID, authDir, "in_place")

			var startCalls atomic.Int32
			resultCh := make(chan SubmitProgramRunResultPayload, 1)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/daemon/program-runs/" + tc.runID + "/start":
					startCalls.Add(1)
					_ = json.NewEncoder(w).Encode(tc.ack)
				case "/api/daemon/program-runs/" + tc.runID + "/heartbeat":
					_ = json.NewEncoder(w).Encode(HeartbeatProgramRunAck{RunID: tc.runID, Active: true})
				case "/api/daemon/program-runs/" + tc.runID + "/result":
					var payload SubmitProgramRunResultPayload
					_ = json.NewDecoder(r.Body).Decode(&payload)
					select {
					case resultCh <- payload:
					default:
					}
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			cfg := Config{
				ServerBaseURL:            srv.URL,
				DaemonID:                 daemonID,
				WorkspacesRoot:           t.TempDir(),
				ProgramBashEnabled:       true,
				ProgramAuthorizedDirs:    []string{authDir},
				ProgramHeartbeatInterval: 200 * time.Millisecond,
				ProgramExecTimeout:       30 * time.Second,
			}
			d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			d.client.SetToken("test-token")

			d.executeClaimedProgramRun(t.Context(), &ClaimedProgramRun{
				RunID:               tc.runID,
				WorkspaceID:         "ws-1",
				SourceSHA256:        shaHex,
				ResourceType:        "local_directory",
				ResourceRef:         ref,
				ResourceFingerprint: fp,
				DaemonID:            daemonID,
				ClaimID:             "claim-" + tc.runID,
				LeaseToken:          "lease-token-" + tc.runID,
				Script:              script,
			})

			if startCalls.Load() != 1 {
				t.Fatalf("expected exactly one start call, got %d", startCalls.Load())
			}

			markerPath := filepath.Join(authDir, markerFile)
			markerBytes, statErr := os.ReadFile(markerPath)
			if tc.wantLaunch {
				if statErr != nil {
					t.Fatalf("valid start receipt must launch bash and write marker: %v", statErr)
				}
				if strings.TrimSpace(string(markerBytes)) != tc.runID {
					t.Fatalf("unexpected marker content %q, want %q", string(markerBytes), tc.runID)
				}
				select {
				case res := <-resultCh:
					if !res.TerminatedNormally || res.ExitCode == nil || *res.ExitCode != 0 {
						t.Fatalf("valid receipt must submit exit 0 result, got %+v", res)
					}
				default:
					t.Fatalf("valid receipt must submit a result")
				}
				return
			}

			if !os.IsNotExist(statErr) {
				t.Fatalf("invalid start receipt (%s) must not launch bash; marker file exists with %q", tc.name, string(markerBytes))
			}
			select {
			case payload := <-resultCh:
				t.Fatalf("invalid start receipt (%s) must not submit a result, got %+v", tc.name, payload)
			default:
			}
		})
	}
}
