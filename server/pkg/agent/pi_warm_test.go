package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePiWarmScript speaks Pi's JSONL RPC protocol well enough for the pool
// tests: get_state probes, prompted runs, and the three failure shapes the
// pool must survive (deaf after settling, hang mid-run, normal EOF exit).
const fakePiWarmScript = `#!/bin/sh
set -u
state="${FAKE_PI_STATE:?}"
mkdir -p "$state"
echo "$$" >> "$state/launches"
session=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session" ]; then session="$a"; fi
  prev="$a"
done
if [ -n "${FAKE_PI_STARTUP_DELAY:-}" ]; then sleep "$FAKE_PI_STARTUP_DELAY"; fi
turn=0
mode="${FAKE_PI_MODE:-normal}"
while IFS= read -r line; do
  case "$line" in
    *'"type":"get_state"'*)
      if [ "$mode" = "deaf" ] && [ "$turn" -ge 1 ]; then continue; fi
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","type":"response","command":"get_state","success":true,"data":{"isStreaming":false,"sessionFile":"%s","sessionId":"fake"}}\n' "$id" "$session"
      ;;
    *'"type":"prompt"'*)
      turn=$((turn+1))
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      msg=$(printf '%s\n' "$line" | sed -n 's/.*"message":"\([^"]*\)".*/\1/p')
      token=""
      if [ -n "${MULTICA_TASK_ENV_FILE:-}" ] && [ -f "$MULTICA_TASK_ENV_FILE" ]; then
        token=$(sed -n 's/.*"MULTICA_TOKEN":"\([^"]*\)".*/\1/p' "$MULTICA_TASK_ENV_FILE")
      fi
      printf '%s' "$token" > "$state/overlay-$turn"
      printf '%s' "${MULTICA_TOKEN:-}" > "$state/static-token-$turn"
      printf '{"type":"response","id":"%s","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$id"
      printf '%s\n' '{"type":"agent_start"}'
      printf '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"%s|overlay=%s|static=%s"}}\n' "$msg" "$token" "${MULTICA_TOKEN:-}"
      if [ "$mode" = "hang" ]; then cat >/dev/null; exit 0; fi
      printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"fake","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2},"stopReason":"stop"}}'
      printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}]}'
      printf '%s\n' '{"type":"agent_settled","aborted":false}'
      printf '%s\n' "$msg" >> "$session"
      if [ "$mode" = "deaf" ]; then exec sleep 600; fi
      ;;
  esac
done
`

type piWarmTestLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *piWarmTestLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *piWarmTestLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func writeFakePiWarmScript(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake Pi RPC runtime is a POSIX shell script")
	}
	// newPiSessionPath writes under $HOME/.multica; keep the developer's real
	// Pi session directory out of the test.
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "pi")
	writeTestExecutable(t, path, []byte(fakePiWarmScript))
	return path
}

func newWarmPiBackend(t *testing.T, fakePath string, pool *WarmSessionPool, env map[string]string) *piBackend {
	t.Helper()
	backend, err := New("pi", Config{
		ExecutablePath: fakePath,
		Logger:         slog.New(slog.NewTextHandler(&piWarmTestLog{}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Env:            env,
		WarmPool:       pool,
	})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	pb, ok := backend.(*piBackend)
	if !ok {
		t.Fatalf("New(pi) returned %T, want *piBackend", backend)
	}
	pb.terminateGrace = 300 * time.Millisecond
	pb.warmProbeTimeout = 300 * time.Millisecond
	return pb
}

type warmTurnRun struct {
	result   Result
	text     string
	duration time.Duration
}

func runWarmPiTurn(t *testing.T, backend Backend, dir, prompt, resume string) warmTurnRun {
	t.Helper()
	started := time.Now()
	sess, err := backend.Execute(context.Background(), prompt, ExecOptions{
		Cwd:                  dir,
		EnableTaskSupplement: true,
		ResumeSessionID:      resume,
		Timeout:              30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute(%q): %v", prompt, err)
	}
	var text strings.Builder
	for msg := range sess.Messages {
		if msg.Type == MessageText {
			text.WriteString(msg.Content)
		}
	}
	res := <-sess.Result
	return warmTurnRun{result: res, text: text.String(), duration: time.Since(started)}
}

func warmEnv(stateDir, token, taskID string) map[string]string {
	return map[string]string{
		"FAKE_PI_STATE":   stateDir,
		"MULTICA_TOKEN":   token,
		"MULTICA_TASK_ID": taskID,
	}
}

func readWarmState(t *testing.T, stateDir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func warmLaunchCount(t *testing.T, stateDir string) int {
	t.Helper()
	return len(strings.Fields(readWarmState(t, stateDir, "launches")))
}

// TestPiWarmPoolReusesProcessAcrossTurns proves consecutive turns of one
// session share a single Pi RPC process: one spawn/one PID, per-turn outputs
// that do not cross, both prompts in one transcript, and per-turn credentials
// delivered through the task-env overlay instead of the static environment.
func TestPiWarmPoolReusesProcessAcrossTurns(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(&piWarmTestLog{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()

	env1 := warmEnv(stateDir, "token-a", "task-1")
	env1["FAKE_PI_STARTUP_DELAY"] = "0.6"
	env2 := warmEnv(stateDir, "token-b", "task-2")
	env2["FAKE_PI_STARTUP_DELAY"] = "0.6"

	turn1 := runWarmPiTurn(t, newWarmPiBackend(t, fakePath, pool, env1), dir, "TURN-ONE", "")
	if turn1.result.Status != "completed" {
		t.Fatalf("turn 1 status = %q, error = %q", turn1.result.Status, turn1.result.Error)
	}
	if turn1.result.SessionID == "" {
		t.Fatal("turn 1 returned no session id")
	}
	if !strings.Contains(turn1.result.Output, "TURN-ONE") {
		t.Fatalf("turn 1 output = %q, want TURN-ONE", turn1.result.Output)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d sessions after turn 1, want 1", got)
	}

	turn2 := runWarmPiTurn(t, newWarmPiBackend(t, fakePath, pool, env2), dir, "TURN-TWO", turn1.result.SessionID)
	if turn2.result.Status != "completed" {
		t.Fatalf("turn 2 status = %q, error = %q", turn2.result.Status, turn2.result.Error)
	}
	if turn2.result.SessionID != turn1.result.SessionID {
		t.Fatalf("turn 2 session = %q, want %q", turn2.result.SessionID, turn1.result.SessionID)
	}
	if !strings.Contains(turn2.result.Output, "TURN-TWO") {
		t.Fatalf("turn 2 output = %q, want TURN-TWO", turn2.result.Output)
	}
	if strings.Contains(turn2.result.Output, "TURN-ONE") {
		t.Fatalf("turn 2 output leaked turn 1: %q", turn2.result.Output)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d sessions after turn 2, want 1", got)
	}

	if launches := warmLaunchCount(t, stateDir); launches != 1 {
		t.Fatalf("pi was started %d times, want one process serving both turns", launches)
	}
	pids := strings.Fields(readWarmState(t, stateDir, "launches"))
	if len(pids) != 1 {
		t.Fatalf("want one pid, got %v", pids)
	}

	if got := readWarmState(t, stateDir, "overlay-1"); got != "token-a" {
		t.Fatalf("turn 1 overlay token = %q, want token-a", got)
	}
	if got := readWarmState(t, stateDir, "overlay-2"); got != "token-b" {
		t.Fatalf("turn 2 overlay token = %q, want token-b (overlay was not refreshed)", got)
	}
	if got := readWarmState(t, stateDir, "static-token-1"); got == "token-a" {
		t.Fatalf("turn 1 task token leaked into the pooled static env: %q", got)
	}
	if got := readWarmState(t, stateDir, "static-token-2"); got == "token-b" {
		t.Fatalf("turn 2 task token leaked into the pooled static env: %q", got)
	}

	transcript, err := os.ReadFile(turn1.result.SessionID)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	for _, want := range []string{"TURN-ONE", "TURN-TWO"} {
		if !strings.Contains(string(transcript), want) {
			t.Fatalf("transcript %q missing %q", string(transcript), want)
		}
	}

	t.Logf("startup cost: cold turn %s, warm turn %s (fake startup delay 600ms)",
		turn1.duration.Round(time.Millisecond), turn2.duration.Round(time.Millisecond))
	if turn1.duration < turn2.duration+250*time.Millisecond {
		t.Fatalf("warm turn (%s) did not skip the cold startup cost (%s)", turn2.duration, turn1.duration)
	}
}

// TestPiWarmPoolEvictsUnresponsiveProcess proves a parked process that stops
// answering get_state is evicted, closed, and replaced so the next turn still
// completes on a fresh process.
func TestPiWarmPoolEvictsUnresponsiveProcess(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(&piWarmTestLog{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()

	env1 := warmEnv(stateDir, "token-a", "task-1")
	env1["FAKE_PI_MODE"] = "deaf"
	env2 := warmEnv(stateDir, "token-b", "task-2")
	env2["FAKE_PI_MODE"] = "deaf"

	turn1 := runWarmPiTurn(t, newWarmPiBackend(t, fakePath, pool, env1), dir, "TURN-ONE", "")
	if turn1.result.Status != "completed" {
		t.Fatalf("turn 1 status = %q, error = %q", turn1.result.Status, turn1.result.Error)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d sessions after turn 1, want 1", got)
	}

	turn2 := runWarmPiTurn(t, newWarmPiBackend(t, fakePath, pool, env2), dir, "TURN-TWO", turn1.result.SessionID)
	if turn2.result.Status != "completed" {
		t.Fatalf("turn 2 status = %q, error = %q", turn2.result.Status, turn2.result.Error)
	}
	if !strings.Contains(turn2.result.Output, "TURN-TWO") || strings.Contains(turn2.result.Output, "TURN-ONE") {
		t.Fatalf("turn 2 output = %q, want only TURN-TWO", turn2.result.Output)
	}
	if launches := warmLaunchCount(t, stateDir); launches != 2 {
		t.Fatalf("pi was started %d times, want the deaf process evicted and rebuilt (2)", launches)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d sessions after the rebuilt turn, want 1", got)
	}
}

// TestPiWarmPoolCancelledTurnNotParked proves a cancelled turn terminates its
// process instead of returning it to the pool.
func TestPiWarmPoolCancelledTurnNotParked(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(&piWarmTestLog{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "hang"
	backend := newWarmPiBackend(t, fakePath, pool, env)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	sess, err := backend.Execute(ctx, "TURN-HANG", ExecOptions{
		Cwd:                  dir,
		EnableTaskSupplement: true,
		Timeout:              30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for range sess.Messages {
	}
	res := <-sess.Result
	cancel()
	if res.Status != "aborted" {
		t.Fatalf("status = %q (error %q), want aborted", res.Status, res.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("cancelled turn left %d sessions parked", got)
	}
	if launches := warmLaunchCount(t, stateDir); launches != 1 {
		t.Fatalf("pi was started %d times, want 1", launches)
	}
}

// TestPiWarmPoolDisabledRegression proves the pool-disabled path still runs
// each turn as a fresh RPC process with isolated output and the same resumed
// session.
func TestPiWarmPoolDisabledRegression(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	env1 := warmEnv(stateDir, "token-a", "task-1")
	env2 := warmEnv(stateDir, "token-b", "task-2")

	turn1 := runWarmPiTurn(t, newWarmPiBackend(t, fakePath, nil, env1), dir, "TURN-ONE", "")
	if turn1.result.Status != "completed" {
		t.Fatalf("turn 1 status = %q, error = %q", turn1.result.Status, turn1.result.Error)
	}
	turn2 := runWarmPiTurn(t, newWarmPiBackend(t, fakePath, nil, env2), dir, "TURN-TWO", turn1.result.SessionID)
	if turn2.result.Status != "completed" {
		t.Fatalf("turn 2 status = %q, error = %q", turn2.result.Status, turn2.result.Error)
	}
	if turn2.result.SessionID != turn1.result.SessionID {
		t.Fatalf("turn 2 session = %q, want %q", turn2.result.SessionID, turn1.result.SessionID)
	}
	if !strings.Contains(turn2.result.Output, "TURN-TWO") || strings.Contains(turn2.result.Output, "TURN-ONE") {
		t.Fatalf("turn 2 output = %q, want only TURN-TWO", turn2.result.Output)
	}
	if launches := warmLaunchCount(t, stateDir); launches != 2 {
		t.Fatalf("pool-disabled run started pi %d times, want one process per turn (2)", launches)
	}
}
