package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// p19ProgressFakeScript speaks Pi's RPC protocol with a tool that emits
// tool_execution_update snapshots. Modes:
//
//	updates_complete   twelve growing snapshots over ~1.2s, then the tool ends
//	                   and the run settles
//	updates_duplicates four growing snapshots, then the same snapshot plus
//	                   empty snapshots forever; only the first four may count
//	updates_stop       four growing snapshots, then silence with the tool still
//	                   in flight and the process still answering probes
const p19ProgressFakeScript = `#!/bin/sh
set -u
mode="${FAKE_PI_MODE:-updates_complete}"
while IFS= read -r line; do
  case "$line" in
    *'"type":"get_state"'*)
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","type":"response","command":"get_state","success":true,"data":{"isStreaming":false}}\n' "$id"
      ;;
    *'"type":"prompt"'*)
      id=$(printf '%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"type":"response","id":"%s","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$id"
      printf '%s\n' '{"type":"agent_start"}'
      printf '%s\n' '{"type":"tool_execution_start","toolCallId":"call-watch","toolName":"bash","args":{}}'
      if [ "$mode" = "updates_complete" ]; then
        acc=""
        i=1
        while [ $i -le 12 ]; do
          acc="${acc}x"
          printf '{"type":"tool_execution_update","toolCallId":"call-watch","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"%s"}],"details":{}}}\n' "$acc"
          sleep 0.1
          i=$((i+1))
        done
        printf '%s\n' '{"type":"tool_execution_end","toolCallId":"call-watch","toolName":"bash","result":{"content":[{"type":"text","text":"done"}]}}'
        printf '%s\n' '{"type":"turn_end","message":{"role":"assistant","model":"test","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2},"stopReason":"stop"}}'
        printf '%s\n' '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}]}'
        printf '%s\n' '{"type":"agent_settled","aborted":false}'
        continue
      fi
      acc=""
      i=1
      while [ $i -le 4 ]; do
        acc="${acc}x"
        printf '{"type":"tool_execution_update","toolCallId":"call-watch","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"%s"}],"details":{}}}\n' "$acc"
        sleep 0.06
        i=$((i+1))
      done
      if [ "$mode" = "updates_duplicates" ]; then
        while :; do
          printf '{"type":"tool_execution_update","toolCallId":"call-watch","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"%s"}],"details":{}}}\n' "$acc"
          printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-watch","toolName":"bash","args":{},"partialResult":{"content":[],"details":{}}}'
          printf '%s\n' '{"type":"tool_execution_update","toolCallId":"call-watch","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":""}],"details":{}}}'
          sleep 0.06
        done
      fi
      ;;
  esac
done
`

const p19FakeToolWindow = 350 * time.Millisecond

func writeP19ProgressFake(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake Pi RPC runtime is a POSIX shell script")
	}
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(path, []byte(p19ProgressFakeScript), 0o755); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}
	return path
}

// p19MessageRecorder wraps the real Pi adapter's session and records every
// message the daemon's drain loop observes, so a test can assert what actually
// reached the watchdog rather than inferring it from timing.
type p19MessageRecorder struct {
	agent.Backend
	mu       sync.Mutex
	types    []agent.MessageType
	contents []string
}

func (b *p19MessageRecorder) Execute(ctx context.Context, prompt string, opts agent.ExecOptions) (*agent.Session, error) {
	sess, err := b.Backend.Execute(ctx, prompt, opts)
	if err != nil || sess == nil || sess.Messages == nil {
		return sess, err
	}
	src := sess.Messages
	out := make(chan agent.Message, 256)
	sess.Messages = out
	go func() {
		defer close(out)
		for msg := range src {
			b.mu.Lock()
			b.types = append(b.types, msg.Type)
			b.contents = append(b.contents, msg.Content)
			b.mu.Unlock()
			out <- msg
		}
	}()
	return sess, nil
}

func (b *p19MessageRecorder) progress() (count int, contents []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, tp := range b.types {
		if tp == agent.MessageProgress {
			count++
			contents = append(contents, b.contents[i])
		}
	}
	return count, contents
}

// runP19ProgressCase drives the real Pi adapter (RPC mode) through
// executeAndDrain with production watchdog logic and shortened budgets.
func runP19ProgressCase(t *testing.T, mode string, liveness agent.LivenessProfile, wantStatus string, wantProgress int, wantLogs ...string) (elapsed time.Duration) {
	t.Helper()
	d := newTestDaemon(t)
	d.cfg.AgentIdleWatchdog = time.Hour

	backend, err := agent.New("pi", agent.Config{
		ExecutablePath: writeP19ProgressFake(t),
		Logger:         slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Env:            map[string]string{"FAKE_PI_MODE": mode},
	})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	recorder := &p19MessageRecorder{Backend: backend}
	taskLog, logs := newLivenessLog()

	started := time.Now()
	result, _, err := d.executeAndDrain(context.Background(), recorder, "PROGRESS PROBE", agent.ExecOptions{
		Cwd:                  t.TempDir(),
		EnableTaskSupplement: true,
		Timeout:              0,
		Liveness:             liveness,
		Model:                "local/test",
	}, taskLog, "t-pi-progress-"+mode, "", new(atomic.Int32))
	elapsed = time.Since(started)
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != wantStatus {
		t.Fatalf("status = %q (error %q), want %q", result.Status, result.Error, wantStatus)
	}
	progress, contents := recorder.progress()
	for _, content := range contents {
		if content != "" {
			t.Fatalf("progress carried content %q; tool output must never reach the daemon", content)
		}
	}
	if progress != wantProgress {
		t.Fatalf("daemon observed %d progress messages, want %d", progress, wantProgress)
	}
	requireLogContains(t, logs, wantLogs...)
	t.Logf("mode=%s status=%s error=%q elapsed=%s progress=%d", mode, result.Status, result.Error, elapsed.Round(time.Millisecond), progress)
	return elapsed
}

// TestPiProgressWatchdog_ContinuousUpdatesComplete proves a tool whose output
// keeps growing past the in-flight tool budget completes: each new snapshot
// refreshes the daemon's activity clock through the activity-only progress
// message, exactly as real Pi's throttled bash updates would.
func TestPiProgressWatchdog_ContinuousUpdatesComplete(t *testing.T) {
	elapsed := runP19ProgressCase(t, "updates_complete",
		agent.LivenessProfile{FirstEvent: time.Minute, Silent: 150 * time.Millisecond, Tool: p19FakeToolWindow},
		"completed", 12,
	)
	if elapsed < p19FakeToolWindow+200*time.Millisecond {
		t.Fatalf("run finished in %s, too short to cross the %s tool budget", elapsed, p19FakeToolWindow)
	}
}

// TestPiProgressWatchdog_DuplicateSnapshotsDoNotRenew proves the refresh comes
// from new output, not from the update event stream itself: after four growing
// snapshots, the same snapshot and empty snapshots repeat forever, and the tool
// watchdog still fires on the existing policy. Without digest dedupe this run
// would never be stopped and the elapsed guard would fail.
func TestPiProgressWatchdog_DuplicateSnapshotsDoNotRenew(t *testing.T) {
	elapsed := runP19ProgressCase(t, "updates_duplicates",
		agent.LivenessProfile{
			FirstEvent:    time.Minute,
			Silent:        5 * time.Second,
			Tool:          p19FakeToolWindow,
			ProbeInterval: 80 * time.Millisecond,
			ProbeFailures: 50,
		},
		"tool_watchdog", 4,
		"reason=tool_watchdog",
		"tool_in_flight=true",
		"threshold=350ms",
	)
	if elapsed > 5*time.Second {
		t.Fatalf("duplicate snapshots kept the tool alive for %s; only new output may refresh", elapsed)
	}
}

// TestPiProgressWatchdog_StoppedProgressStillTrips proves that once output
// stops the existing tool budget still applies: four growing snapshots are
// followed by silence with the tool in flight, and the verdict is
// tool_watchdog, not a run kept alive by the earlier progress.
func TestPiProgressWatchdog_StoppedProgressStillTrips(t *testing.T) {
	runP19ProgressCase(t, "updates_stop",
		agent.LivenessProfile{
			FirstEvent:    time.Minute,
			Silent:        5 * time.Second,
			Tool:          p19FakeToolWindow,
			ProbeInterval: 80 * time.Millisecond,
			ProbeFailures: 50,
		},
		"tool_watchdog", 4,
		"reason=tool_watchdog",
		"tool_in_flight=true",
		"threshold=350ms",
	)
}
