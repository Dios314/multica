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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/datakey"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/programsecret"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// programIssueE2EEnv is one isolated server + real embedded Bash-only daemon +
// disposable project directory for Issue-triggered Program runs.
type programIssueE2EEnv struct {
	t            *testing.T
	ctx          context.Context
	wsID         string
	wsSlug       string
	ownerID      string
	outsiderID   string
	ownerPAT     string
	outsiderPAT  string
	mcpRWToken   string
	mcpROToken   string
	projID       string
	authResID    string
	daemonID     string
	projectDir   string
	fixtureToken string
	cliBin       string
	daemonHome   string
	claimCalls   *atomic.Int64
	srv          *httptest.Server
	// h is the handler behind srv, so a test can drive an occurrence that the
	// public ingress would only enqueue for a worker.
	h *handler.Handler
	// The embedded Bash-only daemon, restartable so a test can re-verify
	// persisted values after the machine reconnects.
	daemonCfg    daemon.Config
	daemonCancel context.CancelFunc
	daemonDone   chan error
}

func newProgramIssueE2EEnv(t *testing.T) *programIssueE2EEnv {
	t.Helper()
	if testPool == nil {
		t.Skip("no database connection")
	}
	// Prove zero model access: no provider credential may reach the process.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	ctx := t.Context()
	fx := dbfx.New(testPool, testWorkspaceID, testUserID)
	wsSlug := "prog-issue-e2e-" + uuid.NewString()[:8]
	wsID := fx.Workspace(t, "Program Issue E2E Workspace", wsSlug)
	ownerID := fx.User(t, "Issue E2E Owner", "issue-e2e-owner-"+uuid.NewString()+"@example.test")
	outsiderID := fx.User(t, "Issue E2E Outsider", "issue-e2e-outsider-"+uuid.NewString()+"@example.test")
	fx.Member(t, wsID, ownerID, "owner")
	fx.Member(t, wsID, outsiderID, "member")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM comment WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM mcp_call_log WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id = $1`, wsID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id = $1`, wsID)
	})

	projectDir := t.TempDir()
	projectDirReal, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(projectDir): %v", err)
	}
	fixtureToken := "ISSUE-FIXTURE-" + uuid.NewString()
	if err := os.WriteFile(filepath.Join(projectDirReal, "fixture.txt"), []byte(fixtureToken), 0o600); err != nil {
		t.Fatalf("write fixture.txt: %v", err)
	}

	daemonID := "issue-e2e-bash-daemon-" + uuid.NewString()[:8]
	fx.WorkspaceID = wsID
	projID := fx.Project(t, "Issue E2E Private Project", dbfx.Cols{"visibility": "private"})
	fx.InsertNoID(t, "project_member", dbfx.Cols{"workspace_id": wsID, "project_id": projID, "user_id": ownerID}, "project_id = $1 AND user_id = $2", projID, ownerID)
	authResID := fx.Insert(t, "project_resource", dbfx.Cols{
		"project_id":    projID,
		"workspace_id":  wsID,
		"resource_type": "local_directory",
		"resource_ref":  dbfx.Raw(fmt.Sprintf(`'{"daemon_id":%q,"local_path":%q,"execution_mode":"in_place"}'::jsonb`, daemonID, projectDirReal)),
	})

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kr, err := datakey.NewStaticKeyring(map[uint32][]byte{1: key})
	if err != nil {
		t.Fatalf("NewStaticKeyring: %v", err)
	}
	bus := events.New()
	router, h := NewRouterWithOptions(testPool, realtime.NewHub(), bus, analytics.NoopClient{}, nil, RouterOptions{
		ProgramSecrets: programsecret.NewCodec(kr),
	})
	// The real server records issue activity from the event bus; wire the same
	// listeners so a test can assert on the activity log.
	registerActivityListeners(bus, db.New(testPool))
	claimCalls := &atomic.Int64{}
	instrumented := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tasks/claim") || strings.Contains(r.URL.Path, "/api/daemon/claim") {
			claimCalls.Add(1)
		}
		router.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(instrumented)
	t.Cleanup(srv.Close)

	env := &programIssueE2EEnv{
		t:            t,
		ctx:          ctx,
		wsID:         wsID,
		wsSlug:       wsSlug,
		ownerID:      ownerID,
		outsiderID:   outsiderID,
		ownerPAT:     mintScopedPATDirect(t, ownerID, nil, ""),
		outsiderPAT:  mintScopedPATDirect(t, outsiderID, nil, ""),
		mcpRWToken:   mintScopedPATDirect(t, ownerID, []string{auth.PATScopeMCPRead, auth.PATScopeMCPWrite}, wsID),
		mcpROToken:   mintScopedPATDirect(t, ownerID, []string{auth.PATScopeMCPRead}, wsID),
		projID:       projID,
		authResID:    authResID,
		daemonID:     daemonID,
		projectDir:   projectDirReal,
		fixtureToken: fixtureToken,
		claimCalls:   claimCalls,
		srv:          srv,
		h:            h,
	}

	// Preserve host Go caches before overriding HOME so `go build` reuses them.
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

	daemonHome := t.TempDir()
	env.daemonHome = daemonHome
	t.Setenv("HOME", daemonHome)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_TOKEN", "")
	t.Setenv("MULTICA_SERVER_URL", "")
	t.Setenv("MULTICA_WORKSPACE_ID", "")
	cfgDir := filepath.Join(daemonHome, ".multica")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir .multica: %v", err)
	}
	cliCfgBytes, _ := json.Marshal(map[string]any{
		"server_url":   srv.URL,
		"token":        env.ownerPAT,
		"workspace_id": wsID,
	})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cliCfgBytes, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	dCfg := daemon.Config{
		ServerBaseURL:            srv.URL,
		DaemonID:                 daemonID,
		DeviceName:               "issue-e2e-bash-only-host",
		WorkspacesRoot:           t.TempDir(),
		HealthPort:               0,
		MaxConcurrentTasks:       4,
		PollInterval:             100 * time.Millisecond,
		WSClaimPollInterval:      5 * time.Second,
		HeartbeatInterval:        10 * time.Second,
		AutoUpdateEnabled:        false,
		AutoReloadEnabled:        false,
		GCEnabled:                false,
		Agents:                   map[string]daemon.AgentEntry{},
		ProgramBashEnabled:       true,
		ProgramAuthorizedDirs:    []string{projectDirReal},
		ProgramPollInterval:      40 * time.Millisecond,
		ProgramHeartbeatInterval: 80 * time.Millisecond,
		ProgramExecTimeout:       30 * time.Second,
		ProgramVisibility:        "private",
	}
	env.daemonCfg = dCfg
	env.startDaemon()
	t.Cleanup(func() { env.stopDaemon() })

	env.cliBin = filepath.Join(t.TempDir(), "multica-issue-e2e")
	buildCmd := exec.Command("go", "build", "-mod=readonly", "-o", env.cliBin, "../multica")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build multica CLI: %v\n%s", err, string(out))
	}
	return env
}

// startDaemon runs the embedded Bash-only daemon and waits until it registers
// its Program capability.
func (e *programIssueE2EEnv) startDaemon() {
	e.t.Helper()
	d := daemon.New(e.daemonCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dCtx, dCancel := context.WithCancel(context.Background())
	dDone := make(chan error, 1)
	go func() { dDone <- d.Run(dCtx) }()
	e.daemonCancel = dCancel
	e.daemonDone = dDone

	regDeadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case runErr := <-dDone:
			e.t.Fatalf("embedded daemon exited prematurely before registering: %v", runErr)
		default:
		}
		var bashOK bool
		err := testPool.QueryRow(e.ctx, `SELECT bash_supported FROM program_daemon WHERE workspace_id = $1 AND daemon_id = $2`, e.wsID, e.daemonID).Scan(&bashOK)
		if err == nil && bashOK {
			return
		}
		if time.Now().After(regDeadline) {
			e.t.Fatalf("embedded daemon did not register program capability in time: err=%v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stopDaemon stops the embedded daemon and waits for a clean exit.
func (e *programIssueE2EEnv) stopDaemon() {
	e.t.Helper()
	if e.daemonCancel == nil {
		return
	}
	e.daemonCancel()
	select {
	case <-e.daemonDone:
	case <-time.After(10 * time.Second):
		e.t.Errorf("embedded daemon did not stop cleanly within 10s")
	}
	e.daemonCancel = nil
	e.daemonDone = nil
}

// restartDaemon reconnects the same machine: the daemon process goes away and
// a new one registers the same daemon ID.
func (e *programIssueE2EEnv) restartDaemon() {
	e.t.Helper()
	e.stopDaemon()
	e.startDaemon()
}

func (e *programIssueE2EEnv) apiCall(token, method, path string, body any) (int, map[string]any, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+path, rdr)
	if err != nil {
		e.t.Fatalf("new req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", e.wsID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, raw
}

func (e *programIssueE2EEnv) mcpCall(token string, rpcBody map[string]any) (int, map[string]any, bool) {
	e.t.Helper()
	b, _ := json.Marshal(rpcBody)
	req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.srv.URL+"/w/"+e.wsSlug+"/mcp", bytes.NewReader(b))
	if err != nil {
		e.t.Fatalf("new mcp req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", e.wsID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("mcp call: %v", err)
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

func (e *programIssueE2EEnv) mcpTool(token, name string, args map[string]any, id int) (map[string]any, bool) {
	e.t.Helper()
	_, payload, isErr := e.mcpCall(token, map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	return payload, isErr
}

// runCLI returns stdout only, so `--output json` parses; a failure carries
// stderr for diagnosis (the CLI prints its delivery notes on stderr).
func (e *programIssueE2EEnv) runCLI(args ...string) (string, error) {
	e.t.Helper()
	cmd := exec.CommandContext(e.ctx, e.cliBin, args...)
	cmd.Dir = e.daemonHome
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + e.daemonHome,
		"MULTICA_SERVER_URL=" + e.srv.URL,
		"MULTICA_WORKSPACE_ID=" + e.wsID,
		"MULTICA_TOKEN=" + e.ownerPAT,
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out) + stderr.String(), err
	}
	return string(out), nil
}

func (e *programIssueE2EEnv) createProgram(name, script string) string {
	e.t.Helper()
	code, m, raw := e.apiCall(e.ownerPAT, http.MethodPost, "/api/programs", map[string]any{
		"name": name, "script": script,
	})
	if code != http.StatusCreated {
		e.t.Fatalf("create program %s: status=%d body=%s", name, code, string(raw))
	}
	return m["id"].(string)
}

func (e *programIssueE2EEnv) updateProgramScript(programID string, expectedRevision int, script string) {
	e.t.Helper()
	code, _, raw := e.apiCall(e.ownerPAT, http.MethodPut, "/api/programs/"+programID, map[string]any{
		"expected_revision": expectedRevision, "script": script,
	})
	if code != http.StatusOK {
		e.t.Fatalf("update program %s: status=%d body=%s", programID, code, string(raw))
	}
}

func (e *programIssueE2EEnv) waitForTerminalRun(runID string) map[string]any {
	e.t.Helper()
	dl := time.Now().Add(30 * time.Second)
	var last map[string]any
	for {
		code, m, _ := e.apiCall(e.ownerPAT, http.MethodGet, "/api/program-runs/"+runID, nil)
		if code == http.StatusOK {
			last = m
			if st, _ := m["state"].(string); st == "succeeded" || st == "failed" || st == "cancelled" || st == "expired" {
				return m
			}
		}
		if time.Now().After(dl) {
			e.t.Fatalf("timed out waiting for run %s to finish; last=%v", runID, last)
		}
		time.Sleep(40 * time.Millisecond)
	}
}

// listComments reads the flat-array comment list, whose result rows carry the
// authorized three-key body plus program_id / run_id.
func (e *programIssueE2EEnv) listComments(issueID string) []map[string]any {
	e.t.Helper()
	code, _, raw := e.apiCall(e.ownerPAT, http.MethodGet, "/api/issues/"+issueID+"/comments", nil)
	if code != http.StatusOK {
		e.t.Fatalf("list comments: status=%d body=%s", code, string(raw))
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		e.t.Fatalf("parse comment list: %v body=%s", err, string(raw))
	}
	return arr
}

// resultCommentFor waits for the single published result comment of a Run.
func (e *programIssueE2EEnv) resultCommentFor(issueID, runID string) map[string]any {
	e.t.Helper()
	dl := time.Now().Add(20 * time.Second)
	for {
		for _, c := range e.listComments(issueID) {
			if pr, _ := c["program_run_id"].(string); pr == runID {
				return c
			}
		}
		if time.Now().After(dl) {
			e.t.Fatalf("no result comment published for run %s on issue %s", runID, issueID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (e *programIssueE2EEnv) countResultComments(issueID, runID string) int {
	e.t.Helper()
	n := 0
	for _, c := range e.listComments(issueID) {
		if pr, _ := c["program_run_id"].(string); pr == runID {
			n++
		}
	}
	return n
}

// markers counts the per-invocation marker files the Bash scripts write. Each
// invocation writes exactly one, so this proves "one start per admitted Run".
func (e *programIssueE2EEnv) markers() int {
	return e.markersWithPrefix("marker-")
}

func (e *programIssueE2EEnv) markersWithPrefix(prefix string) int {
	e.t.Helper()
	entries, err := os.ReadDir(e.projectDir)
	if err != nil {
		e.t.Fatalf("read project dir: %v", err)
	}
	n := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			n++
		}
	}
	return n
}

func (e *programIssueE2EEnv) countRuns() int {
	e.t.Helper()
	var n int
	if err := testPool.QueryRow(e.ctx, `SELECT count(*) FROM program_run WHERE workspace_id = $1`, e.wsID).Scan(&n); err != nil {
		e.t.Fatalf("count program_run: %v", err)
	}
	return n
}

func resultMap(m map[string]any) map[string]any {
	if r, ok := m["result"].(map[string]any); ok {
		return r
	}
	return map[string]any{}
}

// markerScript writes exactly one marker per invocation and refuses to run
// with any argument, so an Issue field or comment body can never reach Bash.
func markerScript(tag string) string {
	return fmt.Sprintf(`set -euo pipefail
if [ "$#" -ne 0 ]; then echo "ARGS_LEAK:$*" >&2; exit 3; fi
val="$(cat fixture.txt)"
printf '%%s' "$val" > "marker-%s-$(date +%%s%%N)-$$.txt"
echo "%s_OK:${val}"
`, tag, tag)
}

// TestProgramIssueTriggersRealDaemonBashE2E drives Issue assignment,
// reassignment and comment mentions against a real isolated server, real
// embedded Bash-only daemon, real CLI and real Public MCP (AC01–AC15).
func TestProgramIssueTriggersRealDaemonBashE2E(t *testing.T) {
	env := newProgramIssueE2EEnv(t)

	// ── 1. AC01 + AC07 + AC08: assignment admits exactly one real Bash run ──
	assignProg := env.createProgram("issue-assign", markerScript("assign"))
	code, created, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues", map[string]any{
		"title":         "Assigned to a Program",
		"description":   "arg-like text that must never reach Bash: --force /etc/passwd",
		"status":        "todo",
		"project_id":    env.projID,
		"assignee_type": "program",
		"assignee_id":   assignProg,
	})
	if code != http.StatusCreated {
		t.Fatalf("create issue assigned to program: status=%d body=%s", code, string(raw))
	}
	issueID, _ := created["id"].(string)
	runID, _ := created["program_run_id"].(string)
	if issueID == "" || runID == "" {
		t.Fatalf("issue create must return id and additive program_run_id: %+v", created)
	}
	if created["assignee_type"] != "program" || created["assignee_id"] != assignProg {
		t.Fatalf("stored assignee pair mismatch: %+v", created)
	}

	markersBefore := env.markers()
	assignFinal := env.waitForTerminalRun(runID)
	if assignFinal["state"] != "succeeded" || resultMap(assignFinal)["exitcode"] != float64(0) {
		t.Fatalf("assignment run did not succeed: %+v", assignFinal)
	}
	if assignFinal["program_version"] != float64(1) {
		t.Fatalf("assignment run must pin version 1: %+v", assignFinal)
	}
	if assignFinal["source_kind"] != "issue" || assignFinal["source_id"] != issueID || assignFinal["issue_id"] != issueID {
		t.Fatalf("assignment run must be bound to the Issue: %+v", assignFinal)
	}
	assignEventID, _ := assignFinal["event_id"].(string)
	if !strings.HasPrefix(assignEventID, "assign/") {
		t.Fatalf("assignment event id must identify the assignment generation: %q", assignEventID)
	}
	if !strings.Contains(fmt.Sprintf("%v", resultMap(assignFinal)["stdout"]), "assign_OK:"+env.fixtureToken) {
		t.Fatalf("assignment stdout missing fixture read: %+v", resultMap(assignFinal))
	}
	if strings.Contains(fmt.Sprintf("%v", resultMap(assignFinal)["stderr"]), "ARGS_LEAK") {
		t.Fatalf("Bash received arguments from Issue text: %+v", resultMap(assignFinal))
	}
	if got := env.markers(); got != markersBefore+1 {
		t.Fatalf("assignment must write exactly one marker: before=%d after=%d", markersBefore, got)
	}

	// AC09: exactly one server-authored comment with the three-key JSON body.
	assignComment := env.resultCommentFor(issueID, runID)
	body := map[string]any{}
	if err := json.Unmarshal([]byte(fmt.Sprintf("%v", assignComment["content"])), &body); err != nil {
		t.Fatalf("result comment body is not JSON: %v (%v)", err, assignComment["content"])
	}
	if len(body) != 3 {
		t.Fatalf("result body must have exactly three keys: %+v", body)
	}
	if body["exitcode"] != float64(0) || !strings.Contains(fmt.Sprintf("%v", body["stdout"]), "assign_OK:") {
		t.Fatalf("result body mismatch: %+v", body)
	}
	if assignComment["author_type"] != "program" || assignComment["author_id"] != assignProg {
		t.Fatalf("result comment must be authored by the Program: %+v", assignComment)
	}
	if assignComment["program_id"] != assignProg || assignComment["run_id"] != runID {
		t.Fatalf("result comment must expose program_id and run_id: %+v", assignComment)
	}
	if env.countResultComments(issueID, runID) != 1 {
		t.Fatalf("expected exactly one result comment for the run")
	}

	// ── 2. AC07: a later script edit does not change an admitted Run; a new
	// effective assignment uses the new pinned version ──
	env.updateProgramScript(assignProg, 1, markerScript("assign-v2"))
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+issueID, map[string]any{
		"assignee_type": nil, "assignee_id": nil,
	})
	if code != http.StatusOK {
		t.Fatalf("clear assignee: status=%d body=%s", code, string(raw))
	}
	rerunsBefore := env.countRuns()
	code, cleared, raw := env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+issueID, map[string]any{
		"assignee_type": "program", "assignee_id": assignProg,
	})
	if code != http.StatusOK {
		t.Fatalf("re-assign program: status=%d body=%s", code, string(raw))
	}
	run2ID, _ := cleared["program_run_id"].(string)
	if run2ID == "" || run2ID == runID {
		t.Fatalf("re-assignment must admit a distinct Run: %+v", cleared)
	}
	if got := env.countRuns(); got != rerunsBefore+1 {
		t.Fatalf("re-assignment must admit exactly one Run: before=%d after=%d", rerunsBefore, got)
	}
	run2Final := env.waitForTerminalRun(run2ID)
	if run2Final["program_version"] != float64(2) {
		t.Fatalf("new assignment must pin the current version 2: %+v", run2Final)
	}
	run2EventID, _ := run2Final["event_id"].(string)
	if !strings.HasPrefix(run2EventID, "assign/") || run2EventID == assignEventID {
		t.Fatalf("a new effective assignment must record a new generation: %q vs %q", run2EventID, assignEventID)
	}
	if !strings.Contains(fmt.Sprintf("%v", resultMap(run2Final)["stdout"]), "assign-v2_OK:") {
		t.Fatalf("new assignment must run the edited script: %+v", resultMap(run2Final))
	}
	// The first Run keeps its own pinned version and result.
	code, run1Again, _ := env.apiCall(env.ownerPAT, http.MethodGet, "/api/program-runs/"+runID, nil)
	if code != http.StatusOK || run1Again["program_version"] != float64(1) {
		t.Fatalf("original run must keep version 1 after a script edit: %+v", run1Again)
	}

	// ── 3. AC01: no-op and suppressed writes start nothing ──
	runsBeforeNoop := env.countRuns()
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+issueID, map[string]any{
		"assignee_type": "program", "assignee_id": assignProg,
	})
	if code != http.StatusOK {
		t.Fatalf("no-op assignment write: status=%d body=%s", code, string(raw))
	}
	code, suppressed, raw := env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+issueID, map[string]any{
		"assignee_type": "program", "assignee_id": assignProg, "suppress_run": true,
	})
	if code != http.StatusOK {
		t.Fatalf("suppressed assignment write: status=%d body=%s", code, string(raw))
	}
	if _, has := suppressed["program_run_id"]; has {
		t.Fatalf("a suppressed write must not admit a Run: %+v", suppressed)
	}
	if got := env.countRuns(); got != runsBeforeNoop {
		t.Fatalf("no-op/suppressed writes must start nothing: before=%d after=%d", runsBeforeNoop, got)
	}

	// ── 4. AC02: reassignment fences superseded work, and A→B→A is a new Run ──
	slowProg := env.createProgram("issue-slow", fmt.Sprintf(`set -euo pipefail
if [ "$#" -ne 0 ]; then echo "ARGS_LEAK:$*" >&2; exit 3; fi
sleep 5
val="$(cat fixture.txt)"
printf '%%s' "$val" > "marker-slow-$(date +%%s%%N)-$$.txt"
echo "SLOW_OK:${val}"
`))
	fastProg := env.createProgram("issue-fast", markerScript("fast"))
	code, fenceIssue, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues", map[string]any{
		"title": "Fenced reassignment", "status": "todo", "project_id": env.projID,
		"assignee_type": "program", "assignee_id": slowProg,
	})
	if code != http.StatusCreated {
		t.Fatalf("create fenced issue: status=%d body=%s", code, string(raw))
	}
	fenceIssueID, _ := fenceIssue["id"].(string)
	slowRunID, _ := fenceIssue["program_run_id"].(string)

	// Replace the assignee while the slow Run is pending or executing.
	code, replaced, raw := env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+fenceIssueID, map[string]any{
		"assignee_type": "program", "assignee_id": fastProg,
	})
	if code != http.StatusOK {
		t.Fatalf("reassign to fast program: status=%d body=%s", code, string(raw))
	}
	fastRunID, _ := replaced["program_run_id"].(string)
	if fastRunID == "" || fastRunID == slowRunID {
		t.Fatalf("replacement must admit its own Run: %+v", replaced)
	}
	slowFinal := env.waitForTerminalRun(slowRunID)
	if slowFinal["state"] != "cancelled" {
		t.Fatalf("superseded assignment Run must be cancelled, got %+v", slowFinal)
	}
	fastFinal := env.waitForTerminalRun(fastRunID)
	if fastFinal["state"] != "succeeded" {
		t.Fatalf("replacement Run must succeed: %+v", fastFinal)
	}

	// A→B→A: returning to the original Program is a new action with a new Run.
	code, backAgain, raw := env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+fenceIssueID, map[string]any{
		"assignee_type": "program", "assignee_id": slowProg,
	})
	if code != http.StatusOK {
		t.Fatalf("return to original program: status=%d body=%s", code, string(raw))
	}
	backRunID, _ := backAgain["program_run_id"].(string)
	if backRunID == "" || backRunID == slowRunID || backRunID == fastRunID {
		t.Fatalf("A→B→A must admit a distinct Run: %+v", backAgain)
	}
	backFinal := env.waitForTerminalRun(backRunID)
	if backFinal["state"] != "succeeded" {
		t.Fatalf("returned assignment Run must execute: %+v", backFinal)
	}
	// The superseded Run stays terminal; it never revives.
	code, slowAgain, _ := env.apiCall(env.ownerPAT, http.MethodGet, "/api/program-runs/"+slowRunID, nil)
	if code != http.StatusOK || slowAgain["state"] != "cancelled" {
		t.Fatalf("superseded Run must stay cancelled: %+v", slowAgain)
	}

	// ── 5. AC03 + AC04: an explicit mention runs once and changes nothing else ──
	code, mentionIssue, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues", map[string]any{
		"title": "Mention only", "status": "todo", "project_id": env.projID,
	})
	if code != http.StatusCreated {
		t.Fatalf("create mention issue: status=%d body=%s", code, string(raw))
	}
	mentionIssueID, _ := mentionIssue["id"].(string)
	runsBeforeMention := env.countRuns()
	mentionBody := fmt.Sprintf("please run [@Bash](mention://program/%s) and again [@Bash](mention://program/%s) with args --force",
		assignProg, assignProg)
	code, mentionResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+mentionIssueID+"/comments", map[string]any{
		"content": mentionBody,
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("post mention comment: status=%d body=%s", code, string(raw))
	}
	outcomes, _ := mentionResp["trigger_outcomes"].([]any)
	mentionRunID := ""
	accepted := 0
	for _, item := range outcomes {
		o, _ := item.(map[string]any)
		if o["target_type"] == "program" {
			accepted++
			if id, _ := o["program_run_id"].(string); id != "" {
				mentionRunID = id
			}
		}
	}
	if accepted != 1 || mentionRunID == "" {
		t.Fatalf("duplicate links to one Program must admit exactly one Run: %+v", mentionResp)
	}
	if got := env.countRuns(); got != runsBeforeMention+1 {
		t.Fatalf("mention must admit exactly one Run: before=%d after=%d", runsBeforeMention, got)
	}
	mentionFinal := env.waitForTerminalRun(mentionRunID)
	if mentionFinal["state"] != "succeeded" {
		t.Fatalf("mention Run must succeed: %+v", mentionFinal)
	}
	mentionCommentID, _ := mentionResp["id"].(string)
	mentionEventID, _ := mentionFinal["event_id"].(string)
	if !strings.HasPrefix(mentionEventID, "mention/") || !strings.Contains(mentionEventID, mentionCommentID) || !strings.Contains(mentionEventID, assignProg) {
		t.Fatalf("mention event id must bind comment, revision and Program: %q", mentionEventID)
	}
	if strings.Contains(fmt.Sprintf("%v", resultMap(mentionFinal)["stderr"]), "ARGS_LEAK") {
		t.Fatalf("comment text reached Bash as arguments: %+v", resultMap(mentionFinal))
	}
	env.resultCommentFor(mentionIssueID, mentionRunID)

	// The mention changed no ownership, status or workflow.
	code, afterMention, _ := env.apiCall(env.ownerPAT, http.MethodGet, "/api/issues/"+mentionIssueID, nil)
	if code != http.StatusOK {
		t.Fatalf("get issue after mention: status=%d", code)
	}
	if afterMention["assignee_type"] != nil && afterMention["assignee_type"] != "" {
		t.Fatalf("a mention must not change the assignee: %+v", afterMention)
	}
	if afterMention["status"] != "todo" {
		t.Fatalf("a mention must not change the status: %+v", afterMention)
	}

	// Inert text: plain name, code block, malformed link, /note, description.
	runsBeforeInert := env.countRuns()
	for _, inert := range []string{
		"plain @issue-assign please",
		"`[@Bash](mention://program/" + assignProg + ")`",
		"[@Bash](mention://program/not-a-uuid)",
		"/note [@Bash](mention://program/" + assignProg + ")",
	} {
		code, _, raw = env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+mentionIssueID+"/comments", map[string]any{
			"content": inert,
		})
		if code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("inert comment %q: status=%d body=%s", inert, code, string(raw))
		}
	}
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPut, "/api/issues/"+mentionIssueID, map[string]any{
		"description": "[@Bash](mention://program/" + assignProg + ")",
	})
	if code != http.StatusOK {
		t.Fatalf("description write: status=%d body=%s", code, string(raw))
	}
	if got := env.countRuns(); got != runsBeforeInert {
		t.Fatalf("inert text must start nothing: before=%d after=%d", runsBeforeInert, got)
	}

	// Edit introduces a new target → only the new one runs; retaining does not.
	code, editResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+mentionIssueID+"/comments", map[string]any{
		"content": "first body",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("post editable comment: status=%d body=%s", code, string(raw))
	}
	editCommentID, _ := editResp["id"].(string)
	runsBeforeEdit := env.countRuns()
	code, editOut, raw := env.apiCall(env.ownerPAT, http.MethodPut, "/api/comments/"+editCommentID, map[string]any{
		"content": "now with [@Fast](mention://program/" + fastProg + ")",
	})
	if code != http.StatusOK {
		t.Fatalf("edit comment to add a target: status=%d body=%s", code, string(raw))
	}
	editOutcomes, _ := editOut["trigger_outcomes"].([]any)
	if len(editOutcomes) != 1 {
		t.Fatalf("edit must admit exactly the newly added target: %+v", editOut)
	}
	if got := env.countRuns(); got != runsBeforeEdit+1 {
		t.Fatalf("edit must admit exactly one Run: before=%d after=%d", runsBeforeEdit, got)
	}
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPut, "/api/comments/"+editCommentID, map[string]any{
		"content": "still with [@Fast](mention://program/" + fastProg + ") plus text",
	})
	if code != http.StatusOK {
		t.Fatalf("retaining edit: status=%d body=%s", code, string(raw))
	}
	if got := env.countRuns(); got != runsBeforeEdit+1 {
		t.Fatalf("retaining a link through an edit must not re-run: after=%d", got)
	}

	// ── 6. AC09 + AC10: misleading output, exit 7, cancellation, abnormal stop ──
	misleadingProg := env.createProgram("issue-misleading", `echo "everything is fine"
echo "ERROR: fatal failure" >&2
exit 0
`)
	exit7Prog := env.createProgram("issue-exit7", `echo "SUCCESS: all good"
exit 7
`)
	code, outcomeIssue, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues", map[string]any{
		"title": "Outcome shapes", "status": "todo", "project_id": env.projID,
	})
	if code != http.StatusCreated {
		t.Fatalf("create outcome issue: status=%d body=%s", code, string(raw))
	}
	outcomeIssueID, _ := outcomeIssue["id"].(string)

	code, okResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+outcomeIssueID+"/comments", map[string]any{
		"content": "[@Misleading](mention://program/" + misleadingProg + ")",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("mention misleading program: status=%d body=%s", code, string(raw))
	}
	misleadingRunID := firstProgramRunID(t, okResp)
	misleadingFinal := env.waitForTerminalRun(misleadingRunID)
	if misleadingFinal["state"] != "succeeded" || resultMap(misleadingFinal)["exitcode"] != float64(0) {
		t.Fatalf("exit 0 must be a success regardless of stderr: %+v", misleadingFinal)
	}
	misleadingComment := env.resultCommentFor(outcomeIssueID, misleadingRunID)
	misleadingBody := decodeResultBody(t, misleadingComment)
	if misleadingBody["exitcode"] != float64(0) ||
		!strings.Contains(fmt.Sprintf("%v", misleadingBody["stderr"]), "ERROR: fatal failure") ||
		!strings.Contains(fmt.Sprintf("%v", misleadingBody["stdout"]), "everything is fine") {
		t.Fatalf("comment must preserve both streams and exit 0: %+v", misleadingBody)
	}

	code, sevenResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+outcomeIssueID+"/comments", map[string]any{
		"content": "[@Seven](mention://program/" + exit7Prog + ")",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("mention exit-7 program: status=%d body=%s", code, string(raw))
	}
	sevenRunID := firstProgramRunID(t, sevenResp)
	sevenFinal := env.waitForTerminalRun(sevenRunID)
	if sevenFinal["state"] != "failed" || resultMap(sevenFinal)["exitcode"] != float64(7) {
		t.Fatalf("exit 7 must be a failure: %+v", sevenFinal)
	}
	sevenBody := decodeResultBody(t, env.resultCommentFor(outcomeIssueID, sevenRunID))
	if sevenBody["exitcode"] != float64(7) || !strings.Contains(fmt.Sprintf("%v", sevenBody["stdout"]), "SUCCESS: all good") {
		t.Fatalf("comment must show exit 7 with success text preserved: %+v", sevenBody)
	}

	// Cancellation during execution.
	cancelProg := env.createProgram("issue-cancellable", `sleep 60
echo "should never print"
`)
	code, cancelResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+outcomeIssueID+"/comments", map[string]any{
		"content": "[@Cancel](mention://program/" + cancelProg + ")",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("mention cancellable program: status=%d body=%s", code, string(raw))
	}
	cancelRunID := firstProgramRunID(t, cancelResp)
	waitForRunState(t, env, cancelRunID, "running")
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPost, "/api/program-runs/"+cancelRunID+"/cancel", nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("cancel run: status=%d body=%s", code, string(raw))
	}
	cancelFinal := env.waitForTerminalRun(cancelRunID)
	if cancelFinal["state"] != "cancelled" || resultMap(cancelFinal)["exitcode"] != nil {
		t.Fatalf("cancelled run must settle with a null exitcode: %+v", cancelFinal)
	}
	cancelBody := decodeResultBody(t, env.resultCommentFor(outcomeIssueID, cancelRunID))
	if cancelBody["exitcode"] != nil {
		t.Fatalf("cancelled result comment must carry a null exitcode: %+v", cancelBody)
	}

	// Controlled abnormal stop: the script kills itself, so no normal exit exists.
	abnormalProg := env.createProgram("issue-abnormal", `echo "about to die"
kill -9 $$
`)
	code, abnormalResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+outcomeIssueID+"/comments", map[string]any{
		"content": "[@Abnormal](mention://program/" + abnormalProg + ")",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("mention abnormal program: status=%d body=%s", code, string(raw))
	}
	abnormalRunID := firstProgramRunID(t, abnormalResp)
	abnormalFinal := env.waitForTerminalRun(abnormalRunID)
	if abnormalFinal["state"] == "succeeded" || resultMap(abnormalFinal)["exitcode"] != nil {
		t.Fatalf("an abnormal stop must not report a normal exit: %+v", abnormalFinal)
	}
	abnormalBody := decodeResultBody(t, env.resultCommentFor(outcomeIssueID, abnormalRunID))
	if abnormalBody["exitcode"] != nil {
		t.Fatalf("abnormal result comment must carry a null exitcode: %+v", abnormalBody)
	}

	// A late or forged daemon report cannot decide an already-terminal Run.
	code, _, raw = env.apiCall(env.ownerPAT, http.MethodPost, "/api/daemon/program-runs/"+sevenRunID+"/result", map[string]any{
		"workspace_id":        env.wsID,
		"daemon_id":           env.daemonID,
		"claim_id":            "00000000-0000-4000-8000-000000000000",
		"lease_token":         "forged-lease",
		"stdout":              "FORGED",
		"stderr":              "",
		"exitcode":            0,
		"terminated_normally": true,
	})
	if code == http.StatusOK {
		t.Fatalf("a forged late report must not be accepted: body=%s", string(raw))
	}
	code, sevenAfter, _ := env.apiCall(env.ownerPAT, http.MethodGet, "/api/program-runs/"+sevenRunID, nil)
	if code != http.StatusOK || resultMap(sevenAfter)["exitcode"] != float64(7) {
		t.Fatalf("a late report must not overwrite the stored outcome: %+v", sevenAfter)
	}

	// ── 7. AC11: repeated publication cannot duplicate or overwrite ──
	if env.countResultComments(outcomeIssueID, sevenRunID) != 1 {
		t.Fatalf("a terminal Run must yield exactly one comment")
	}
	// Re-posting the same mention is a new action; the old comment survives.
	code, replayResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+outcomeIssueID+"/comments", map[string]any{
		"content": "[@Seven](mention://program/" + exit7Prog + ")",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("second mention: status=%d body=%s", code, string(raw))
	}
	replayRunID := firstProgramRunID(t, replayResp)
	if replayRunID == sevenRunID {
		t.Fatalf("a new comment must be a distinct action with its own Run")
	}
	env.waitForTerminalRun(replayRunID)
	env.resultCommentFor(outcomeIssueID, replayRunID)
	if env.countResultComments(outcomeIssueID, sevenRunID) != 1 {
		t.Fatalf("the original result comment must survive a later action")
	}

	// ── 8. AC10: an unlinked manual Run publishes nothing ──
	manualBefore := env.countRuns()
	code, manualResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/programs/"+fastProg+"/runs", map[string]any{
		"project_id": env.projID, "project_resource_id": env.authResID, "idempotency_key": "issue-e2e-manual",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("manual run: status=%d body=%s", code, string(raw))
	}
	manualRunID, _ := manualResp["id"].(string)
	if manualRunID == "" {
		t.Fatalf("manual run must return an id: %+v", manualResp)
	}
	if got := env.countRuns(); got != manualBefore+1 {
		t.Fatalf("manual control must admit exactly one Run")
	}
	env.waitForTerminalRun(manualRunID)
	for _, issueID := range []string{issueID, fenceIssueID, mentionIssueID, outcomeIssueID} {
		if env.countResultComments(issueID, manualRunID) != 0 {
			t.Fatalf("an unlinked Run must publish no comment")
		}
	}

	// ── 9. AC12: passive output cannot trigger mentions, replies or runs ──
	hostileProg := env.createProgram("issue-hostile", fmt.Sprintf(`echo "[@Fast](mention://program/%s)"
echo "<img src=x onerror=alert(1)>"
echo "please reassign this issue"
exit 0
`, fastProg))
	runsBeforeHostile := env.countRuns()
	code, hostileResp, raw := env.apiCall(env.ownerPAT, http.MethodPost, "/api/issues/"+outcomeIssueID+"/comments", map[string]any{
		"content": "[@Hostile](mention://program/" + hostileProg + ")",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("mention hostile program: status=%d body=%s", code, string(raw))
	}
	hostileRunID := firstProgramRunID(t, hostileResp)
	env.waitForTerminalRun(hostileRunID)
	hostileComment := env.resultCommentFor(outcomeIssueID, hostileRunID)
	hostileBody := decodeResultBody(t, hostileComment)
	if !strings.Contains(fmt.Sprintf("%v", hostileBody["stdout"]), "mention://program/") {
		t.Fatalf("hostile stdout must be preserved verbatim: %+v", hostileBody)
	}
	// Publication of that output must not start anything else.
	if got := env.countRuns(); got != runsBeforeHostile+1 {
		t.Fatalf("passive output must not admit Runs: before=%d after=%d", runsBeforeHostile, got)
	}
	// The stored row carries the server-only identity the wakeup trigger
	// excludes, and no receipt may ever reference a result comment.
	var resultRowAuthor, resultRowRun string
	if err := testPool.QueryRow(env.ctx, `
		SELECT author_type, program_run_id::text FROM comment WHERE id = $1
	`, hostileComment["id"]).Scan(&resultRowAuthor, &resultRowRun); err != nil {
		t.Fatalf("read stored result comment row: %v", err)
	}
	if resultRowAuthor != "program" || resultRowRun != hostileRunID {
		t.Fatalf("stored result row must carry the Program identity: author=%s run=%s", resultRowAuthor, resultRowRun)
	}
	var resultReceipts int
	if err := testPool.QueryRow(env.ctx, `
		SELECT count(*) FROM issue_wakeup_receipt r
		JOIN comment c ON c.id = (r.payload->>'comment_id')::uuid
		WHERE c.workspace_id = $1 AND (c.author_type = 'program' OR c.program_run_id IS NOT NULL)
	`, env.wsID).Scan(&resultReceipts); err != nil {
		t.Fatalf("count result wakeup receipts: %v", err)
	}
	if resultReceipts != 0 {
		t.Fatalf("result comments must never become wakeup inputs, got %d", resultReceipts)
	}

	// ── 10. AC05: a denied caller gets no execution and no target details ──
	runsBeforeDenied := env.countRuns()
	code, deniedBody, raw := env.apiCall(env.outsiderPAT, http.MethodPost, "/api/issues", map[string]any{
		"title": "Denied", "status": "todo", "project_id": env.projID,
		"assignee_type": "program", "assignee_id": assignProg,
	})
	if code != http.StatusNotFound && code != http.StatusForbidden && code != http.StatusBadRequest {
		t.Fatalf("outsider assignment must be refused, got %d body=%s", code, string(raw))
	}
	if strings.Contains(string(raw), "script") || strings.Contains(string(raw), assignProg) {
		t.Fatalf("a denied response must not disclose target details: %s", string(raw))
	}
	if got := env.countRuns(); got != runsBeforeDenied {
		t.Fatalf("a denied assignment must admit nothing")
	}
	_ = deniedBody

	// ── 11. AC13: CLI and authorized MCP reach the same contract ──
	cliOut, err := env.runCLI("issue", "create", "--title", "CLI assigned", "--project", env.projID,
		"--assignee", "program:"+fastProg, "--output", "json")
	if err != nil {
		t.Fatalf("CLI issue create with program assignee failed: %v\n%s", err, cliOut)
	}
	var cliIssue map[string]any
	if err := json.Unmarshal([]byte(cliOut), &cliIssue); err != nil {
		t.Fatalf("parse CLI issue create output: %v\n%s", err, cliOut)
	}
	cliIssueID, _ := cliIssue["id"].(string)
	cliRunID, _ := cliIssue["program_run_id"].(string)
	if cliIssueID == "" || cliRunID == "" {
		t.Fatalf("CLI assignment must return the issue and its Run: %+v", cliIssue)
	}
	env.waitForTerminalRun(cliRunID)
	env.resultCommentFor(cliIssueID, cliRunID)

	cliComments, err := env.runCLI("issue", "comment", "list", cliIssueID, "--output", "json")
	if err != nil {
		t.Fatalf("CLI comment list failed: %v\n%s", err, cliComments)
	}
	if !strings.Contains(cliComments, cliRunID) || !strings.Contains(cliComments, fastProg) {
		t.Fatalf("CLI comment list must expose the result comment with its ids: %s", cliComments)
	}

	mcpIssue, mcpErr := env.mcpTool(env.mcpRWToken, "create_issue", map[string]any{
		"title":         "MCP assigned",
		"project_id":    env.projID,
		"assignee_type": "program",
		"assignee_id":   fastProg,
	}, 900)
	if mcpErr {
		t.Fatalf("MCP create_issue with program assignee failed: %+v", mcpIssue)
	}
	mcpIssueBody, _ := mcpIssue["issue"].(map[string]any)
	mcpIssueID, _ := mcpIssueBody["id"].(string)
	mcpRunID, _ := mcpIssueBody["program_run_id"].(string)
	if mcpIssueID == "" || mcpRunID == "" {
		t.Fatalf("MCP assignment must return the issue and its Run: %+v", mcpIssue)
	}
	env.waitForTerminalRun(mcpRunID)
	env.resultCommentFor(mcpIssueID, mcpRunID)

	mcpComment, mcpErr := env.mcpTool(env.mcpRWToken, "add_comment", map[string]any{
		"issue":   mcpIssueID,
		"content": "[@Fast](mention://program/" + fastProg + ")",
	}, 901)
	if mcpErr {
		t.Fatalf("MCP add_comment with program mention failed: %+v", mcpComment)
	}
	mcpCommentBody, _ := mcpComment["comment"].(map[string]any)
	if mcpCommentBody == nil {
		t.Fatalf("MCP add_comment must return the created comment: %+v", mcpComment)
	}
	mcpMentionRunID := firstProgramRunIDFromOutcomes(t, mcpCommentBody)
	if mcpMentionRunID == "" {
		t.Fatalf("MCP mention must report its accepted outcome: %+v", mcpComment)
	}
	env.waitForTerminalRun(mcpMentionRunID)
	env.resultCommentFor(mcpIssueID, mcpMentionRunID)

	// Read-only MCP cannot invoke writes.
	if _, roErr := env.mcpTool(env.mcpROToken, "create_issue", map[string]any{
		"title": "blocked", "project_id": env.projID, "assignee_type": "program", "assignee_id": fastProg,
	}, 902); !roErr {
		t.Fatalf("read-only MCP must not create an issue")
	}

	// Every Issue-linked terminal Run's stored outcome must match its published
	// comment exactly, and every such Run must have exactly one comment.
	rows, err := testPool.Query(env.ctx, `
		SELECT id::text, issue_id::text FROM program_run
		WHERE workspace_id = $1 AND issue_id IS NOT NULL
		  AND state IN ('succeeded','failed','cancelled','expired')
		ORDER BY created_at
	`, env.wsID)
	if err != nil {
		t.Fatalf("query linked terminal runs: %v", err)
	}
	type linkedRun struct{ runID, issueID string }
	var linked []linkedRun
	for rows.Next() {
		var lr linkedRun
		if err := rows.Scan(&lr.runID, &lr.issueID); err != nil {
			t.Fatalf("scan linked run: %v", err)
		}
		linked = append(linked, lr)
	}
	rows.Close()
	if len(linked) == 0 {
		t.Fatalf("expected Issue-linked terminal Runs in this workspace")
	}
	for _, lr := range linked {
		code, runResp, raw := env.apiCall(env.ownerPAT, http.MethodGet, "/api/program-runs/"+lr.runID, nil)
		if code != http.StatusOK {
			t.Fatalf("read run %s: status=%d body=%s", lr.runID, code, string(raw))
		}
		stored := resultMap(runResp)
		comment := env.resultCommentFor(lr.issueID, lr.runID)
		body := decodeResultBody(t, comment)
		if fmt.Sprintf("%v", body["stdout"]) != fmt.Sprintf("%v", stored["stdout"]) ||
			fmt.Sprintf("%v", body["stderr"]) != fmt.Sprintf("%v", stored["stderr"]) ||
			body["exitcode"] != stored["exitcode"] {
			t.Fatalf("comment body must equal the stored outcome for run %s: comment=%+v stored=%+v", lr.runID, body, stored)
		}
		if env.countResultComments(lr.issueID, lr.runID) != 1 {
			t.Fatalf("run %s must have exactly one result comment", lr.runID)
		}
	}

	// ── 12. AC08 + AC15: zero model requests, Agent tasks or provider sessions ──
	if env.claimCalls.Load() != 0 {
		t.Fatalf("expected 0 agent task claim calls, got %d", env.claimCalls.Load())
	}
	for _, check := range []struct {
		name  string
		query string
	}{
		{"agent_runtime", "SELECT count(*) FROM agent_runtime WHERE workspace_id = $1"},
		{"agent", "SELECT count(*) FROM agent WHERE workspace_id = $1"},
		{"chat_session", "SELECT count(*) FROM chat_session WHERE workspace_id = $1"},
	} {
		var cnt int
		if err := testPool.QueryRow(env.ctx, check.query, env.wsID).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", check.name, err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 %s rows for Program-only actions, got %d", check.name, cnt)
		}
	}
}

func firstProgramRunID(t *testing.T, resp map[string]any) string {
	t.Helper()
	return firstProgramRunIDFromOutcomes(t, resp)
}

func firstProgramRunIDFromOutcomes(t *testing.T, resp map[string]any) string {
	t.Helper()
	outcomes, _ := resp["trigger_outcomes"].([]any)
	for _, item := range outcomes {
		o, _ := item.(map[string]any)
		if o["target_type"] == "program" {
			if id, _ := o["program_run_id"].(string); id != "" {
				return id
			}
		}
	}
	t.Fatalf("no accepted program outcome in response: %+v", resp)
	return ""
}

func decodeResultBody(t *testing.T, comment map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{}
	content := fmt.Sprintf("%v", comment["content"])
	if err := json.Unmarshal([]byte(content), &body); err != nil {
		t.Fatalf("result comment body is not JSON: %v (%s)", err, content)
	}
	if len(body) != 3 {
		t.Fatalf("result body must have exactly three keys: %+v", body)
	}
	return body
}

func waitForRunState(t *testing.T, env *programIssueE2EEnv, runID, state string) {
	t.Helper()
	dl := time.Now().Add(20 * time.Second)
	for {
		code, m, _ := env.apiCall(env.ownerPAT, http.MethodGet, "/api/program-runs/"+runID, nil)
		if code == http.StatusOK {
			if st, _ := m["state"].(string); st == state {
				return
			}
		}
		if time.Now().After(dl) {
			t.Fatalf("run %s never reached state %s; last=%v", runID, state, m)
		}
		time.Sleep(40 * time.Millisecond)
	}
}
