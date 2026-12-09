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
// tests: get_state probes, prompted runs, and the failure shapes the pool must
// survive (deaf after settling, hang mid-run, no first event, a tool that never
// returns, early exit, provider errors with and without retry, garbage stdout,
// an oversized line, and detached tools that escape the process group while
// ignoring SIGTERM).
// The pool may run the runtime as init of a PID namespace, where $$ and $! are
// namespace pids, so every recorded pid is the host pid read from
// /proc/self/status (falling back to $$ where /proc is unavailable).
// FAKE_PI_OVERFLOW_BYTES sizes the oversized line from the test so the cap
// stays tied to agentStreamMaxLineBytes.
const fakePiWarmScript = `#!/bin/sh
set -u
state="${FAKE_PI_STATE:?}"
mkdir -p "$state"
session=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session" ]; then session="$a"; fi
  prev="$a"
done
host_pid=
if [ -r /proc/self/status ]; then
  while IFS= read -r l; do
    case $l in
      *Pid:*) host_pid=${l##*Pid:}; set -- $host_pid; host_pid=$1; break;;
    esac
  done < /proc/self/status
fi
[ -n "$host_pid" ] || host_pid=$$
echo "$host_pid" >> "$state/launches"
printf '%s\t%s\n' "$host_pid" "$session" >> "$state/launch-sessions"
# Tools record their own host pid. detached_tool leaves the runtime's process
# group and session (setsid), ignores SIGTERM, and keeps stdout inherited.
group_tool='hp=
while IFS= read -r l; do case $l in *Pid:*) hp=${l##*Pid:}; set -- $hp; hp=$1; break;; esac; done < /proc/self/status
[ -n "$hp" ] || hp=$$
echo "$hp" > "$FAKE_PI_STATE/tool-pid"
exec sleep 600'
detached_tool='hp=
while IFS= read -r l; do case $l in *Pid:*) hp=${l##*Pid:}; set -- $hp; hp=$1; break;; esac; done < /proc/self/status
[ -n "$hp" ] || hp=$$
echo "$hp" > "$FAKE_PI_STATE/tool-pid"
trap "" TERM
while :; do sleep 600; done'
wait_tool_pid() {
  i=0
  while [ ! -s "$state/tool-pid" ] && [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
}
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
      if [ "$mode" = "nofirst" ]; then continue; fi
      printf '%s\n' '{"type":"agent_start"}'
      if [ "$mode" = "exit_after_start" ]; then exit 0; fi
      if [ "$mode" = "overflow" ]; then
        printf '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"overflow'
        head -c "${FAKE_PI_OVERFLOW_BYTES:-2097152}" /dev/zero | tr '\0' 'x'
        printf '"}}\n'
        cat >/dev/null
        exit 0
      fi
      printf '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"%s|overlay=%s|static=%s"}}\n' "$msg" "$token" "${MULTICA_TOKEN:-}"
      if [ "$mode" = "hang" ]; then cat >/dev/null; exit 0; fi
      if [ "$mode" = "tool_forever" ]; then
        sh -c "$group_tool" >/dev/null 2>&1 &
        wait_tool_pid
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"tool-hang","toolName":"never_returns","args":{}}'
        cat >/dev/null
        exit 0
      fi
      if [ "$mode" = "tool_detached_exit" ]; then
        # Keep stdout closed here: unlike hold/hang, this mode documents the
        # ancestry lost before cleanup, not an inherited-pipe stall.
        setsid sh -c "$detached_tool" >/dev/null 2>&1 &
        wait_tool_pid
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"tool-escape","toolName":"detached_sleep","args":{}}'
        printf '%s\n' '{"type":"agent_settled","aborted":false}'
        exit 0
      fi
      if [ "$mode" = "tool_detached_hold" ]; then
        setsid sh -c "$detached_tool" &
        wait_tool_pid
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"tool-hold","toolName":"detached_sleep","args":{}}'
        printf '%s\n' '{"type":"tool_execution_end","toolCallId":"tool-hold","toolName":"detached_sleep","result":{"content":[{"type":"text","text":"detached"}]}}'
        printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"fake","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2},"stopReason":"stop"}}'
        printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}]}'
        printf '%s\n' '{"type":"agent_settled","aborted":false}'
        printf '%s\n' "$msg" >> "$session"
        continue
      fi
      if [ "$mode" = "tool_detached_hang" ]; then
        setsid sh -c "$detached_tool" &
        wait_tool_pid
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"tool-hang","toolName":"detached_sleep","args":{}}'
        cat >/dev/null
        exit 0
      fi
      if [ "$mode" = "tool_updates" ]; then
        printf '%s\n' '{"type":"turn_start"}'
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"call-warm","toolName":"bash","args":{}}'
        printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-warm","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"a"}],"details":{}}}'
        printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-warm","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"a"}],"details":{}}}'
        printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-warm","toolName":"bash","args":{},"partialResult":{"content":[],"details":{}}}'
        printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-warm","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":""}],"details":{}}}'
        printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-warm","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"ab"}],"details":{}}}'
        printf '%s\n' '{"type":"tool_execution_end","toolCallId":"call-warm","toolName":"bash","result":{"content":[{"type":"text","text":"done"}]}}'
        printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"fake","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2},"stopReason":"stop"}}'
        printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}]}'
        printf '%s\n' '{"type":"agent_settled","aborted":false}'
        printf '%s\n' "$msg" >> "$session"
        continue
      fi
      if [ "$mode" = "tool_updates_stream" ]; then
        printf '%s\n' '{"type":"turn_start"}'
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"call-stream","toolName":"bash","args":{}}'
        acc=""
        while :; do
          acc="${acc}x"
          printf '{"type":"tool_execution_update","toolCallId":"call-stream","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"%s"}],"details":{}}}\n' "$acc"
          sleep 0.1
        done
      fi
      if [ "$mode" = "garbage" ]; then printf '%s\n' 'this line is not json'; fi
      if [ "$mode" = "error_retry" ]; then
        printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"fake","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2},"stopReason":"error","errorMessage":"provider 429 rate limited"}}'
        printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"provider 429 rate limited"}],"willRetry":true}'
        printf '%s\n' '{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":10,"errorMessage":"provider 429 rate limited"}'
        printf '%s\n' '{"type":"agent_start"}'
        printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"retried-after-429"}}'
        printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"fake","usage":{"input":2,"output":2,"cacheRead":0,"cacheWrite":0,"totalTokens":4},"stopReason":"stop"}}'
        printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}'
        printf '%s\n' '{"type":"agent_settled","aborted":false}'
        printf '%s\n' "$msg" >> "$session"
        continue
      fi
      if [ "$mode" = "error_unretried" ]; then
        printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"fake","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2},"stopReason":"error","errorMessage":"provider 401 unauthorized"}}'
        printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"provider 401 unauthorized"}],"willRetry":false}'
        cat >/dev/null
        exit 0
      fi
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
	t.Logf("probe timeout: turn 2 took %s with the shortened 300ms probe (production defaultPiWarmProbeTimeout 5s)",
		turn2.duration.Round(time.Millisecond))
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
