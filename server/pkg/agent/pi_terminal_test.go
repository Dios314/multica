package agent

import (
	"context"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestPiRPCSettledThenSleepingCompletesOnTime is failure mode #8 for Pi: the
// runtime emits agent_settled and then never exits. The settled frame is the
// run's outcome, so the adapter must stop waiting for the process after its
// bounded grace, clean up in the background, and hand over the result instead
// of holding the daemon's runtime slot for the process's whole sleep.
func TestPiRPCSettledThenSleepingCompletesOnTime(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	fakePath := filepath.Join(t.TempDir(), "pi")
	writeTestExecutable(t, fakePath, []byte("#!/bin/sh\n"+
		"IFS= read -r prompt\n"+
		`printf '%s\n' '{"type":"agent_start"}'`+"\n"+
		`printf '%s\n' '{"type":"response","id":"initial-prompt","command":"prompt","success":true,"data":{"disposition":"handled"}}'`+"\n"+
		`printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}'`+"\n"+
		`printf '%s\n' '{"type":"agent_settled"}'`+"\n"+
		"exec sleep 300\n"))
	backend, err := New("pi", Config{ExecutablePath: fakePath, Logger: slog.Default()})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	backend.(*piBackend).terminateGrace = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	session, err := backend.Execute(ctx, "prompt-ignored", ExecOptions{
		Cwd:                  t.TempDir(),
		EnableTaskSupplement: true,
		Timeout:              20 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if session.Probe == nil {
		t.Fatal("RPC mode must advertise an in-session probe")
	}
	go func() {
		for range session.Messages {
		}
	}()

	result := waitPiResult(t, session, 10*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed (agent_settled outranks process exit)", result)
	}
	if !strings.Contains(result.Output, "done") {
		t.Fatalf("output = %q, want the settled turn text", result.Output)
	}
	if session.TerminalObserved == nil || !session.TerminalObserved() {
		t.Fatal("agent_settled must publish the terminal boundary before Result")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("settled run took %s to hand over its result; it must not wait for process exit", elapsed)
	}
}

// TestPiPrintModeSessionHasNoProbe pins the run-mode degradation. Print mode
// (-p --mode json) has no get_state command, so a probe there could only ever
// fail and would force-stop a healthy run. Nil Probe degrades the session to
// the daemon's shortened silence budget instead.
func TestPiPrintModeSessionHasNoProbe(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	backend := newPiTestBackend(t, piEventStreamScript([]string{
		`{"type":"agent_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}`,
		`{"type":"agent_end","messages":[],"willRetry":false}`,
	}), 0)
	session, err := backend.Execute(context.Background(), "prompt-ignored", ExecOptions{
		Cwd:     t.TempDir(),
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if session.Probe != nil {
		t.Fatal("print mode advertised an in-session probe")
	}
	go func() {
		for range session.Messages {
		}
	}()
	result := waitPiResult(t, session, 10*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed", result)
	}
}
