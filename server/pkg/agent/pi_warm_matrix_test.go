package agent

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file exercises the warm Pi pool's bounded-failure matrix against the
// fake JSONL RPC runtime in pi_warm_test.go. Every shortened threshold is a
// test-only override of the production constant named in the test; production
// values remain: warm probe 5s (defaultPiWarmProbeTimeout), terminate grace 2s,
// turn-error recovery grace 10m (defaultPiTurnErrorGrace), daemon first-event
// and no-progress watchdogs 5m, short-tool watchdog 10m. Those daemon-level
// bounds carry their own conformance tests in internal/daemon.

func warmExecOptions(dir, resume string) ExecOptions {
	return ExecOptions{
		Cwd:                  dir,
		EnableTaskSupplement: true,
		ResumeSessionID:      resume,
		Timeout:              30 * time.Second,
	}
}

type warmTurnOutcome struct {
	result   Result
	text     string
	duration time.Duration
	err      error
}

func executeWarmTurn(ctx context.Context, backend Backend, prompt string, opts ExecOptions) warmTurnOutcome {
	started := time.Now()
	sess, err := backend.Execute(ctx, prompt, opts)
	if err != nil {
		return warmTurnOutcome{err: err, duration: time.Since(started)}
	}
	var text strings.Builder
	for msg := range sess.Messages {
		if msg.Type == MessageText {
			text.WriteString(msg.Content)
		}
	}
	res := <-sess.Result
	return warmTurnOutcome{result: res, text: text.String(), duration: time.Since(started)}
}

func runWarmTurn(t *testing.T, backend Backend, prompt string, opts ExecOptions) warmTurnOutcome {
	t.Helper()
	out := executeWarmTurn(context.Background(), backend, prompt, opts)
	if out.err != nil {
		t.Fatalf("Execute(%q): %v", prompt, out.err)
	}
	return out
}

func warmLaunchPIDs(t *testing.T, stateDir string) []int {
	t.Helper()
	fields := strings.Fields(readWarmState(t, stateDir, "launches"))
	pids := make([]int, 0, len(fields))
	for _, f := range fields {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("parse launch pid %q: %v", f, err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func warmLaunchEntries(t *testing.T, stateDir string) [][2]string {
	t.Helper()
	var entries [][2]string
	for _, line := range strings.Split(readWarmState(t, stateDir, "launch-sessions"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed launch-sessions line %q", line)
		}
		entries = append(entries, [2]string{parts[0], parts[1]})
	}
	return entries
}

func waitWarmLaunches(t *testing.T, stateDir string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if warmLaunchCount(t, stateDir) >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("want %d pi launches, got %d", want, warmLaunchCount(t, stateDir))
}

func warmPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

func waitWarmPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !warmPIDAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pid %d is still alive", pid)
}

func waitPiSessionUnlocked(t *testing.T, sessionPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		lock, ok, err := tryLockPiSessionFile(sessionPath)
		if err == nil && ok {
			releasePiSessionFileLock(lock)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session lock for %s was not released", sessionPath)
}

func killWarmPID(pid int) {
	if pid <= 0 {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}

func newMatrixPool(idleTTL time.Duration, maxIdle int) *WarmSessionPool {
	return NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: idleTTL, MaxIdle: maxIdle})
}

// TestPiWarmMatrixTimeoutShapes covers a turn that produces no first event,
// a turn that starts and goes silent, and a tool that never returns. Each is
// bounded by the execution deadline (test: 500ms; production uses the daemon
// first-event/no-progress 5m and short-tool 10m watchdogs for a 0 deadline),
// is not parked, leaves no process behind, and the session still resumes.
// The never-returning tool is a real child recorded in the turn's tool
// snapshot, so ownership is confirmed and cleanup must reap it and report a
// plain timeout rather than cleanup_unconfirmed.
func TestPiWarmMatrixTimeoutShapes(t *testing.T) {
	for _, tc := range []struct{ name, mode, wantStatus string }{
		{"no_first_event", "nofirst", "timeout"},
		{"hang_mid_run", "hang", "timeout"},
		{"tool_never_returns", "tool_forever", "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakePath := writeFakePiWarmScript(t)
			stateDir := t.TempDir()
			dir := t.TempDir()
			pool := newMatrixPool(time.Minute, 2)
			defer pool.Close()

			env := warmEnv(stateDir, "token-a", "task-1")
			env["FAKE_PI_MODE"] = tc.mode
			opts := ExecOptions{Cwd: dir, EnableTaskSupplement: true, Timeout: 500 * time.Millisecond}
			turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-"+tc.mode, opts)
			if turn1.result.Status != tc.wantStatus {
				t.Fatalf("status = %q (error %q), want %s", turn1.result.Status, turn1.result.Error, tc.wantStatus)
			}
			if !strings.Contains(turn1.result.Error, "timed out") {
				t.Fatalf("error = %q, want a timeout explanation", turn1.result.Error)
			}
			if strings.Contains(turn1.result.Error, "background processes may still be running") {
				t.Fatalf("error = %q, want confirmed cleanup for a tracked tool child", turn1.result.Error)
			}
			if got := pool.Len(); got != 0 {
				t.Fatalf("timed-out turn left %d sessions parked", got)
			}
			if turn1.duration > 5*time.Second {
				t.Fatalf("timeout took %s, want bounded well below the 30s deadline", turn1.duration)
			}
			pids := warmLaunchPIDs(t, stateDir)
			if len(pids) != 1 {
				t.Fatalf("want one launch, got %v", pids)
			}
			waitWarmPIDGone(t, pids[0])
			if tc.mode == "tool_forever" {
				toolPID, err := strconv.Atoi(strings.TrimSpace(readWarmState(t, stateDir, "tool-pid")))
				if err != nil {
					t.Fatalf("parse tool pid: %v", err)
				}
				waitWarmPIDGone(t, toolPID)
			}

			turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")),
				"TURN-RECOVER", warmExecOptions(dir, turn1.result.SessionID))
			if turn2.result.Status != "completed" {
				t.Fatalf("recovery status = %q (error %q)", turn2.result.Status, turn2.result.Error)
			}
			if got := warmLaunchCount(t, stateDir); got != 2 {
				t.Fatalf("recovery used %d launches, want a fresh second process", got)
			}
			if got := pool.Len(); got != 1 {
				t.Fatalf("pool holds %d after recovery, want 1", got)
			}
			t.Logf("%s: timed out in %s, not parked, no residual pid %d; recovery in %s",
				tc.name, turn1.duration.Round(time.Millisecond), pids[0], turn2.duration.Round(time.Millisecond))
		})
	}
}

// TestPiWarmMatrixExitBeforeSettleRecovers covers a runtime that emits
// agent_start and exits without the terminal frame. The turn must fail, not
// park, reap the process, and let the next turn resume on a fresh process.
func TestPiWarmMatrixExitBeforeSettleRecovers(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "exit_after_start"
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-EXIT", warmExecOptions(dir, ""))
	if turn1.result.Status != "failed" {
		t.Fatalf("status = %q (error %q), want failed", turn1.result.Status, turn1.result.Error)
	}
	if !strings.Contains(turn1.result.Error, "exited before agent_settled") {
		t.Fatalf("error = %q, want the early-exit explanation", turn1.result.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("early exit left %d sessions parked", got)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 1 {
		t.Fatalf("want one launch, got %v", pids)
	}
	waitWarmPIDGone(t, pids[0])

	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")),
		"TURN-RECOVER", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("recovery used %d launches, want 2", got)
	}
	t.Logf("early exit: turn failed in %s, recovery in %s", turn1.duration.Round(time.Millisecond), turn2.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixProviderRetryReusesProcess covers a provider error that Pi
// clears with an automatic retry: the turn completes, parks, and the follow-up
// turn reuses the same process and transcript.
func TestPiWarmMatrixProviderRetryReusesProcess(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "error_retry"
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-RETRY", warmExecOptions(dir, ""))
	if turn1.result.Status != "completed" {
		t.Fatalf("status = %q (error %q), want completed after retry", turn1.result.Status, turn1.result.Error)
	}
	if !strings.Contains(turn1.result.Output, "retried-after-429") {
		t.Fatalf("output = %q, want the retried attempt", turn1.result.Output)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("retried turn holds %d parked sessions, want 1", got)
	}

	env2 := warmEnv(stateDir, "token-b", "task-2")
	env2["FAKE_PI_MODE"] = "error_retry"
	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env2),
		"TURN-REUSE", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("turn 2 status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 1 {
		t.Fatalf("retry path used %d launches, want the parked process reused", got)
	}
	t.Logf("provider retry: turn1 %s, reused turn2 %s, one pid", turn1.duration.Round(time.Millisecond), turn2.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixUnretriedProviderErrorBoundedByGrace covers a provider error
// after which Pi neither retries nor settles. The turn-error guard must stop
// the runtime after its grace window (test: 400ms; production 10m), fail the
// turn, leave nothing parked, and let the next turn resume.
func TestPiWarmMatrixUnretriedProviderErrorBoundedByGrace(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "error_unretried"
	backend := newWarmPiBackend(t, fakePath, pool, env)
	backend.turnErrorGrace = 400 * time.Millisecond
	turn1 := runWarmTurn(t, backend, "TURN-401", warmExecOptions(dir, ""))
	if turn1.result.Status != "failed" {
		t.Fatalf("status = %q (error %q), want failed", turn1.result.Status, turn1.result.Error)
	}
	if !strings.Contains(turn1.result.Error, "provider 401") {
		t.Fatalf("error = %q, want the provider message", turn1.result.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("provider error left %d sessions parked", got)
	}
	if turn1.duration > 5*time.Second {
		t.Fatalf("grace bound took %s, want the shortened 400ms window plus cleanup", turn1.duration)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 1 {
		t.Fatalf("want one launch, got %v", pids)
	}
	waitWarmPIDGone(t, pids[0])

	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")),
		"TURN-RECOVER", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	t.Logf("unretried provider error: failed in %s (grace 400ms, production 10m), recovery in %s",
		turn1.duration.Round(time.Millisecond), turn2.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixSettledWithoutExitIsBoundedAndCloseCleans covers the
// terminal-frame-then-no-exit shape: the result must be published promptly
// after agent_settled even though the process keeps living, the process parks,
// and pool Close (daemon shutdown) still terminates it.
func TestPiWarmMatrixSettledWithoutExitIsBoundedAndCloseCleans(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "deaf"
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-SETTLED", warmExecOptions(dir, ""))
	if turn1.result.Status != "completed" {
		t.Fatalf("status = %q (error %q), want completed", turn1.result.Status, turn1.result.Error)
	}
	if turn1.duration > 5*time.Second {
		t.Fatalf("settled turn took %s; it must not wait for the process to exit", turn1.duration)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d, want the settled process parked", got)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 1 || !warmPIDAlive(pids[0]) {
		t.Fatalf("want the settled process still alive and parked, got pids=%v", pids)
	}

	if !pool.Close() {
		t.Fatal("pool Close reported an unclean shutdown")
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("pool holds %d after Close", got)
	}
	waitWarmPIDGone(t, pids[0])
	t.Logf("settled without exit: result in %s, parked, Close terminated pid %d", turn1.duration.Round(time.Millisecond), pids[0])
}

// TestPiWarmMatrixFingerprintChangesEvict covers a model change and a
// session-immutable environment change: both must evict the parked process
// synchronously, reap it, and serve the new turn on a fresh process.
func TestPiWarmMatrixFingerprintChangesEvict(t *testing.T) {
	t.Run("model", func(t *testing.T) {
		fakePath := writeFakePiWarmScript(t)
		stateDir := t.TempDir()
		dir := t.TempDir()
		pool := newMatrixPool(time.Minute, 2)
		defer pool.Close()

		env := warmEnv(stateDir, "token-a", "task-1")
		turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-ONE", warmExecOptions(dir, ""))
		if turn1.result.Status != "completed" {
			t.Fatalf("turn 1 status = %q (error %q)", turn1.result.Status, turn1.result.Error)
		}
		pids := warmLaunchPIDs(t, stateDir)
		if len(pids) != 1 {
			t.Fatalf("want one launch, got %v", pids)
		}

		opts := warmExecOptions(dir, turn1.result.SessionID)
		opts.Model = "another-model"
		turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-MODEL", opts)
		if turn2.result.Status != "completed" {
			t.Fatalf("turn 2 status = %q (error %q)", turn2.result.Status, turn2.result.Error)
		}
		if got := warmLaunchCount(t, stateDir); got != 2 {
			t.Fatalf("model change used %d launches, want eviction and respawn", got)
		}
		waitWarmPIDGone(t, pids[0])
		if got := pool.Len(); got != 1 {
			t.Fatalf("pool holds %d after model change, want 1", got)
		}
	})

	t.Run("static_env", func(t *testing.T) {
		fakePath := writeFakePiWarmScript(t)
		stateDir := t.TempDir()
		dir := t.TempDir()
		pool := newMatrixPool(time.Minute, 2)
		defer pool.Close()

		env1 := warmEnv(stateDir, "token-a", "task-1")
		env1["FAKE_STATIC_SETTING"] = "one"
		turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env1), "TURN-ONE", warmExecOptions(dir, ""))
		if turn1.result.Status != "completed" {
			t.Fatalf("turn 1 status = %q (error %q)", turn1.result.Status, turn1.result.Error)
		}
		pids := warmLaunchPIDs(t, stateDir)
		if len(pids) != 1 {
			t.Fatalf("want one launch, got %v", pids)
		}

		env2 := warmEnv(stateDir, "token-b", "task-2")
		env2["FAKE_STATIC_SETTING"] = "two"
		turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env2), "TURN-ENV", warmExecOptions(dir, turn1.result.SessionID))
		if turn2.result.Status != "completed" {
			t.Fatalf("turn 2 status = %q (error %q)", turn2.result.Status, turn2.result.Error)
		}
		if got := warmLaunchCount(t, stateDir); got != 2 {
			t.Fatalf("static env change used %d launches, want eviction and respawn", got)
		}
		waitWarmPIDGone(t, pids[0])
	})
}

// TestPiWarmMatrixSessionIsolation interleaves two sessions, checks each keeps
// its own process and transcript, and then runs both follow-up turns
// concurrently so the same parked pool is checked out from two goroutines.
func TestPiWarmMatrixSessionIsolation(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 4)
	defer pool.Close()

	a1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-a1")), "A-ONE", warmExecOptions(dir, ""))
	b1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-b1")), "B-ONE", warmExecOptions(dir, ""))
	a2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-a2")), "A-TWO", warmExecOptions(dir, a1.result.SessionID))
	b2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-b2")), "B-TWO", warmExecOptions(dir, b1.result.SessionID))
	for _, out := range []warmTurnOutcome{a1, b1, a2, b2} {
		if out.result.Status != "completed" {
			t.Fatalf("turn status = %q (error %q)", out.result.Status, out.result.Error)
		}
	}
	if a2.result.SessionID != a1.result.SessionID || b2.result.SessionID != b1.result.SessionID {
		t.Fatalf("session ids changed: %q -> %q, %q -> %q", a1.result.SessionID, a2.result.SessionID, b1.result.SessionID, b2.result.SessionID)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("two sessions used %d launches, want 2", got)
	}
	if got := pool.Len(); got != 2 {
		t.Fatalf("pool holds %d sessions, want 2", got)
	}
	entries := warmLaunchEntries(t, stateDir)
	pidBySession := make(map[string]string, len(entries))
	for _, e := range entries {
		pidBySession[e[1]] = e[0]
	}
	if pidBySession[a1.result.SessionID] == "" || pidBySession[b1.result.SessionID] == "" {
		t.Fatalf("launch sessions missing: %v", entries)
	}
	if pidBySession[a1.result.SessionID] == pidBySession[b1.result.SessionID] {
		t.Fatalf("both sessions were served by one pid: %v", entries)
	}
	transcriptA, err := os.ReadFile(a1.result.SessionID)
	if err != nil {
		t.Fatalf("read session A transcript: %v", err)
	}
	transcriptB, err := os.ReadFile(b1.result.SessionID)
	if err != nil {
		t.Fatalf("read session B transcript: %v", err)
	}
	if !strings.Contains(string(transcriptA), "A-ONE") || !strings.Contains(string(transcriptA), "A-TWO") || strings.Contains(string(transcriptA), "B-ONE") {
		t.Fatalf("session A transcript crossed sessions: %q", string(transcriptA))
	}
	if !strings.Contains(string(transcriptB), "B-ONE") || !strings.Contains(string(transcriptB), "B-TWO") || strings.Contains(string(transcriptB), "A-ONE") {
		t.Fatalf("session B transcript crossed sessions: %q", string(transcriptB))
	}

	backendA3 := newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-a3"))
	backendB3 := newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-b3"))
	ch := make(chan warmTurnOutcome, 2)
	go func() {
		ch <- executeWarmTurn(context.Background(), backendA3, "A-THREE", warmExecOptions(dir, a1.result.SessionID))
	}()
	go func() {
		ch <- executeWarmTurn(context.Background(), backendB3, "B-THREE", warmExecOptions(dir, b1.result.SessionID))
	}()
	for i := 0; i < 2; i++ {
		out := <-ch
		if out.err != nil {
			t.Fatalf("concurrent Execute: %v", out.err)
		}
		if out.result.Status != "completed" {
			t.Fatalf("concurrent status = %q (error %q)", out.result.Status, out.result.Error)
		}
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("concurrent reuse used %d launches, want the two parked processes", got)
	}
	if got := pool.Len(); got != 2 {
		t.Fatalf("pool holds %d after concurrent reuse, want 2", got)
	}
	t.Logf("isolation: sessions served by pids %v and %v; concurrent reuse had no cross-talk", pidBySession[a1.result.SessionID], pidBySession[b1.result.SessionID])
}

// TestPiWarmMatrixTTLExpiryRecovers covers idle-TTL eviction (test: 500ms;
// production DefaultWarmPoolIdleTTL 15m): the parked process is reaped, the
// session lock is released, and the next turn resumes on a fresh process.
func TestPiWarmMatrixTTLExpiryRecovers(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(500*time.Millisecond, 2)
	defer pool.Close()

	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-1")), "TURN-ONE", warmExecOptions(dir, ""))
	if turn1.result.Status != "completed" {
		t.Fatalf("turn 1 status = %q (error %q)", turn1.result.Status, turn1.result.Error)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 1 || !warmPIDAlive(pids[0]) {
		t.Fatalf("want one parked pid, got %v", pids)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && pool.Len() != 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("idle pool still holds %d sessions after the TTL", got)
	}
	waitWarmPIDGone(t, pids[0])
	waitPiSessionUnlocked(t, turn1.result.SessionID)

	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-AGAIN", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("post-TTL status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("post-TTL turn used %d launches, want a cold second process", got)
	}
	t.Logf("ttl: parked pid %d evicted after 500ms (production 15m); resumed cold in %s", pids[0], turn2.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixCapacityEvictionCleansProcess covers MaxIdle=1 LRU eviction
// with real processes: parking a second session must close the first process,
// release its lock, and let the first session cold-start again.
func TestPiWarmMatrixCapacityEvictionCleansProcess(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 1)
	defer pool.Close()

	a1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-a1")), "A-ONE", warmExecOptions(dir, ""))
	b1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-b1")), "B-ONE", warmExecOptions(dir, ""))
	if a1.result.Status != "completed" || b1.result.Status != "completed" {
		t.Fatalf("statuses = %q, %q", a1.result.Status, b1.result.Status)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 2 {
		t.Fatalf("want two launches, got %v", pids)
	}
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d, want capacity 1", got)
	}
	waitWarmPIDGone(t, pids[0])
	waitPiSessionUnlocked(t, a1.result.SessionID)

	a2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-a2")), "A-TWO", warmExecOptions(dir, a1.result.SessionID))
	if a2.result.Status != "completed" {
		t.Fatalf("capacity recovery status = %q (error %q)", a2.result.Status, a2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 3 {
		t.Fatalf("capacity recovery used %d launches, want 3", got)
	}
	waitWarmPIDGone(t, pids[1])
	if got := pool.Len(); got != 1 {
		t.Fatalf("pool holds %d after capacity recovery, want 1", got)
	}
	t.Logf("capacity: pid %d evicted by the second park; pid %d evicted by the third", pids[0], pids[1])
}

// TestPiWarmMatrixPoolCloseReleasesSession covers daemon shutdown: closing the
// pool terminates every parked process, and a new pool can resume the same
// transcript (the session lock is released).
func TestPiWarmMatrixPoolCloseReleasesSession(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)

	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-a", "task-1")), "TURN-ONE", warmExecOptions(dir, ""))
	if turn1.result.Status != "completed" {
		t.Fatalf("turn 1 status = %q (error %q)", turn1.result.Status, turn1.result.Error)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 1 || !warmPIDAlive(pids[0]) {
		t.Fatalf("want one parked pid, got %v", pids)
	}
	if !pool.Close() {
		t.Fatal("pool Close reported an unclean shutdown")
	}
	waitWarmPIDGone(t, pids[0])
	waitPiSessionUnlocked(t, turn1.result.SessionID)

	reopened := newMatrixPool(time.Minute, 2)
	defer reopened.Close()
	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, reopened, warmEnv(stateDir, "token-b", "task-2")), "TURN-TWO", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("post-shutdown resume status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("post-shutdown resume used %d launches, want 2", got)
	}
	t.Logf("pool close: pid %d terminated; session resumed on a fresh process in %s", pids[0], turn2.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixGarbageStdoutReused covers a non-JSON stdout line: it is
// ignored, the turn still completes, parks, and the process is reused.
func TestPiWarmMatrixGarbageStdoutReused(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "garbage"
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-ONE", warmExecOptions(dir, ""))
	if turn1.result.Status != "completed" {
		t.Fatalf("turn 1 status = %q (error %q)", turn1.result.Status, turn1.result.Error)
	}
	env2 := warmEnv(stateDir, "token-b", "task-2")
	env2["FAKE_PI_MODE"] = "garbage"
	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env2), "TURN-TWO", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("turn 2 status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 1 {
		t.Fatalf("garbage line used %d launches, want the process reused", got)
	}
	if !strings.Contains(turn2.result.Output, "TURN-TWO") || strings.Contains(turn2.result.Output, "TURN-ONE") {
		t.Fatalf("turn 2 output = %q", turn2.result.Output)
	}
}

// TestPiWarmMatrixStdoutOverflowRecovers covers a stdout line beyond
// agentStreamMaxLineBytes: the turn fails with the scanner error, the process
// is cleaned up and not parked, and the next turn spawns fresh.
func TestPiWarmMatrixStdoutOverflowRecovers(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "overflow"
	env["FAKE_PI_OVERFLOW_BYTES"] = strconv.Itoa(agentStreamMaxLineBytes + 1024)
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-OVERFLOW", warmExecOptions(dir, ""))
	if turn1.result.Status != "failed" {
		t.Fatalf("status = %q (error %q), want failed", turn1.result.Status, turn1.result.Error)
	}
	if !strings.Contains(turn1.result.Error, "stdout read error") {
		t.Fatalf("error = %q, want the scanner failure", turn1.result.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("overflow left %d sessions parked", got)
	}
	if turn1.duration > 15*time.Second {
		t.Fatalf("overflow cleanup took %s, want bounded", turn1.duration)
	}
	pids := warmLaunchPIDs(t, stateDir)
	if len(pids) != 1 {
		t.Fatalf("want one launch, got %v", pids)
	}
	waitWarmPIDGone(t, pids[0])

	turn2 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-RECOVER", warmExecOptions(dir, turn1.result.SessionID))
	if turn2.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", turn2.result.Status, turn2.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("recovery used %d launches, want 2", got)
	}
	t.Logf("overflow: failed in %s, not parked, recovery in %s", turn1.duration.Round(time.Millisecond), turn2.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixSameSessionConcurrentRejected covers two executions racing
// for one session: the first holds the transcript lock, the second reports the
// same transient resume rejection the direct path produces, and once the first
// is cancelled the session is usable again.
func TestPiWarmMatrixSameSessionConcurrentRejected(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "hang"
	ctx1, cancel1 := context.WithCancel(context.Background())
	firstCh := make(chan warmTurnOutcome, 1)
	go func() {
		firstCh <- executeWarmTurn(ctx1, newWarmPiBackend(t, fakePath, pool, env), "TURN-HELD", warmExecOptions(dir, ""))
	}()
	waitWarmLaunches(t, stateDir, 1)
	entries := warmLaunchEntries(t, stateDir)
	if len(entries) == 0 || entries[0][1] == "" {
		t.Fatalf("no launched session recorded: %v", entries)
	}
	sessionPath := entries[0][1]

	second := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-SECOND", warmExecOptions(dir, sessionPath))
	if second.result.Status != "failed" {
		t.Fatalf("second status = %q (error %q), want failed transient rejection", second.result.Status, second.result.Error)
	}
	if !second.result.ResumeRejectedTransient {
		t.Fatalf("second result = %+v, want ResumeRejectedTransient", second.result)
	}
	if !strings.Contains(second.result.Error, "already in use") {
		t.Fatalf("error = %q, want the in-use explanation", second.result.Error)
	}

	cancel1()
	first := <-firstCh
	if first.err != nil {
		t.Fatalf("first Execute: %v", first.err)
	}
	if first.result.Status != "aborted" {
		t.Fatalf("first status = %q (error %q), want aborted", first.result.Status, first.result.Error)
	}
	pids := warmLaunchPIDs(t, stateDir)
	waitWarmPIDGone(t, pids[0])
	waitPiSessionUnlocked(t, sessionPath)

	turn3 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-c", "task-3")), "TURN-RECOVER", warmExecOptions(dir, sessionPath))
	if turn3.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", turn3.result.Status, turn3.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("recovery used %d launches, want 2", got)
	}
	t.Logf("same-session race: rejection in %s; recovery in %s", second.duration.Round(time.Millisecond), turn3.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixEscapedToolContained covers a tool that leaves the process
// group via setsid, ignores SIGTERM, and keeps stdout inherited before the
// runtime settles and exits. The runtime's PID namespace owns it: the product
// must reclaim it without the test signalling it and must not report an
// unconfirmed cleanup for a boundary it verified empty.
func TestPiWarmMatrixEscapedToolContained(t *testing.T) {
	requirePiContainment(t)
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "tool_detached_exit"
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-ESCAPE", warmExecOptions(dir, ""))

	escapedPID := waitWarmToolPID(t, stateDir)
	// Failure hygiene only; passing means the product, not this kill, removed it.
	t.Cleanup(func() { killWarmPID(escapedPID) })

	if turn1.result.Status != "completed" {
		t.Fatalf("status = %q (error %q), want completed with verified cleanup", turn1.result.Status, turn1.result.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("escaped tool left %d sessions parked", got)
	}
	if warmPIDAlive(escapedPID) {
		t.Fatalf("detached tool pid %d survived the runtime's namespace teardown", escapedPID)
	}
	waitWarmPIDGone(t, escapedPID)
	waitPiSessionUnlocked(t, turn1.result.SessionID)

	recovery := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-RECOVER", warmExecOptions(dir, turn1.result.SessionID))
	if recovery.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", recovery.result.Status, recovery.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("recovery used %d launches, want 2", got)
	}
	t.Logf("contained escape: leader-first exit with a detached SIGTERM-ignoring tool reclaimed by product cleanup in %s; session resumed in %s", turn1.duration.Round(time.Millisecond), recovery.duration.Round(time.Millisecond))
}

// TestPiWarmMatrixEscapedToolUncontainedReported pins the degraded host mode
// (no unprivileged PID namespace, or MULTICA_PI_PID_NS=0): the pool cannot
// reclaim a setsid escape, so it must report cleanup_unconfirmed instead of a
// clean completion. The test kills the escape it knowingly let survive.
func TestPiWarmMatrixEscapedToolUncontainedReported(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is required to detach the tool from the process group")
	}
	t.Setenv("MULTICA_PI_PID_NS", "0")
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "tool_detached_exit"
	turn1 := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-ESCAPE", warmExecOptions(dir, ""))

	escapedPID, err := strconv.Atoi(strings.TrimSpace(readWarmState(t, stateDir, "tool-pid")))
	if err != nil {
		t.Fatalf("read escaped tool pid: %v", err)
	}
	t.Cleanup(func() { killWarmPID(escapedPID) })

	if turn1.result.Status != "cleanup_unconfirmed" {
		t.Fatalf("status = %q (error %q), want cleanup_unconfirmed", turn1.result.Status, turn1.result.Error)
	}
	if !strings.Contains(turn1.result.Error, "background processes may still be running") {
		t.Fatalf("error = %q, want the unconfirmed-cleanup warning", turn1.result.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("escaped tool left %d sessions parked", got)
	}
	if !warmPIDAlive(escapedPID) {
		t.Fatalf("detached tool pid %d did not survive the run; the escape setup failed", escapedPID)
	}

	killWarmPID(escapedPID)
	waitWarmPIDGone(t, escapedPID)
	t.Logf("uncontained escape: pid %d survived group cleanup (host has no namespace boundary), reported as cleanup_unconfirmed in %s; killed and confirmed gone", escapedPID, turn1.duration.Round(time.Millisecond))
}
