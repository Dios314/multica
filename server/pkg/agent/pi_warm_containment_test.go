package agent

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests pin the pooled-Pi process-ownership boundary. The fake runtime
// spawns a setsid tool that ignores SIGTERM and (for hold/hang) keeps the
// runtime's stdout inherited. Product code, not the test, must reclaim it on
// cancel, idle-TTL eviction, capacity eviction and pool Close; the only script
// kill below is failure hygiene so a broken run cannot leak a process.

func requirePiContainment(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is required to detach the tool from the process group")
	}
	if !piNamespaceSupported() {
		t.Skip("host cannot create an unprivileged user+PID namespace; containment is unavailable")
	}
}

func waitWarmToolPID(t *testing.T, stateDir string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw := strings.TrimSpace(readWarmState(t, stateDir, "tool-pid"))
		if raw != "" {
			pid, err := strconv.Atoi(raw)
			if err != nil {
				t.Fatalf("parse tool pid %q: %v", raw, err)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatal("tool pid was never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitWarmPoolEmpty(t *testing.T, pool *WarmSessionPool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if pool.Len() == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pool still holds %d sessions", pool.Len())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPiWarmContainmentCancel covers cancellation while a detached tool is in
// flight: the turn aborts, the escaped descendant is gone without the test
// killing it, and the same session resumes on the next round.
func TestPiWarmContainmentCancel(t *testing.T) {
	requirePiContainment(t)
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newMatrixPool(time.Minute, 2)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "tool_detached_hang"
	ctx, cancel := context.WithCancel(context.Background())
	outCh := make(chan warmTurnOutcome, 1)
	go func() {
		outCh <- executeWarmTurn(ctx, newWarmPiBackend(t, fakePath, pool, env), "TURN-CANCEL", warmExecOptions(dir, ""))
	}()
	escapedPID := waitWarmToolPID(t, stateDir)
	t.Cleanup(func() { killWarmPID(escapedPID) })

	cancel()
	out := <-outCh
	if out.err != nil {
		t.Fatalf("Execute: %v", out.err)
	}
	if out.result.Status != "aborted" {
		t.Fatalf("status = %q (error %q), want aborted", out.result.Status, out.result.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("cancelled run left %d sessions parked", got)
	}
	waitWarmPIDGone(t, escapedPID)
	waitPiSessionUnlocked(t, out.result.SessionID)

	recovery := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-RECOVER", warmExecOptions(dir, out.result.SessionID))
	if recovery.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", recovery.result.Status, recovery.result.Error)
	}
	t.Logf("cancel: detached tool reclaimed by product cleanup in %s; session resumed in %s", out.duration.Round(time.Millisecond), recovery.duration.Round(time.Millisecond))
}

// newHoldPool builds a pool whose idle TTL and sweep are short enough for a
// regression test while keeping the production wiring (timers + wall sweep).
func newHoldPool(ttl time.Duration, maxIdle int) *WarmSessionPool {
	return NewWarmSessionPool(WarmSessionPoolConfig{
		IdleTTL:       ttl,
		MaxIdle:       maxIdle,
		SweepInterval: 20 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

// TestPiWarmContainmentTTLEviction covers idle eviction of a parked runtime
// that left an escaped, SIGTERM-ignoring descendant holding its stdout. The
// timer/sweep must reclaim both the runtime and the descendant.
func TestPiWarmContainmentTTLEviction(t *testing.T) {
	requirePiContainment(t)
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	pool := newHoldPool(300*time.Millisecond, 4)
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "tool_detached_hold"
	turn := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, env), "TURN-HOLD", warmExecOptions(dir, ""))
	if turn.result.Status != "completed" {
		t.Fatalf("status = %q (error %q)", turn.result.Status, turn.result.Error)
	}
	escapedPID := waitWarmToolPID(t, stateDir)
	t.Cleanup(func() { killWarmPID(escapedPID) })
	if !warmPIDAlive(escapedPID) {
		t.Fatalf("detached tool pid %d was not alive while parked; the escape setup failed", escapedPID)
	}
	if pool.Len() != 1 {
		t.Fatalf("pool.Len() while parked = %d, want 1", pool.Len())
	}

	start := time.Now()
	waitWarmPoolEmpty(t, pool, 5*time.Second)
	waitWarmPIDGone(t, escapedPID)
	waitPiSessionUnlocked(t, turn.result.SessionID)

	recovery := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, warmEnv(stateDir, "token-b", "task-2")), "TURN-RECOVER", warmExecOptions(dir, turn.result.SessionID))
	if recovery.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", recovery.result.Status, recovery.result.Error)
	}
	if got := warmLaunchCount(t, stateDir); got != 2 {
		t.Fatalf("recovery used %d launches, want 2", got)
	}
	t.Logf("ttl eviction: parked runtime and escaped descendant reclaimed in %s", time.Since(start).Round(time.Millisecond))
}

// TestPiWarmContainmentCapacityEvictionAndClose covers LRU capacity eviction
// and pool Close with escaped descendants: the evicted neighbor dies, the
// surviving neighbor is untouched, and Close reclaims everything cleanly.
func TestPiWarmContainmentCapacityEvictionAndClose(t *testing.T) {
	requirePiContainment(t)
	fakePath := writeFakePiWarmScript(t)
	stateA := t.TempDir()
	stateB := t.TempDir()
	dir := t.TempDir()
	pool := newHoldPool(time.Hour, 1)
	defer pool.Close()

	envA := warmEnv(stateA, "token-a", "task-a")
	envA["FAKE_PI_MODE"] = "tool_detached_hold"
	poolA := newWarmPiBackend(t, fakePath, pool, envA)
	turnA := runWarmTurn(t, poolA, "TURN-A", warmExecOptions(dir, ""))
	if turnA.result.Status != "completed" {
		t.Fatalf("A status = %q (error %q)", turnA.result.Status, turnA.result.Error)
	}
	toolA := waitWarmToolPID(t, stateA)
	t.Cleanup(func() { killWarmPID(toolA) })

	envB := warmEnv(stateB, "token-b", "task-b")
	envB["FAKE_PI_MODE"] = "tool_detached_hold"
	turnB := runWarmTurn(t, newWarmPiBackend(t, fakePath, pool, envB), "TURN-B", warmExecOptions(dir, ""))
	if turnB.result.Status != "completed" {
		t.Fatalf("B status = %q (error %q)", turnB.result.Status, turnB.result.Error)
	}
	toolB := waitWarmToolPID(t, stateB)
	t.Cleanup(func() { killWarmPID(toolB) })

	// Parking B at MaxIdle=1 evicted A. Only A's tree may die.
	waitWarmPIDGone(t, toolA)
	if !warmPIDAlive(toolB) {
		t.Fatalf("capacity eviction of A also killed neighbor B's tool %d", toolB)
	}
	if pool.Len() != 1 {
		t.Fatalf("pool.Len() after capacity eviction = %d, want 1", pool.Len())
	}
	waitPiSessionUnlocked(t, turnA.result.SessionID)

	if !pool.Close() {
		t.Fatal("pool.Close() reported an unconfirmed cleanup")
	}
	waitWarmPIDGone(t, toolB)
	waitPiSessionUnlocked(t, turnB.result.SessionID)

	recoveryPool := newMatrixPool(time.Minute, 2)
	defer recoveryPool.Close()
	recovery := runWarmTurn(t, newWarmPiBackend(t, fakePath, recoveryPool, warmEnv(stateA, "token-c", "task-c")), "TURN-RECOVER", warmExecOptions(dir, turnA.result.SessionID))
	if recovery.result.Status != "completed" {
		t.Fatalf("recovery status = %q (error %q)", recovery.result.Status, recovery.result.Error)
	}
	t.Logf("capacity: A reclaimed on park of B in %s; pool.Close reclaimed B; session A resumed in %s", turnB.duration.Round(time.Millisecond), recovery.duration.Round(time.Millisecond))
}
