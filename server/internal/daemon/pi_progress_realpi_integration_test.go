//go:build agentintegration && !windows

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// These tests are the real-runtime half of the P19 tool-progress fix: an
// installed Pi binary, driven by a stub OpenAI-compatible model, runs through
// the real Pi RPC adapter and the daemon's drain loop and idle watchdog. They
// prove the behaviour the fix is for — a tool whose output keeps growing
// outlives a shortened tool budget, output that stops still trips it,
// cancellation still works, and warm-pool turns carry their own progress.
//
//	Gated by MULTICA_RUN_REAL_AGENT_SMOKE=1; Pi is found via MULTICA_PI_PATH or
//	PATH. Run with a scrubbed environment (no platform credentials): the child
//	Pi process inherits the test process environment.
const (
	p19iToolWindow   = 2500 * time.Millisecond
	p19iTicksCommand = `for i in 1 2 3 4 5 6 7 8; do echo tick-$i; sleep 0.5; done`

	// Pi 1.8.0 truncates the bash partial snapshot to the last 2000 lines /
	// 51200 bytes. These burst identical lines well past that window: once it
	// is full the visible tail never changes again, so only the cumulative
	// totalLines/totalBytes counters prove the tool is still working.
	p19iTruncatedRepeatCommand = `for i in $(seq 1 60); do yes p19-repeat | head -n 200; sleep 0.1; done`
	p19iTruncatedThenStop      = `for i in $(seq 1 30); do yes p19-repeat | head -n 200; sleep 0.1; done; sleep 60`
)

func p19iLiveness() agent.LivenessProfile {
	return agent.LivenessProfile{
		FirstEvent: 2 * time.Minute,
		Silent:     20 * time.Second,
		Tool:       p19iToolWindow,
	}
}

// p19iRequireRealPi resolves the real binary and refuses to run with platform
// credentials in the environment: the adapter spawns Pi with the inherited
// environment, and a real agent CLI must never see a daemon's credentials.
func p19iRequireRealPi(t *testing.T) string {
	t.Helper()
	if os.Getenv("MULTICA_RUN_REAL_AGENT_SMOKE") != "1" {
		t.Skip("set MULTICA_RUN_REAL_AGENT_SMOKE=1 to allow a real Pi run")
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "MULTICA_") && name != "MULTICA_RUN_REAL_AGENT_SMOKE" && name != "MULTICA_PI_PATH" {
			t.Fatalf("real Pi integration test requires a scrubbed environment; %s is set", name)
		}
	}
	piPath := os.Getenv("MULTICA_PI_PATH")
	if piPath == "" {
		found, err := exec.LookPath("pi")
		if err != nil {
			t.Skip("pi is not installed (set MULTICA_PI_PATH)")
		}
		piPath = found
	}
	abs, err := filepath.Abs(piPath)
	if err != nil {
		t.Fatalf("resolve pi path %q: %v", piPath, err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("real pi binary %q: %v", abs, err)
	}
	t.Logf("REAL PI: %s", abs)
	return abs
}

func p19iWriteSSE(t *testing.T, w http.ResponseWriter, fl http.Flusher, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Errorf("marshal SSE chunk: %v", err)
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
	fl.Flush()
}

// p19iStubModel answers chat-completions requests. commandFor decides per call
// whether the model issues a bash tool call (non-empty command) or a short
// final text; the warm test gives it the odd/even pattern a two-turn
// conversation needs.
func p19iStubModel(t *testing.T, commandFor func(call int32) string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		fl, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("stub model: ResponseWriter does not support flushing")
			return
		}
		base := func(choices any) map[string]any {
			return map[string]any{
				"id":      "chatcmpl-p19i",
				"object":  "chat.completion.chunk",
				"created": time.Now().Unix(),
				"model":   "stub-model",
				"choices": choices,
			}
		}
		if command := commandFor(n); command != "" {
			args, err := json.Marshal(map[string]string{"command": command})
			if err != nil {
				t.Errorf("marshal bash args: %v", err)
				return
			}
			p19iWriteSSE(t, w, fl, base([]any{map[string]any{
				"index": 0,
				"delta": map[string]any{
					"role": "assistant",
					"tool_calls": []any{map[string]any{
						"index": 0,
						"id":    fmt.Sprintf("call_p19i_%d", n),
						"type":  "function",
						"function": map[string]any{
							"name":      "bash",
							"arguments": string(args),
						},
					}},
				},
				"finish_reason": nil,
			}}))
			p19iWriteSSE(t, w, fl, base([]any{map[string]any{
				"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls",
			}}))
		} else {
			p19iWriteSSE(t, w, fl, base([]any{map[string]any{
				"index": 0, "delta": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": nil,
			}}))
			p19iWriteSSE(t, w, fl, base([]any{map[string]any{
				"index": 0, "delta": map[string]any{}, "finish_reason": "stop",
			}}))
		}
		p19iWriteSSE(t, w, fl, map[string]any{
			"id":      "chatcmpl-p19i",
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   "stub-model",
			"choices": []any{},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func p19iWriteStubModels(t *testing.T, srvURL string) string {
	t.Helper()
	agentDir := t.TempDir()
	models := map[string]any{
		"providers": map[string]any{
			"stub": map[string]any{
				"baseUrl": srvURL + "/v1",
				"api":     "openai-completions",
				"apiKey":  "stub",
				"models": []any{map[string]any{
					"id":            "stub-model",
					"name":          "Stub Model",
					"input":         []string{"text"},
					"contextWindow": 32000,
					"maxTokens":     4096,
				}},
			},
		},
	}
	modelsJSON, err := json.MarshalIndent(models, "", "  ")
	if err != nil {
		t.Fatalf("marshal models.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), modelsJSON, 0o600); err != nil {
		t.Fatalf("write models.json: %v", err)
	}
	return agentDir
}

// p19iLogBuffer is a goroutine-safe sink: the adapter, the warm-pool sweeper
// and the test all touch this log concurrently.
type p19iLogBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *p19iLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *p19iLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type p19iHarness struct {
	piPath  string
	backend agent.Backend
	d       *Daemon
	logger  *slog.Logger
	logs    *p19iLogBuffer
	opts    agent.ExecOptions
}

// p19iDefaultHarness builds a harness with an internal log sink, for tests
// that only need to assert on daemon behaviour.
func p19iDefaultHarness(t *testing.T, commandFor func(call int32) string) *p19iHarness {
	t.Helper()
	logs := &p19iLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return p19iNewHarness(t, commandFor, nil, logger, logs)
}

// p19iNewHarness wires a real Pi backend to the stub model and a test daemon.
func p19iNewHarness(t *testing.T, commandFor func(call int32) string, pool *agent.WarmSessionPool, logger *slog.Logger, logs *p19iLogBuffer) *p19iHarness {
	t.Helper()
	piPath := p19iRequireRealPi(t)
	srv, _ := p19iStubModel(t, commandFor)
	agentDir := p19iWriteStubModels(t, srv.URL)

	backend, err := agent.New("pi", agent.Config{
		ExecutablePath: piPath,
		Logger:         logger,
		Env: map[string]string{
			"PI_CODING_AGENT_DIR": agentDir,
			"PI_OFFLINE":          "1",
		},
		WarmPool: pool,
	})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	return &p19iHarness{
		piPath:  piPath,
		backend: backend,
		d:       d,
		logger:  logger,
		logs:    logs,
		opts: agent.ExecOptions{
			Cwd:                  t.TempDir(),
			EnableTaskSupplement: true,
			Timeout:              0,
			Liveness:             p19iLiveness(),
			Model:                "stub/stub-model",
		},
	}
}

// drain runs one turn through the daemon and returns what the daemon saw.
func (h *p19iHarness) drain(t *testing.T, ctx context.Context, opts agent.ExecOptions, taskID string) (agent.Result, time.Duration, *p19MessageRecorder) {
	t.Helper()
	recorder := &p19MessageRecorder{Backend: h.backend}
	started := time.Now()
	result, _, err := h.d.executeAndDrain(ctx, recorder, "Use the bash tool for the shell command you were given. Do not do anything else.", opts, h.logger, taskID, "", new(atomic.Int32))
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("%s: executeAndDrain: %v", taskID, err)
	}
	return result, elapsed, recorder
}

func p19iAssertProgress(t *testing.T, label string, recorder *p19MessageRecorder, wantAtLeast int) {
	t.Helper()
	count, contents := recorder.progress()
	for _, content := range contents {
		if content != "" {
			t.Fatalf("%s: progress carried content %q; tool output must never reach the daemon", label, content)
		}
	}
	if count < wantAtLeast {
		t.Fatalf("%s: daemon observed %d progress messages, want at least %d", label, count, wantAtLeast)
	}
}

// TestRealPiProgress_ContinuousOutputCompletes pins the defect this fix
// addresses: with a tool budget far below the tool's real runtime, a bash
// command whose output keeps growing must complete. Before the fix every
// tool_execution_update was dropped, so the daemon saw only the tool start and
// fired tool_watchdog at the shortened budget.
func TestRealPiProgress_ContinuousOutputCompletes(t *testing.T) {
	h := p19iDefaultHarness(t, func(call int32) string {
		if call == 1 {
			return p19iTicksCommand
		}
		return ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	result, elapsed, recorder := h.drain(t, ctx, h.opts, "t-realpi-stream")
	if result.Status != "completed" {
		t.Fatalf("status = %q (error %q), want completed; tool budget %s (logs:\n%s)",
			result.Status, result.Error, p19iToolWindow, h.logs.String())
	}
	if elapsed < 3*time.Second {
		t.Fatalf("run finished in %s, too short to have crossed the %s tool budget", elapsed, p19iToolWindow)
	}
	p19iAssertProgress(t, "continuous output", recorder, 4)
	if strings.Contains(h.logs.String(), "reason=tool_watchdog") {
		t.Fatalf("continuous output still tripped the tool watchdog:\n%s", h.logs.String())
	}
	t.Logf("continuous output: status=%s elapsed=%s progress=%d", result.Status, elapsed.Round(time.Millisecond), recorder.progressCount())
}

// TestRealPiProgress_StoppedOutputTripsToolWatchdog proves progress refreshes
// only while output grows: the command prints briefly, then sleeps with the
// tool still in flight, and the existing tool budget must still force-stop the
// run and name the tool defect.
func TestRealPiProgress_StoppedOutputTripsToolWatchdog(t *testing.T) {
	const stalledCommand = `for i in 1 2 3 4; do echo tick-$i; sleep 0.4; done; sleep 60`
	h := p19iDefaultHarness(t, func(int32) string { return stalledCommand })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	result, elapsed, recorder := h.drain(t, ctx, h.opts, "t-realpi-stalled")
	if result.Status != "tool_watchdog" {
		t.Fatalf("status = %q (error %q), want tool_watchdog (logs:\n%s)", result.Status, result.Error, h.logs.String())
	}
	if elapsed > 15*time.Second {
		t.Fatalf("stopped output took %s to trip the %s tool budget", elapsed, p19iToolWindow)
	}
	p19iAssertProgress(t, "stopped output", recorder, 2)
	requireLogContainsP19i(t, h.logs.String(), "reason=tool_watchdog", "tool_in_flight=true")
	t.Logf("stopped output: status=%s elapsed=%s progress=%d", result.Status, elapsed.Round(time.Millisecond), recorder.progressCount())
}

// TestRealPiProgress_TruncatedRepeatStillCompletes covers the truncation edge:
// once Pi's 2000-line snapshot window is full, identical repeated output keeps
// the visible tail byte-for-byte constant while the command is still working.
// The text digest cannot renew the tool budget there; Pi's own cumulative
// totalLines/totalBytes counters must. With the text-only tracker the run dies
// at the shortened budget; with the counter evidence it completes.
func TestRealPiProgress_TruncatedRepeatStillCompletes(t *testing.T) {
	h := p19iDefaultHarness(t, func(call int32) string {
		if call == 1 {
			return p19iTruncatedRepeatCommand
		}
		return ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	result, elapsed, recorder := h.drain(t, ctx, h.opts, "t-realpi-truncated-repeat")
	if result.Status != "completed" {
		t.Fatalf("status = %q (error %q), want completed: repeated output past the truncation window must keep renewing the tool budget (progress=%d, logs:\n%s)",
			result.Status, result.Error, recorder.progressCount(), h.logs.String())
	}
	if elapsed < 5*time.Second {
		t.Fatalf("run finished in %s, too short to have spent %s beyond the truncation point", elapsed, p19iToolWindow)
	}
	// The window fills after ~10 bursts; a text-only tracker cannot produce more
	// than ~11 updates. The run is ~60 bursts, so this threshold requires the
	// post-truncation counter updates.
	p19iAssertProgress(t, "truncated repeated output", recorder, 25)
	if strings.Contains(h.logs.String(), "reason=tool_watchdog") {
		t.Fatalf("repeated output past truncation still tripped the tool watchdog:\n%s", h.logs.String())
	}
	t.Logf("truncated repeat: status=%s elapsed=%s progress=%d", result.Status, elapsed.Round(time.Millisecond), recorder.progressCount())
}

// TestRealPiProgress_TruncatedRepeatThenStop is the control for the truncated
// case: after the same identical-output phase, the command goes silent while
// the tool is still in flight. Counter evidence must stop with the output, so
// the existing tool budget still force-stops the run.
func TestRealPiProgress_TruncatedRepeatThenStop(t *testing.T) {
	h := p19iDefaultHarness(t, func(int32) string { return p19iTruncatedThenStop })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	result, elapsed, recorder := h.drain(t, ctx, h.opts, "t-realpi-truncated-stop")
	if result.Status != "tool_watchdog" {
		t.Fatalf("status = %q (error %q), want tool_watchdog: silence after the repeated output must still trip the budget (logs:\n%s)",
			result.Status, result.Error, h.logs.String())
	}
	if elapsed > 15*time.Second {
		t.Fatalf("stopped output took %s to trip the %s tool budget", elapsed, p19iToolWindow)
	}
	p19iAssertProgress(t, "truncated repeat then stop", recorder, 4)
	requireLogContainsP19i(t, h.logs.String(), "reason=tool_watchdog", "tool_in_flight=true")
	t.Logf("truncated repeat then stop: status=%s elapsed=%s progress=%d", result.Status, elapsed.Round(time.Millisecond), recorder.progressCount())
}

// TestRealPiProgress_CancelMidStream cancels the run while the tool is still
// streaming and asserts the daemon still reports an upstream cancellation
// promptly, without turning it into a watchdog verdict.
func TestRealPiProgress_CancelMidStream(t *testing.T) {
	const streamingCommand = `for i in $(seq 1 120); do echo tick-$i; sleep 0.5; done`
	h := p19iDefaultHarness(t, func(int32) string { return streamingCommand })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	recorder := &p19MessageRecorder{Backend: h.backend}
	type outcome struct {
		result  agent.Result
		elapsed time.Duration
		err     error
	}
	started := time.Now()
	ch := make(chan outcome, 1)
	go func() {
		result, _, err := h.d.executeAndDrain(ctx, recorder, "Use the bash tool for the shell command you were given. Do not do anything else.", h.opts, h.logger, "t-realpi-cancel", "", new(atomic.Int32))
		ch <- outcome{result: result, elapsed: time.Since(started), err: err}
	}()

	p19iWaitProgress(t, recorder, 1, 30*time.Second)
	cancel()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("executeAndDrain: %v", got.err)
		}
		if got.result.Status != "cancelled" {
			t.Fatalf("status = %q (error %q), want cancelled", got.result.Status, got.result.Error)
		}
		if got.elapsed > 20*time.Second {
			t.Fatalf("cancellation took %s to settle", got.elapsed)
		}
		t.Logf("cancel mid-stream: status=%s elapsed=%s progress=%d", got.result.Status, got.elapsed.Round(time.Millisecond), recorder.progressCount())
	case <-time.After(45 * time.Second):
		t.Fatal("executeAndDrain did not return after cancellation")
	}
}

// TestRealPiProgress_WarmPoolReusesProcess runs two turns through one parked
// Pi process. Each turn's bash tool runs longer than the shortened tool budget
// and must complete on its own turn's progress; the second turn must prove it
// was served by the reused process and still forwarded fresh progress.
func TestRealPiProgress_WarmPoolReusesProcess(t *testing.T) {
	logs := &p19iLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := agent.NewWarmSessionPool(agent.WarmSessionPoolConfig{IdleTTL: 5 * time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()

	// Odd calls (the model's first request of each turn) run the streaming
	// command; even calls answer with the final text.
	stubCalls := new(atomic.Int32)
	h := p19iNewHarness(t, func(call int32) string {
		stubCalls.Add(1)
		if call%2 == 1 {
			return p19iTicksCommand
		}
		return ""
	}, pool, logger, logs)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	turn1, elapsed1, recorder1 := h.drain(t, ctx, h.opts, "t-realpi-warm-1")
	if turn1.Status != "completed" {
		t.Fatalf("turn 1 status = %q (error %q), want completed (logs:\n%s)", turn1.Status, turn1.Error, h.logs.String())
	}
	p19iAssertProgress(t, "warm turn 1", recorder1, 4)
	if pool.Len() != 1 {
		t.Fatalf("pool holds %d sessions after turn 1, want 1", pool.Len())
	}

	opts2 := h.opts
	opts2.ResumeSessionID = turn1.SessionID
	turn2, elapsed2, recorder2 := h.drain(t, ctx, opts2, "t-realpi-warm-2")
	if turn2.Status != "completed" {
		t.Fatalf("turn 2 status = %q (error %q), want completed (logs:\n%s)", turn2.Status, turn2.Error, h.logs.String())
	}
	p19iAssertProgress(t, "warm turn 2", recorder2, 4)
	if pool.Len() != 1 {
		t.Fatalf("pool holds %d sessions after turn 2, want the parked process", pool.Len())
	}
	if reused := strings.Count(logs.String(), "pi warm session reused"); reused != 1 {
		t.Fatalf("warm reuse log lines = %d, want 1 (turn 2 must reuse the parked process); logs:\n%s", reused, logs.String())
	}
	t.Logf("warm pool: turn1=%s turn2=%s reused=true stub_calls=%d", elapsed1.Round(time.Millisecond), elapsed2.Round(time.Millisecond), stubCalls.Load())
}

// TestRealPiProgress_WarmCancelDoesNotPark cancels a streaming warm turn and
// asserts the process is not reused afterwards.
func TestRealPiProgress_WarmCancelDoesNotPark(t *testing.T) {
	const streamingCommand = `for i in $(seq 1 120); do echo tick-$i; sleep 0.5; done`
	logs := &p19iLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := agent.NewWarmSessionPool(agent.WarmSessionPoolConfig{IdleTTL: 5 * time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()
	h := p19iNewHarness(t, func(int32) string { return streamingCommand }, pool, logger, logs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := &p19MessageRecorder{Backend: h.backend}
	type outcome struct {
		result agent.Result
		err    error
	}
	ch := make(chan outcome, 1)
	go func() {
		result, _, err := h.d.executeAndDrain(ctx, recorder, "Use the bash tool for the shell command you were given. Do not do anything else.", h.opts, h.logger, "t-realpi-warm-cancel", "", new(atomic.Int32))
		ch <- outcome{result: result, err: err}
	}()

	p19iWaitProgress(t, recorder, 1, 30*time.Second)
	cancel()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("executeAndDrain: %v", got.err)
		}
		if got.result.Status != "cancelled" {
			t.Fatalf("status = %q (error %q), want cancelled", got.result.Status, got.result.Error)
		}
		if pool.Len() != 0 {
			t.Fatalf("cancelled streaming turn left %d sessions parked", pool.Len())
		}
		t.Logf("warm cancel: status=%s pooled=%d progress=%d", got.result.Status, pool.Len(), recorder.progressCount())
	case <-time.After(45 * time.Second):
		t.Fatal("executeAndDrain did not return after cancellation")
	}
}

func p19iWaitProgress(t *testing.T, recorder *p19MessageRecorder, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if count, _ := recorder.progress(); count >= want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	count, _ := recorder.progress()
	t.Fatalf("observed %d progress messages, want at least %d", count, want)
}

func requireLogContainsP19i(t *testing.T, logs string, fragments ...string) {
	t.Helper()
	for _, want := range fragments {
		if !strings.Contains(logs, want) {
			t.Fatalf("log missing %q in:\n%s", want, logs)
		}
	}
}

func (r *p19MessageRecorder) progressCount() int {
	count, _ := r.progress()
	return count
}
