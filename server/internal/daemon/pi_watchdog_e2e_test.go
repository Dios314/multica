package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// piWatchdogFakeScript speaks the subset of Pi's RPC protocol the adapter's
// probe and event stream use. Modes:
//
//	nofirst      accept the prompt, then emit nothing (first-event wedge)
//	hang         emit a first event, then stop reading stdin (dead protocol)
//	stall        answer get_state but never produce another event or settle
//	tool_forever emit a tool start and keep answering get_state
const piWatchdogFakeScript = `#!/bin/sh
set -u
mode="${FAKE_PI_MODE:-nofirst}"
while IFS= read -r line; do
  case "$line" in
    *'"type":"get_state"'*)
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","type":"response","command":"get_state","success":true,"data":{"isStreaming":false}}\n' "$id"
      ;;
    *'"type":"prompt"'*)
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"type":"response","id":"%s","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$id"
      if [ "$mode" = "nofirst" ]; then continue; fi
      printf '%s\n' '{"type":"agent_start"}'
      printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"started"}}'
      if [ "$mode" = "hang" ]; then cat >/dev/null; exit 0; fi
      if [ "$mode" = "tool_forever" ]; then
        printf '%s\n' '{"type":"tool_execution_start","toolCallId":"tool-hang","toolName":"never_returns","args":{}}'
      fi
      ;;
  esac
done
`

func writePiWatchdogFake(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake Pi RPC runtime is a POSIX shell script")
	}
	// The adapter derives session paths from $HOME; keep the developer's real
	// Pi session directory out of the test.
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(path, []byte(piWatchdogFakeScript), 0o755); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}
	return path
}

// runPiWatchdogCase drives the real Pi adapter (RPC mode, the same mode warm
// sessions use) through the daemon's drain loop and asserts which watchdog
// verdict the daemon reaches and which reason codes it logs. The fake never
// settles, so only the daemon's own liveness suite can end these runs.
func runPiWatchdogCase(t *testing.T, mode string, liveness agent.LivenessProfile, wantStatus string, wantLogs ...string) {
	t.Helper()
	d := newTestDaemon(t)
	// A positive daemon ceiling keeps the suite armed; the per-run profile is
	// the only budget narrow enough to fire inside the test.
	d.cfg.AgentIdleWatchdog = time.Hour

	backend, err := agent.New("pi", agent.Config{
		ExecutablePath: writePiWatchdogFake(t),
		Logger:         slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Env:            map[string]string{"FAKE_PI_MODE": mode},
	})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	taskLog, logs := newLivenessLog()

	started := time.Now()
	result, _, err := d.executeAndDrain(context.Background(), backend, "WATCHDOG PROBE", agent.ExecOptions{
		Cwd:                  t.TempDir(),
		EnableTaskSupplement: true, // RPC mode: the daemon gets a real get_state probe
		Timeout:              0,    // no wall-clock cap: the watchdog is the only liveness net
		Liveness:             liveness,
		Model:                "local/test",
	}, taskLog, "t-pi-watchdog-"+mode, "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != wantStatus {
		t.Fatalf("status = %q (error %q), want %q", result.Status, result.Error, wantStatus)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("watchdog verdict took %s to settle", elapsed)
	}
	requireLogContains(t, logs, wantLogs...)
	t.Logf("mode=%s status=%s error=%q elapsed=%s", mode, result.Status, result.Error, time.Since(started).Round(time.Millisecond))
}

// TestPiWatchdogE2E_FirstEvent drives a real Pi RPC run that accepts the
// prompt but never emits an event: the daemon must classify the run as an
// idle watchdog first-event timeout.
func TestPiWatchdogE2E_FirstEvent(t *testing.T) {
	runPiWatchdogCase(t, "nofirst",
		agent.LivenessProfile{FirstEvent: 250 * time.Millisecond, Silent: 5 * time.Second},
		"idle_watchdog",
		"reason=idle_watchdog",
		"phase=first_event",
		"threshold=250ms",
	)
}

// TestPiWatchdogE2E_ProbeTimeout drives a real Pi RPC run that emits a first
// event and then stops answering its control protocol. Silence alone cannot
// prove a wedge, so the verdict must come from the failed get_state probes.
func TestPiWatchdogE2E_ProbeTimeout(t *testing.T) {
	runPiWatchdogCase(t, "hang",
		agent.LivenessProfile{
			FirstEvent:    time.Minute,
			Silent:        5 * time.Second,
			ProbeInterval: 80 * time.Millisecond,
			ProbeFailures: 3,
		},
		"probe_timeout",
		"reason=probe_timeout",
		"required=3",
		"threshold=240ms",
	)
}

// TestPiWatchdogE2E_NoProgress drives a real Pi RPC run whose protocol loop
// keeps answering probes while the agent loop produces nothing. Progress is a
// separate dimension from responsiveness, so the verdict must be the idle
// watchdog's no-progress phase, not probe_timeout.
func TestPiWatchdogE2E_NoProgress(t *testing.T) {
	runPiWatchdogCase(t, "stall",
		agent.LivenessProfile{
			FirstEvent:    time.Minute,
			Silent:        300 * time.Millisecond,
			ProbeInterval: 40 * time.Millisecond,
			ProbeFailures: 50,
		},
		"idle_watchdog",
		"reason=idle_watchdog",
		"phase=no_progress",
		"threshold=300ms",
	)
}

// TestPiWatchdogE2E_ToolInFlight drives a real Pi RPC run that emits a tool
// start and never a tool result while its protocol loop stays responsive. The
// drain loop's in-flight count must trip the tool watchdog with the tool
// budget, and the verdict must name the tool defect.
func TestPiWatchdogE2E_ToolInFlight(t *testing.T) {
	runPiWatchdogCase(t, "tool_forever",
		agent.LivenessProfile{
			FirstEvent:    time.Minute,
			Silent:        5 * time.Second,
			Tool:          300 * time.Millisecond,
			ProbeInterval: 60 * time.Millisecond,
			ProbeFailures: 50,
		},
		"tool_watchdog",
		"reason=tool_watchdog",
		"tool_in_flight=true",
		"threshold=300ms",
	)
}
