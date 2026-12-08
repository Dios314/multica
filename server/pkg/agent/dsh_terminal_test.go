package agent

import (
	"context"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestDshTerminalResultDoesNotWaitForProcessExit is failure mode #8 for DSH:
// the bridge sends its authoritative result frame and then keeps running. The
// result must be handed over after a bounded stop, not held until the process
// chooses to exit.
func TestDshTerminalResultDoesNotWaitForProcessExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}

	bin := writeDshFixture(t, `
printf '%s\n' '{"v":1,"type":"ready","runtime":"dsh","plugin_version":"test","capabilities":{}}'
IFS= read -r execute
printf '%s\n' '{"v":1,"type":"session","request_id":"task-terminal","session_id":"session-terminal","resumed":false}'
printf '%s\n' '{"v":1,"type":"text","request_id":"task-terminal","content":"done"}'
printf '%s\n' '{"v":1,"type":"result","request_id":"task-terminal","status":"completed","session_id":"session-terminal","output":"done","resume_rejected":false}'
exec sleep 300
`)
	b, err := New("dsh", Config{ExecutablePath: bin, TaskID: "task-terminal", Logger: slog.Default()})
	if err != nil {
		t.Fatalf("new dsh backend: %v", err)
	}
	start := time.Now()
	session, err := b.Execute(context.Background(), "say done", ExecOptions{
		Cwd:     t.TempDir(),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	go func() {
		for range session.Messages {
		}
	}()

	select {
	case result := <-session.Result:
		if result.Status != "completed" || result.Output != "done" {
			t.Fatalf("result = %+v, want the terminal frame's outcome", result)
		}
		if session.TerminalObserved == nil || !session.TerminalObserved() {
			t.Fatal("result frame must publish the terminal boundary")
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("terminal result took %s to hand over; it must not wait for process exit", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dsh held its result until the process exited")
	}
}

// TestDshTerminalResultReportsUnconfirmedCleanup covers the unconfirmable
// variant: the bridge ignores the graceful stop, so the daemon has to kill it
// and the run must report cleanup_unconfirmed instead of a clean completion.
func TestDshTerminalResultReportsUnconfirmedCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}

	bin := writeDshFixture(t, `
trap '' TERM
printf '%s\n' '{"v":1,"type":"ready","runtime":"dsh","plugin_version":"test","capabilities":{}}'
IFS= read -r execute
printf '%s\n' '{"v":1,"type":"session","request_id":"task-unkillable","session_id":"session-unkillable","resumed":false}'
printf '%s\n' '{"v":1,"type":"result","request_id":"task-unkillable","status":"completed","session_id":"session-unkillable","output":"done","resume_rejected":false}'
sleep 300
`)
	b, err := New("dsh", Config{ExecutablePath: bin, TaskID: "task-unkillable", Logger: slog.Default()})
	if err != nil {
		t.Fatalf("new dsh backend: %v", err)
	}
	start := time.Now()
	session, err := b.Execute(context.Background(), "say done", ExecOptions{
		Cwd:     t.TempDir(),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	go func() {
		for range session.Messages {
		}
	}()

	select {
	case result := <-session.Result:
		if result.Status != "cleanup_unconfirmed" {
			t.Fatalf("status = %q, want cleanup_unconfirmed (error=%q)", result.Status, result.Error)
		}
		if !strings.Contains(result.Error, "did not exit after its terminal result") {
			t.Fatalf("error = %q, want the forced-stop explanation", result.Error)
		}
		if elapsed := time.Since(start); elapsed > 15*time.Second {
			t.Fatalf("unconfirmed cleanup took %s; the stop must stay bounded", elapsed)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("dsh never reported its unconfirmed cleanup")
	}
}
