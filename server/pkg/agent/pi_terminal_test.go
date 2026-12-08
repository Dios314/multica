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

// TestPiPrintModeAgentSettledSettlesWithoutExit is P0-a: print mode forwards
// agent_settled too, and it is the run's authoritative terminal frame. Before
// the fix the settled branch was gated on RPC mode, so a print run waited for
// process exit even though the outcome was already published on stdout.
func TestPiPrintModeAgentSettledSettlesWithoutExit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	fakePath := filepath.Join(t.TempDir(), "pi")
	writeTestExecutable(t, fakePath, []byte("#!/bin/sh\n"+
		"cat > /dev/null\n"+
		`printf '%s\n' '{"type":"agent_start"}'`+"\n"+
		`printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}'`+"\n"+
		`printf '%s\n' '{"type":"agent_settled","aborted":false}'`+"\n"+
		"exec sleep 300\n"))
	backend, err := New("pi", Config{ExecutablePath: fakePath, Logger: slog.Default()})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	backend.(*piBackend).terminateGrace = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	session, err := backend.Execute(ctx, "prompt-ignored", ExecOptions{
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

	result := waitPiResult(t, session, 10*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed (agent_settled outranks process exit)", result)
	}
	if !strings.Contains(result.Output, "done") {
		t.Fatalf("output = %q, want the settled turn text", result.Output)
	}
	if session.TerminalObserved == nil || !session.TerminalObserved() {
		t.Fatal("print-mode agent_settled must publish the terminal boundary before Result")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("settled run took %s to hand over its result; it must not wait for process exit", elapsed)
	}
}

// TestPiPrintModeAgentEndDecliningRetrySettles covers a print run that never
// emits agent_settled. agent_end with willRetry=false is Pi's explicit "no
// retry follows" decision; after the quiet period the adapter must take over
// the bounded exit instead of waiting on a runtime that may never leave.
func TestPiPrintModeAgentEndDecliningRetrySettles(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	backend := newPiTestBackend(t, piEventStreamScript([]string{
		`{"type":"agent_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}`,
		`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`,
	})+"exec sleep 300\n", 0)
	backend.terminateGrace = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	session, err := backend.Execute(ctx, "prompt-ignored", ExecOptions{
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

	result := waitPiResult(t, session, 10*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed (agent_end with willRetry=false is final)", result)
	}
	if !strings.Contains(result.Output, "done") {
		t.Fatalf("output = %q, want the run text", result.Output)
	}
	if session.TerminalObserved == nil || !session.TerminalObserved() {
		t.Fatal("the agent_end fallback must publish the terminal boundary before Result")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("run took %s to hand over its result; the fallback must not wait for process exit", elapsed)
	}
}

// TestPiPrintModeAgentEndContinuationNotCutShort proves the quiet period is
// real: Pi can start a queued run or a retry right after agent_end, and that
// run starts with a run-start event. Settling on the first agent_end outright
// would kill the continuation and hand over only the first run's output.
func TestPiPrintModeAgentEndContinuationNotCutShort(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	backend := newPiTestBackend(t, piEventStreamScript([]string{
		`{"type":"agent_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"first"}}`,
		`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`,
	})+"sleep 1\n"+
		"printf '%s\\n' '{\"type\":\"agent_start\"}'\n"+
		"printf '%s\\n' '{\"type\":\"turn_start\"}'\n"+
		"printf '%s\\n' '{\"type\":\"message_update\",\"assistantMessageEvent\":{\"type\":\"text_delta\",\"delta\":\"second\"}}'\n"+
		"printf '%s\\n' '{\"type\":\"agent_end\",\"messages\":[{\"role\":\"assistant\",\"stopReason\":\"stop\"}],\"willRetry\":false}'\n"+
		"exec sleep 300\n", 0)
	backend.terminateGrace = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := backend.Execute(ctx, "prompt-ignored", ExecOptions{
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

	result := waitPiResult(t, session, 12*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed after the continuation", result)
	}
	if !strings.Contains(result.Output, "second") {
		t.Fatalf("output = %q, want the continuation run's text; the first agent_end must not be final", result.Output)
	}
}

// TestPiPrintModeAgentEndWithoutExplicitRetryDecisionKeepsExitBoundary pins
// the frames that must not settle on their own: Pi still open to an automatic
// retry (willRetry=true), an older Pi that never sends willRetry, and a run
// that aborted internally. With no further protocol event the wall-clock
// timeout remains the outcome, exactly as before P0-a.
func TestPiPrintModeAgentEndWithoutExplicitRetryDecisionKeepsExitBoundary(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	cases := []struct {
		name  string
		event string
	}{
		{"retry pending", `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":true}`},
		{"older Pi without willRetry", `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}]}`},
		{"aborted internal run", `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"aborted"}],"willRetry":false}`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := newPiTestBackend(t, piEventStreamScript([]string{
				`{"type":"agent_start"}`,
				tc.event,
			})+"exec sleep 300\n", 0)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			session, err := backend.Execute(ctx, "prompt-ignored", ExecOptions{
				Cwd:     t.TempDir(),
				Timeout: time.Second,
			})
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			go func() {
				for range session.Messages {
				}
			}()

			result := waitPiResult(t, session, 10*time.Second)
			if result.Status != "timeout" {
				t.Fatalf("result = %+v, want timeout (agent_end alone must not settle)", result)
			}
			if session.TerminalObserved != nil && session.TerminalObserved() {
				t.Fatal("a non-final agent_end must not publish the terminal boundary")
			}
		})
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
