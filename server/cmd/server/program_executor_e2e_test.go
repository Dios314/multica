package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/datakey"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
)

func newE2EProgramCodec(t *testing.T) *programsecret.Codec {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kr, err := datakey.NewStaticKeyring(map[uint32][]byte{1: key})
	if err != nil {
		t.Fatalf("NewStaticKeyring: %v", err)
	}
	return programsecret.NewCodec(kr)
}

// TestProgramExecutorRealDaemonBashCLIMCPE2E verifies AC06, AC07, AC09, AC10,
// AC11, AC12, AC13, AC14, and AC15 end-to-end against a real isolated HTTP
// server, real PostgreSQL database, real embedded Bash-only CLI daemon (zero AI
// providers, zero model credentials, zero agent_runtime rows), real Bash
// execution in a disposable project directory, real `multica program` CLI, and
// real Public MCP tools.
func TestProgramExecutorRealDaemonBashCLIMCPE2E(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}

	// Scrub any model provider credentials from this test process environment so
	// we guarantee zero model access.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	ctx := t.Context()
	fx := dbfx.New(testPool, testWorkspaceID, testUserID)
	wsSlug := "prog-e2e-" + uuid.NewString()[:8]
	wsID := fx.Workspace(t, "Program E2E Workspace", wsSlug)
	ownerID := fx.User(t, "E2E Owner", "e2e-owner-"+uuid.NewString()+"@example.test")
	outsiderID := fx.User(t, "E2E Outsider", "e2e-outsider-"+uuid.NewString()+"@example.test")
	fx.Member(t, wsID, ownerID, "owner")
	fx.Member(t, wsID, outsiderID, "member")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM mcp_call_log WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id = $1`, wsID)
	})

	// Create disposable authorized project directory with fixture file.
	projectDir := t.TempDir()
	projectDirReal, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(projectDir): %v", err)
	}
	unauthDir := t.TempDir()
	unauthDirReal, err := filepath.EvalSymlinks(unauthDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(unauthDir): %v", err)
	}
	fixtureToken := "FIXTURE-" + uuid.NewString()
	if err := os.WriteFile(filepath.Join(projectDirReal, "fixture.txt"), []byte(fixtureToken), 0o600); err != nil {
		t.Fatalf("write fixture.txt: %v", err)
	}

	daemonID := "e2e-bash-daemon-" + uuid.NewString()[:8]
	fx.WorkspaceID = wsID
	projID := fx.Project(t, "E2E Private Project", dbfx.Cols{"visibility": "private"})
	fx.InsertNoID(t, "project_member", dbfx.Cols{"workspace_id": wsID, "project_id": projID, "user_id": ownerID}, "project_id = $1 AND user_id = $2", projID, ownerID)

	authResID := fx.Insert(t, "project_resource", dbfx.Cols{
		"project_id":    projID,
		"workspace_id":  wsID,
		"resource_type": "local_directory",
		"resource_ref":  dbfx.Raw(fmt.Sprintf(`'{"daemon_id":%q,"local_path":%q,"execution_mode":"in_place"}'::jsonb`, daemonID, projectDirReal)),
	})
	unauthResID := fx.Insert(t, "project_resource", dbfx.Cols{
		"project_id":    projID,
		"workspace_id":  wsID,
		"resource_type": "local_directory",
		"resource_ref":  dbfx.Raw(fmt.Sprintf(`'{"daemon_id":%q,"local_path":%q,"execution_mode":"in_place"}'::jsonb`, daemonID, unauthDirReal)),
	})

	// Boot real isolated HTTP server with ProgramSecrets and request instrumentation
	// proving zero Agent task endpoints are ever invoked.
	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{
		ProgramSecrets: newE2EProgramCodec(t),
	})
	var agentTaskClaimCalls atomic.Int64
	instrumented := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") || strings.Contains(r.URL.Path, "/api/daemon/claim") {
			agentTaskClaimCalls.Add(1)
		}
		router.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(instrumented)
	t.Cleanup(srv.Close)

	ownerPAT := mintScopedPATDirect(t, ownerID, nil, "")
	outsiderPAT := mintScopedPATDirect(t, outsiderID, nil, "")
	mcpRWToken := mintScopedPATDirect(t, ownerID, []string{auth.PATScopeMCPRead, auth.PATScopeMCPWrite}, wsID)
	mcpROToken := mintScopedPATDirect(t, ownerID, []string{auth.PATScopeMCPRead}, wsID)

	// Preserve host Go module/build caches before overriding HOME so `go build`
	// reuses cached modules and never writes read-only module files into t.TempDir().
	if out, err := exec.Command("go", "env", "GOMODCACHE").Output(); err == nil {
		if mc := strings.TrimSpace(string(out)); mc != "" {
			t.Setenv("GOMODCACHE", mc)
		}
	}
	if out, err := exec.Command("go", "env", "GOCACHE").Output(); err == nil {
		if gc := strings.TrimSpace(string(out)); gc != "" {
			t.Setenv("GOCACHE", gc)
		}
	}

	// Configure a fresh isolated CLI profile + daemon config (ZERO AI providers!).
	// Clear any host/agent runtime MULTICA_* env vars so the embedded daemon and
	// CLI talk exclusively to this test's isolated server and temp profile.
	daemonHome := t.TempDir()
	t.Setenv("HOME", daemonHome)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_TOKEN", "")
	t.Setenv("MULTICA_SERVER_URL", "")
	t.Setenv("MULTICA_WORKSPACE_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_AGENT_ID", "")
	cfgDir := filepath.Join(daemonHome, ".multica")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir .multica: %v", err)
	}
	cliCfgBytes, _ := json.Marshal(map[string]any{
		"server_url":   srv.URL,
		"token":        ownerPAT,
		"workspace_id": wsID,
	})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cliCfgBytes, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	// Start the REAL embedded daemon with zero AI agents and zero agent runtimes.
	dCfg := daemon.Config{
		ServerBaseURL:            srv.URL,
		DaemonID:                 daemonID,
		DeviceName:               "e2e-bash-only-host",
		WorkspacesRoot:           t.TempDir(),
		HealthPort:               0, // ephemeral loopback listener
		MaxConcurrentTasks:       4,
		PollInterval:             100 * time.Millisecond,
		WSClaimPollInterval:      5 * time.Second,
		HeartbeatInterval:        10 * time.Second,
		AutoUpdateEnabled:        false,
		AutoReloadEnabled:        false,
		GCEnabled:                false,
		Agents:                   map[string]daemon.AgentEntry{}, // ZERO AI providers!
		ProgramBashEnabled:       true,
		ProgramAuthorizedDirs:    []string{projectDirReal},
		ProgramPollInterval:      40 * time.Millisecond,
		ProgramHeartbeatInterval: 80 * time.Millisecond,
		ProgramExecTimeout:       30 * time.Second,
		ProgramVisibility:        "private",
	}
	d := daemon.New(dCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dCtx, dCancel := context.WithCancel(context.Background())
	dDone := make(chan error, 1)
	go func() {
		dDone <- d.Run(dCtx)
	}()
	t.Cleanup(func() {
		dCancel()
		select {
		case <-dDone:
		case <-time.After(10 * time.Second):
			t.Errorf("embedded daemon did not stop cleanly within 10s")
		}
	})

	// Wait for embedded daemon to register its Bash capability in PostgreSQL.
	regDeadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case runErr := <-dDone:
			t.Fatalf("embedded daemon exited prematurely before registering: %v", runErr)
		default:
		}
		var bashOK bool
		err := testPool.QueryRow(ctx, `SELECT bash_supported FROM program_daemon WHERE workspace_id = $1 AND daemon_id = $2`, wsID, daemonID).Scan(&bashOK)
		if err == nil && bashOK {
			break
		}
		if time.Now().After(regDeadline) {
			t.Fatalf("embedded daemon did not register program capability in time: err=%v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Verify ZERO agent_runtime rows were created for this Bash-only daemon!
	var runtimeCount int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM agent_runtime WHERE workspace_id = $1`, wsID).Scan(&runtimeCount); err != nil {
		t.Fatalf("count agent_runtime: %v", err)
	}
	if runtimeCount != 0 {
		t.Fatalf("expected 0 agent_runtime rows for Bash-only daemon, got %d", runtimeCount)
	}

	// Helper for HTTP API calls.
	apiCall := func(token, method, path string, body any) (int, map[string]any, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Workspace-ID", wsID)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return resp.StatusCode, m, raw
	}

	// Helper for Public MCP calls.
	mcpCall := func(token string, rpcBody map[string]any) (int, map[string]any, bool) {
		t.Helper()
		b, _ := json.Marshal(rpcBody)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/w/"+wsSlug+"/mcp", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("new mcp req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("mcp call: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, nil, true
		}
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		_ = json.Unmarshal(raw, &env)
		if len(env.Result.Content) == 0 {
			return resp.StatusCode, nil, env.Result.IsError
		}
		if env.Result.IsError {
			return resp.StatusCode, map[string]any{"error": env.Result.Content[0].Text}, true
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(env.Result.Content[0].Text), &out)
		return resp.StatusCode, out, false
	}

	waitForTerminalRun := func(runID string) map[string]any {
		t.Helper()
		dl := time.Now().Add(15 * time.Second)
		for {
			code, m, _ := apiCall(ownerPAT, http.MethodGet, "/api/program-runs/"+runID, nil)
			if code == http.StatusOK {
				st, _ := m["state"].(string)
				if st == "succeeded" || st == "failed" || st == "cancelled" || st == "expired" {
					return m
				}
			}
			if time.Now().After(dl) {
				t.Fatalf("timed out waiting for run %s to finish; last=%v", runID, m)
			}
			time.Sleep(40 * time.Millisecond)
		}
	}

	// Build the real `multica` CLI binary into a temp dir for Task 5.1 / AC14 verification.
	cliBin := filepath.Join(t.TempDir(), "multica-e2e")
	buildCmd := exec.Command("go", "build", "-mod=readonly", "-o", cliBin, "../multica")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build multica CLI: %v\n%s", err, string(out))
	}
	runCLI := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, cliBin, args...)
		// Run in isolated daemonHome so CLI never picks up any parent directory's
		// agent-task marker file.
		cmd.Dir = daemonHome
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + daemonHome,
			"MULTICA_SERVER_URL=" + srv.URL,
			"MULTICA_WORKSPACE_ID=" + wsID,
			"MULTICA_TOKEN=" + ownerPAT,
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// ── 1. AC09 + AC10 + AC14: Create via real CLI --file, run via CLI, execute REAL Bash via embedded daemon, verify marker file + redacted stdout + reconnect query + MCP consistency ──
	markerName := "marker-" + uuid.NewString() + ".txt"
	scriptV1 := fmt.Sprintf(`set -euo pipefail
val="$(cat fixture.txt)"
echo "V1_OK:${val}"
echo "leak=ghp_0123456789abcdef0123456789abcdef0123"
echo "stderr_v1" >&2
printf '%%s' "${val}" > %q
`, markerName)
	scriptFile := filepath.Join(t.TempDir(), "v1.sh")
	if err := os.WriteFile(scriptFile, []byte(scriptV1), 0o600); err != nil {
		t.Fatalf("write v1.sh: %v", err)
	}

	cliCreateOut, err := runCLI("program", "create", "--name", "e2e-real-bash", "--file", scriptFile, "--output", "json")
	if err != nil {
		t.Fatalf("CLI program create failed: %v\n%s", err, cliCreateOut)
	}
	var createdProg map[string]any
	if err := json.Unmarshal([]byte(cliCreateOut), &createdProg); err != nil {
		t.Fatalf("parse CLI create output: %v\n%s", err, cliCreateOut)
	}
	progID := createdProg["id"].(string)

	cliRunOut, err := runCLI("program", "run", progID, "--project-id", projID, "--project-resource-id", authResID, "--idempotency-key", "e2e-cli-run-1", "--output", "json")
	if err != nil {
		t.Fatalf("CLI program run failed: %v\n%s", err, cliRunOut)
	}
	var startedRun map[string]any
	if err := json.Unmarshal([]byte(cliRunOut), &startedRun); err != nil {
		t.Fatalf("parse CLI run output: %v\n%s", err, cliRunOut)
	}
	run1ID := startedRun["id"].(string)

	runResultMap := func(m map[string]any) map[string]any {
		if r, ok := m["result"].(map[string]any); ok {
			return r
		}
		return map[string]any{}
	}

	run1Final := waitForTerminalRun(run1ID)
	run1Res := runResultMap(run1Final)
	if run1Final["state"] != "succeeded" || run1Res["exitcode"] != float64(0) {
		t.Fatalf("real Bash run1 did not succeed: %+v", run1Final)
	}
	if !strings.Contains(fmt.Sprintf("%v", run1Res["stdout"]), "V1_OK:"+fixtureToken) {
		t.Fatalf("run1 stdout missing fixture read: %q", run1Res["stdout"])
	}
	if strings.Contains(fmt.Sprintf("%v", run1Res["stdout"]), "ghp_012345") {
		t.Fatalf("run1 stdout leaked secret: %q", run1Res["stdout"])
	}
	if !strings.Contains(fmt.Sprintf("%v", run1Res["stderr"]), "stderr_v1") {
		t.Fatalf("run1 stderr missing expected line: %q", run1Res["stderr"])
	}
	markerBytes, err := os.ReadFile(filepath.Join(projectDirReal, markerName))
	if err != nil || string(markerBytes) != fixtureToken {
		t.Fatalf("real Bash marker file mismatch: err=%v got=%q want=%q", err, string(markerBytes), fixtureToken)
	}

	// Reconnect query via CLI `multica program result` AND Public MCP `get_program_run` must return identical persisted Run ID and result!
	cliResOut, err := runCLI("program", "result", run1ID, "--output", "json")
	if err != nil {
		t.Fatalf("CLI program result failed: %v\n%s", err, cliResOut)
	}
	var cliRunRes map[string]any
	_ = json.Unmarshal([]byte(cliResOut), &cliRunRes)
	if cliRunRes["id"] != run1ID || cliRunRes["state"] != "succeeded" || runResultMap(cliRunRes)["exitcode"] != float64(0) {
		t.Fatalf("CLI result mismatch: %+v", cliRunRes)
	}
	_, mcpRunRes, mcpErr := mcpCall(mcpROToken, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "get_program_run", "arguments": map[string]any{"run_id": run1ID}},
	})
	if mcpErr {
		t.Fatalf("MCP get_program_run failed: %v", mcpRunRes)
	}
	mcpRunObj := mcpRunRes["run"].(map[string]any)
	if mcpRunObj["id"] != run1ID || mcpRunObj["state"] != "succeeded" || runResultMap(mcpRunObj)["exitcode"] != float64(0) {
		t.Fatalf("MCP result mismatch: %+v", mcpRunObj)
	}

	// ── 2. AC14: Public MCP read-only scope hides/denies write tools; write scope can update/run/cancel ──
	_, roBlocked, roIsErr := mcpCall(mcpROToken, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "run_program", "arguments": map[string]any{"program_id": progID, "project_id": projID}},
	})
	if !roIsErr || !strings.Contains(fmt.Sprintf("%v", roBlocked["error"]), "mcp:write") {
		t.Fatalf("read-only MCP token should be denied run_program, got err=%v payload=%v", roIsErr, roBlocked)
	}

	// ── 3. AC06 + AC10: Update Program to v2 (non-zero exit 9) via MCP and verify real Bash returns failed + exitcode=9 ──
	_, updPayload, updErr := mcpCall(mcpRWToken, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name": "update_program",
			"arguments": map[string]any{
				"program_id":        progID,
				"expected_revision": 1,
				"script":            "echo V2_NONZERO_START\nexit 9\n",
			},
		},
	})
	if updErr {
		t.Fatalf("MCP update_program failed: %v", updPayload)
	}
	_, run2Payload, run2Err := mcpCall(mcpRWToken, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name": "run_program",
			"arguments": map[string]any{
				"program_id":          progID,
				"project_id":          projID,
				"project_resource_id": authResID,
				"idempotency_key":     "e2e-mcp-run-2",
			},
		},
	})
	if run2Err {
		t.Fatalf("MCP run_program failed: %v", run2Payload)
	}
	run2ID := run2Payload["run"].(map[string]any)["id"].(string)
	run2Final := waitForTerminalRun(run2ID)
	if run2Final["state"] != "failed" || runResultMap(run2Final)["exitcode"] != float64(9) || run2Final["program_version"] != float64(2) {
		t.Fatalf("expected failed v2 exitcode=9, got %+v", run2Final)
	}

	// ── 4. AC12: Live mid-run cancellation kills real Bash process tree & settles as cancelled with exitcode: null ──
	pidFile := filepath.Join(projectDirReal, "cancel-child.pid")
	_, cancelProgPayload, cpErr := mcpCall(mcpRWToken, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{
			"name": "create_program",
			"arguments": map[string]any{
				"name":   "e2e-cancellable",
				"script": fmt.Sprintf("sleep 60 &\necho $! > %q\nwait\n", pidFile),
			},
		},
	})
	if cpErr {
		t.Fatalf("create cancellable program failed: %v", cancelProgPayload)
	}
	cancelProgID := cancelProgPayload["program"].(map[string]any)["id"].(string)
	_, run3Payload, run3Err := mcpCall(mcpRWToken, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{
			"name": "run_program",
			"arguments": map[string]any{
				"program_id":          cancelProgID,
				"project_id":          projID,
				"project_resource_id": authResID,
				"idempotency_key":     "e2e-mcp-run-3",
			},
		},
	})
	if run3Err {
		t.Fatalf("run cancellable program failed: %v", run3Payload)
	}
	run3ID := run3Payload["run"].(map[string]any)["id"].(string)

	// Wait until grandchild sleep PID appears on disk (proving Bash is actively running!).
	var childPID int
	pidDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(pidDeadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, pErr := strconv.Atoi(strings.TrimSpace(string(b))); pErr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatalf("cancellable Bash grandchild did not start in time")
	}

	// Cancel mid-run via MCP!
	_, cancelResp, cancelErr := mcpCall(mcpRWToken, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "cancel_program_run", "arguments": map[string]any{"run_id": run3ID}},
	})
	if cancelErr {
		t.Fatalf("cancel_program_run failed: %v", cancelResp)
	}

	run3Final := waitForTerminalRun(run3ID)
	if run3Final["state"] != "cancelled" || runResultMap(run3Final)["exitcode"] != nil {
		t.Fatalf("expected cancelled with null exitcode, got %+v", run3Final)
	}
	// Verify CLI `result` also prints explicit JSON `null` for exitcode.
	cliCancelOut, err := runCLI("program", "result", run3ID, "--output", "json")
	if err != nil || !strings.Contains(cliCancelOut, `"exitcode": null`) {
		t.Fatalf("CLI result missing explicit null exitcode: err=%v out=%s", err, cliCancelOut)
	}
	// Verify grandchild process was terminated by process-tree cleanup.
	killDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := syscall.Kill(childPID, 0); err == nil {
		t.Fatalf("grandchild sleep PID %d survived live cancellation!", childPID)
	}

	// ── 5. AC04 & AC15: Denied principal, unauthorized directory, zero Agent tasks, zero downstream Issue/Comment/Autopilot rows ──
	code, _, _ := apiCall(outsiderPAT, http.MethodPost, "/api/programs/"+progID+"/runs", map[string]any{
		"project_id": projID, "project_resource_id": authResID, "idempotency_key": "e2e-outsider-run",
	})
	if code != http.StatusNotFound && code != http.StatusForbidden {
		t.Fatalf("outsider execution should be denied, got %d", code)
	}
	code, _, _ = apiCall(ownerPAT, http.MethodPost, "/api/programs/"+progID+"/runs", map[string]any{
		"project_id": projID, "project_resource_id": unauthResID, "idempotency_key": "e2e-unauth-run",
	})
	if code != http.StatusForbidden {
		t.Fatalf("unauthorized directory should be 403, got %d", code)
	}

	if agentTaskClaimCalls.Load() != 0 {
		t.Fatalf("expected 0 agent task claim calls on Bash-only daemon, got %d", agentTaskClaimCalls.Load())
	}
	for _, check := range []struct {
		name  string
		query string
	}{
		{"agent_runtime", "SELECT count(*) FROM agent_runtime WHERE workspace_id = $1"},
		{"agent_task_queue", "SELECT count(*) FROM agent_task_queue t WHERE EXISTS (SELECT 1 FROM agent a WHERE a.id = t.agent_id AND a.workspace_id = $1) OR EXISTS (SELECT 1 FROM issue i WHERE i.id = t.issue_id AND i.workspace_id = $1) OR EXISTS (SELECT 1 FROM chat_session cs WHERE cs.id = t.chat_session_id AND cs.workspace_id = $1)"},
		{"chat_session", "SELECT count(*) FROM chat_session WHERE workspace_id = $1"},
		{"issue", "SELECT count(*) FROM issue WHERE workspace_id = $1"},
		{"comment", "SELECT count(*) FROM comment WHERE workspace_id = $1"},
		{"autopilot_run", "SELECT count(*) FROM autopilot_run ar JOIN autopilot a ON a.id = ar.autopilot_id WHERE a.workspace_id = $1"},
	} {
		var cnt int
		if err := testPool.QueryRow(ctx, check.query, wsID).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", check.name, err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 %s rows created by manual Program execution, got %d", check.name, cnt)
		}
	}

	// Verify MCP audit log scrubbed sensitive script/output.
	var leakedLogs int
	if err := testPool.QueryRow(ctx, `
		SELECT count(*) FROM mcp_call_log
		WHERE workspace_id = $1
		  AND (summary LIKE '%V2_NONZERO_START%' OR summary LIKE '%ghp_%' OR error_message LIKE '%ghp_%')
	`, wsID).Scan(&leakedLogs); err != nil {
		t.Fatalf("query mcp_call_log: %v", err)
	}
	if leakedLogs != 0 {
		t.Fatalf("found %d mcp_call_log entries leaking script/secret text", leakedLogs)
	}
}
