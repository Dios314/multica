package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/awakeclock"
)

// livenessSessionBackend hands executeAndDrain a session built per call. The watchdog
// conformance tests need control over each Session field, which fakeBackend
// (a channel-free completed result) does not offer.
type livenessSessionBackend struct {
	build func(context.Context, agent.ExecOptions) *agent.Session
}

func (b livenessSessionBackend) Execute(ctx context.Context, _ string, opts agent.ExecOptions) (*agent.Session, error) {
	return b.build(ctx, opts), nil
}

func newLivenessLog() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func requireLogContains(t *testing.T, buf *bytes.Buffer, fragments ...string) {
	t.Helper()
	logs := buf.String()
	for _, want := range fragments {
		if !strings.Contains(logs, want) {
			t.Fatalf("log missing %q in:\n%s", want, logs)
		}
	}
}

// TestAgentLivenessDefaultsBoundPiHangsWithinMinutes pins the operator-facing
// consequence of the defaults rather than the numbers themselves: a Pi run that
// goes silent must be force-stopped in minutes, a hung tool call within ten,
// and the registry must actually route those budgets to Pi and DSH.
func TestAgentLivenessDefaultsBoundPiHangsWithinMinutes(t *testing.T) {
	if DefaultAgentProbeInterval < 15*time.Second || DefaultAgentProbeInterval > 30*time.Second {
		t.Fatalf("probe interval %s outside the 15-30s active-turn target", DefaultAgentProbeInterval)
	}
	if DefaultAgentProbeFailures < 1 {
		t.Fatalf("probe failures = %d, want at least 1", DefaultAgentProbeFailures)
	}
	if wedge := DefaultAgentProbeInterval * time.Duration(DefaultAgentProbeFailures); wedge > 2*time.Minute {
		t.Fatalf("consecutive probe failures take %s to declare a wedge, want <= 2m", wedge)
	}
	if DefaultAgentFirstEvent <= 0 || DefaultAgentFirstEvent > 5*time.Minute {
		t.Fatalf("first-event deadline %s outside (0, 5m]", DefaultAgentFirstEvent)
	}
	if DefaultAgentNoProgressSilence < 2*time.Minute || DefaultAgentNoProgressSilence > 5*time.Minute {
		t.Fatalf("no-progress silence budget %s outside 2-5m", DefaultAgentNoProgressSilence)
	}
	if DefaultAgentShortToolWatchdog < 5*time.Minute || DefaultAgentShortToolWatchdog > 10*time.Minute {
		t.Fatalf("Pi/DSH tool budget %s outside 5-10m", DefaultAgentShortToolWatchdog)
	}

	opts := agent.LivenessOptions{
		FirstEvent:       DefaultAgentFirstEvent,
		Silent:           DefaultAgentIdleWatchdog,
		NoProgressSilent: DefaultAgentNoProgressSilence,
		OpenCodeSilent:   DefaultOpenCodeIdleWatchdog,
		Tool:             DefaultAgentIdleWatchdog,
		ShortTool:        DefaultAgentShortToolWatchdog,
		ProbeInterval:    DefaultAgentProbeInterval,
		ProbeFailures:    DefaultAgentProbeFailures,
	}
	for _, provider := range []string{"pi", "dsh"} {
		profile := agent.LivenessProfileFor(provider, opts)
		if profile.FirstEvent != DefaultAgentFirstEvent {
			t.Fatalf("%s first-event deadline = %s, want the registered %s", provider, profile.FirstEvent, DefaultAgentFirstEvent)
		}
		if profile.Silent > 5*time.Minute || profile.EffectiveSilent(false) > 5*time.Minute {
			t.Fatalf("%s silence budget = %s, want a 2-5m stop instead of the %s daemon default", provider, profile.EffectiveSilent(false), DefaultAgentIdleWatchdog)
		}
		if profile.Tool > 10*time.Minute {
			t.Fatalf("%s tool budget = %s, want <= 10m", provider, profile.Tool)
		}
	}
}

// TestExecuteAndDrain_FirstEventTimeoutIsIdleWatchdog models failure mode #2:
// a provider that never emits its first event. The probe loop must not stand in
// for this check — a runtime that never started producing is wedged no matter
// what its probes answer.
func TestExecuteAndDrain_FirstEventTimeoutIsIdleWatchdog(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	taskLog, logs := newLivenessLog()

	messages := make(chan agent.Message) // never sends, never closes
	results := make(chan agent.Result)   // never delivers
	liveness := agent.LivenessProfile{FirstEvent: 50 * time.Millisecond, Silent: time.Hour}

	start := time.Now()
	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{Messages: messages, Result: results}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-first-event", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "idle_watchdog" {
		t.Fatalf("status = %q, want idle_watchdog (error=%q)", result.Status, result.Error)
	}
	if !strings.Contains(result.Error, "no new messages") {
		t.Fatalf("error = %q, want an idle-watchdog explanation", result.Error)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("first-event deadline took %s to fire", elapsed)
	}
	requireLogContains(t, logs,
		"reason=idle_watchdog",
		"phase=first_event",
		"threshold=50ms",
	)
}

// TestExecuteAndDrain_ProbeFailuresClassifyProbeTimeout models failure mode #1:
// the run emits its first message (ready) and then goes silent while its
// control protocol stops answering. Silence alone is not enough evidence for a
// slow model, so the probe loop is what decides the wedge.
func TestExecuteAndDrain_ProbeFailuresClassifyProbeTimeout(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	taskLog, logs := newLivenessLog()

	messages := make(chan agent.Message, 1)
	messages <- agent.Message{Type: agent.MessageText, Content: "ready"}
	results := make(chan agent.Result)
	var probes atomic.Int32
	liveness := agent.LivenessProfile{
		FirstEvent:    time.Minute,
		Silent:        time.Hour,
		ProbeInterval: 30 * time.Millisecond,
		ProbeFailures: 3,
	}

	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{
				Messages: messages,
				Result:   results,
				Probe: func(context.Context) error {
					probes.Add(1)
					return errors.New("control loop did not answer get_state")
				},
			}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-probe-timeout", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "probe_timeout" {
		t.Fatalf("status = %q, want probe_timeout (error=%q)", result.Status, result.Error)
	}
	if got := probes.Load(); got < int32(liveness.ProbeFailures) {
		t.Fatalf("probe calls = %d, want at least %d before the verdict", got, liveness.ProbeFailures)
	}
	requireLogContains(t, logs,
		"reason=probe_timeout",
		"required=3",
		"threshold=90ms",
	)
}

// TestExecuteAndDrain_ProbeSuccessPreventsFalseKill pins the probe's own
// contract: a successful probe is never evidence of a wedge. The result lands
// well inside the no-progress window while several probes succeed, so a
// fabricated probe_timeout would fail this test.
func TestExecuteAndDrain_ProbeSuccessPreventsFalseKill(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	taskLog, _ := newLivenessLog()

	messages := make(chan agent.Message, 1)
	messages <- agent.Message{Type: agent.MessageText, Content: "ready"}
	results := make(chan agent.Result, 1)
	var probes atomic.Int32
	liveness := agent.LivenessProfile{
		FirstEvent:    time.Minute,
		Silent:        2 * time.Second,
		ProbeInterval: 20 * time.Millisecond,
		ProbeFailures: 3,
	}
	go func() {
		// Several probe intervals into the silence, but well before the
		// no-progress window: only a bogus probe verdict could end this run.
		time.Sleep(200 * time.Millisecond)
		close(messages)
		results <- agent.Result{Status: "completed", Output: "done"}
	}()

	start := time.Now()
	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{
				Messages: messages,
				Result:   results,
				Probe: func(context.Context) error {
					probes.Add(1)
					return nil
				},
			}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-probe-ok", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "completed" {
		t.Fatalf("status = %q, want completed (error=%q)", result.Status, result.Error)
	}
	if probes.Load() < 3 {
		t.Fatalf("probes = %d, want several successful probes during the silence", probes.Load())
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Fatalf("run ended in %s, before the backend produced its result", elapsed)
	}
}

// TestExecuteAndDrain_ProbeSuccessDoesNotHideStalledLoop covers the failure the
// probe dimension cannot see: the runtime answers get_state forever while the
// agent loop deadlocks waiting for an event that will never arrive. Progress
// is measured by events, so this must still end as idle_watchdog — not keep
// running just because the control protocol is responsive.
func TestExecuteAndDrain_ProbeSuccessDoesNotHideStalledLoop(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	taskLog, logs := newLivenessLog()

	messages := make(chan agent.Message, 1)
	messages <- agent.Message{Type: agent.MessageText, Content: "ready"}
	results := make(chan agent.Result) // never delivers
	var probes atomic.Int32
	liveness := agent.LivenessProfile{
		FirstEvent:    time.Minute,
		Silent:        300 * time.Millisecond,
		ProbeInterval: 20 * time.Millisecond,
		ProbeFailures: 3,
	}

	start := time.Now()
	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{
				Messages: messages,
				Result:   results,
				Probe: func(context.Context) error {
					probes.Add(1)
					return nil
				},
			}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-no-progress", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "idle_watchdog" {
		t.Fatalf("status = %q, want idle_watchdog for a stalled loop whose probes answer (error=%q)", result.Status, result.Error)
	}
	if probes.Load() < 1 {
		t.Fatal("no probe ran; a successful probe must be exercised before the no-progress verdict")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("no-progress deadline took %s to fire", elapsed)
	}
	requireLogContains(t, logs,
		"reason=idle_watchdog",
		"phase=no_progress",
		"threshold=300ms",
	)
}

// TestExecuteAndDrain_ToolInFlightTripsToolWatchdog covers the hang neither
// probes nor silence can see: a tool call that never returns while the control
// loop keeps answering. The verdict must name the tool defect, not idle silence.
func TestExecuteAndDrain_ToolInFlightTripsToolWatchdog(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	taskLog, logs := newLivenessLog()

	messages := make(chan agent.Message, 1)
	messages <- agent.Message{Type: agent.MessageToolUse, Tool: "bash", CallID: "call-1"}
	results := make(chan agent.Result)
	liveness := agent.LivenessProfile{
		FirstEvent: time.Minute,
		Silent:     time.Hour,
		Tool:       40 * time.Millisecond,
	}

	// The timestamp is the in-flight tool's last transition, not "now": the
	// watchdog treats a newer reading as fresh activity, and a fake that keeps
	// returning now would refresh the budget forever.
	toolStartedAt := awakeclock.Now()
	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{
				Messages: messages,
				Result:   results,
				ToolActivity: func() (int32, time.Duration) {
					return 1, toolStartedAt
				},
			}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-tool-watchdog", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "tool_watchdog" {
		t.Fatalf("status = %q, want tool_watchdog (error=%q)", result.Status, result.Error)
	}
	if !strings.Contains(result.Error, "tool call stayed in flight") {
		t.Fatalf("error = %q, want a tool-watchdog explanation", result.Error)
	}
	requireLogContains(t, logs,
		"reason=tool_watchdog",
		"tool_in_flight=true",
		"threshold=40ms",
	)
}

// TestExecuteAndDrain_TerminalHandoffTimeoutNamesTheHandOff pins failure mode
// #8: the backend advertised a terminal boundary, the watchdog had to stop the
// run, and no result arrived within the bounded hand-off. The disposition must
// say so instead of blaming silence the way it would for a backend without a
// boundary.
func TestExecuteAndDrain_TerminalHandoffTimeoutNamesTheHandOff(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	d.terminalHandoffBudget = 40 * time.Millisecond
	taskLog, logs := newLivenessLog()

	messages := make(chan agent.Message) // never sends, never closes
	results := make(chan agent.Result)   // never delivers
	liveness := agent.LivenessProfile{FirstEvent: time.Minute, Silent: 40 * time.Millisecond}

	start := time.Now()
	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{
				Messages:         messages,
				Result:           results,
				TerminalObserved: func() bool { return false },
			}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-handoff-timeout", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "terminal_handoff_timeout" {
		t.Fatalf("status = %q, want terminal_handoff_timeout (error=%q)", result.Status, result.Error)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("hand-off timeout took %s to settle", elapsed)
	}
	requireLogContains(t, logs,
		"reason=terminal_handoff_timeout",
		"idle watchdog fired; waiting for the backend to hand over its result",
		"budget=40ms",
	)
}

// TestExecuteAndDrain_TerminalResultOutranksRacingWatchdog covers the positive
// terminal contract: a backend that reads its outcome after the watchdog fired
// must still deliver the real result, because delivery is the hand-off
// linearization point and TerminalObserved is published before it.
func TestExecuteAndDrain_TerminalResultOutranksRacingWatchdog(t *testing.T) {
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour
	d.terminalHandoffBudget = time.Second
	taskLog, _ := newLivenessLog()

	messages := make(chan agent.Message) // never sends, never closes
	results := make(chan agent.Result, 1)
	var observed atomic.Bool
	go func() {
		// The watchdog fires first (silence window is 40ms); this arrives
		// inside the hand-off budget. The session contract closes Messages
		// before Result.
		time.Sleep(150 * time.Millisecond)
		observed.Store(true)
		close(messages)
		results <- agent.Result{Status: "completed", Output: "settled"}
	}()
	liveness := agent.LivenessProfile{FirstEvent: time.Minute, Silent: 40 * time.Millisecond}

	result, _, err := d.executeAndDrain(context.Background(), livenessSessionBackend{
		build: func(context.Context, agent.ExecOptions) *agent.Session {
			return &agent.Session{
				Messages:         messages,
				Result:           results,
				TerminalObserved: observed.Load,
			}
		},
	}, "prompt", agent.ExecOptions{Liveness: liveness}, taskLog, "t-terminal-race", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "completed" || result.Output != "settled" {
		t.Fatalf("result = %+v, want the delivered terminal outcome", result)
	}
}
