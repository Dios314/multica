package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// piProgressRPCFixture builds a Pi RPC stand-in that reads the initial prompt
// command, prints the given events in order, and holds stdin open until the
// adapter closes it at agent_settled.
func piProgressRPCFixture(events []string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("IFS= read -r initial || exit 21\n")
	b.WriteString(`case "$initial" in *'"type":"prompt"'*) ;; *) printf 'no prompt\n' >&2; exit 22;; esac` + "\n")
	for _, event := range events {
		b.WriteString("printf '%s\\n' '")
		b.WriteString(event)
		b.WriteString("'\n")
	}
	b.WriteString("cat > /dev/null\n")
	return b.String()
}

// TestPiRPCForwardsOnlyNewToolProgress pins the update-event contract on the
// one-shot RPC path: a growing tool output becomes an activity-only progress
// message, while duplicate snapshots, empty snapshots, updates after the tool
// ended, and updates before the next call starts produce nothing. The second
// turn reuses the same call ID, so a surviving digest would swallow its first
// real update; receiving it proves the per-turn reset.
func TestPiRPCForwardsOnlyNewToolProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	events := []string{
		`{"type":"agent_start"}`,
		`{"type":"turn_start"}`,
		`{"type":"tool_execution_start","toolCallId":"call-1","toolName":"bash","args":{}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"a"}],"details":{}}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"a"}],"details":{}}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[],"details":{}}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":""}],"details":{}}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"ab"}],"details":{}}}`,
		`{"type":"tool_execution_end","toolCallId":"call-1","toolName":"bash","result":{"content":[{"type":"text","text":"done"}]}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"abc"}],"details":{}}}`,
		`{"type":"turn_start"}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"pre"}],"details":{}}}`,
		`{"type":"tool_execution_start","toolCallId":"call-1","toolName":"bash","args":{}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","args":{},"partialResult":{"content":[{"type":"text","text":"ab"}],"details":{}}}`,
		`{"type":"tool_execution_end","toolCallId":"call-1","toolName":"bash","result":{"content":[{"type":"text","text":"done"}]}}`,
		`{"type":"turn_end","message":{"role":"assistant","model":"test"}}`,
		`{"type":"agent_settled","aborted":false}`,
	}

	fakePath := filepath.Join(t.TempDir(), "pi")
	writeTestExecutable(t, fakePath, []byte(piProgressRPCFixture(events)))
	t.Setenv("HOME", t.TempDir())

	backend, err := New("pi", Config{ExecutablePath: fakePath, Logger: slog.Default()})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, err := backend.Execute(ctx, "run the tool", ExecOptions{
		Cwd:                  t.TempDir(),
		EnableTaskSupplement: true,
		Timeout:              15 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	var messages []Message
	for msg := range session.Messages {
		messages = append(messages, msg)
	}
	result := waitPiResult(t, session, 15*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed", result)
	}

	want := []string{"status", "tool-use", "progress", "progress", "tool-result", "tool-use", "progress", "tool-result"}
	var got []string
	for _, msg := range messages {
		got = append(got, string(msg.Type))
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("message sequence = %v, want %v", got, want)
	}
	for _, msg := range messages {
		if msg.Type != MessageProgress {
			continue
		}
		if msg.Content != "" {
			t.Fatalf("progress carries content %q; tool output must never reach the transcript", msg.Content)
		}
		if msg.CallID != "call-1" || msg.Tool != "bash" {
			t.Fatalf("progress = %+v, want call-1/bash correlation", msg)
		}
	}
}

// TestPiRPCForwardsTruncationCounterProgress pins the truncated-output
// contract on the RPC path: once Pi's snapshot window is full and repeated
// identical lines freeze the visible text, only a cumulative total from
// details.truncation that exceeds its own historical maximum counts as
// progress. The sequence includes the cross-regression case — one counter
// regresses while the other grows, then the first returns to its old value —
// which must not renew progress a second time. Identical, missing, all-zero,
// negative and post-end counters produce nothing.
func TestPiRPCForwardsTruncationCounterProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}

	update := func(partial string) string {
		return `{"type":"tool_execution_update","toolCallId":"call-trunc","toolName":"bash","args":{},"partialResult":` + partial + `}`
	}
	truncated := func(totalBytes, totalLines int64) string {
		return fmt.Sprintf(`{"content":[{"type":"text","text":"same-same-tail"}],"details":{"truncation":{"truncated":true,"totalBytes":%d,"totalLines":%d,"outputBytes":10,"outputLines":2}}}`, totalBytes, totalLines)
	}
	invalidTotals := func(fields string) string {
		return fmt.Sprintf(`{"content":[{"type":"text","text":"same-same-tail"}],"details":{"truncation":{"truncated":true%s}}}`, fields)
	}
	events := []string{
		`{"type":"agent_start"}`,
		`{"type":"turn_start"}`,
		`{"type":"tool_execution_start","toolCallId":"call-trunc","toolName":"bash","args":{}}`,
		update(`{"content":[{"type":"text","text":"same"}],"details":{}}`),
		update(truncated(51200, 2002)),
		update(truncated(51200, 2002)),
		update(truncated(51400, 2002)),
		update(truncated(51400, 2003)),
		update(truncated(51000, 2001)),
		update(truncated(51000, 2004)),
		update(truncated(51400, 2003)),
		update(invalidTotals("")),
		update(invalidTotals(`,"totalBytes":0,"totalLines":0`)),
		update(invalidTotals(`,"totalBytes":-1,"totalLines":-1`)),
		update(truncated(51500, 2004)),
		update(truncated(51500, 2004)),
		`{"type":"tool_execution_end","toolCallId":"call-trunc","toolName":"bash","result":{"content":[{"type":"text","text":"done"}]}}`,
		update(truncated(99999, 9999)),
		`{"type":"turn_end","message":{"role":"assistant","model":"test"}}`,
		`{"type":"agent_settled","aborted":false}`,
	}

	fakePath := filepath.Join(t.TempDir(), "pi")
	writeTestExecutable(t, fakePath, []byte(piProgressRPCFixture(events)))
	t.Setenv("HOME", t.TempDir())

	backend, err := New("pi", Config{ExecutablePath: fakePath, Logger: slog.Default()})
	if err != nil {
		t.Fatalf("new pi backend: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, err := backend.Execute(ctx, "run the tool", ExecOptions{
		Cwd:                  t.TempDir(),
		EnableTaskSupplement: true,
		Timeout:              15 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	var got []string
	for msg := range session.Messages {
		got = append(got, string(msg.Type))
		if msg.Type == MessageProgress && (msg.Content != "" || msg.CallID != "call-trunc" || msg.Tool != "bash") {
			t.Fatalf("progress = %+v, want content-free call-trunc/bash", msg)
		}
	}
	result := waitPiResult(t, session, 15*time.Second)
	if result.Status != "completed" {
		t.Fatalf("result = %+v, want completed", result)
	}
	want := []string{"status", "tool-use", "progress", "progress", "progress", "progress", "progress", "progress", "tool-result"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("message sequence = %v, want %v", got, want)
	}
}

// TestPiToolProgressTruncationCounters exercises the tracker directly: the
// first truncated snapshot counts, an identical re-send does not, each strictly
// growing cumulative field counts, regressions and empties do not, and a new
// call with the same ID starts from a clean mark.
func TestPiToolProgressTruncationCounters(t *testing.T) {
	event := func(callID, content string, truncated bool, totalBytes, totalLines int64) *piStreamEvent {
		details := "{}"
		if truncated {
			details = fmt.Sprintf(`{"truncation":{"truncated":true,"totalBytes":%d,"totalLines":%d,"outputBytes":10,"outputLines":2}}`, totalBytes, totalLines)
		}
		raw := fmt.Sprintf(`{"content":[{"type":"text","text":%q}],"details":%s}`, content, details)
		return &piStreamEvent{ToolCallID: callID, PartialResult: json.RawMessage(raw)}
	}
	p := newPiToolProgress()
	p.start("call-1")

	steps := []struct {
		name string
		evt  *piStreamEvent
		want bool
	}{
		{"growing text", event("call-1", "line\n", false, 0, 0), true},
		{"duplicate text", event("call-1", "line\n", false, 0, 0), false},
		{"empty snapshot", event("call-1", "", false, 0, 0), false},
		{"first truncated snapshot", event("call-1", "same\nsame\n", true, 51200, 2002), true},
		{"frozen text and counters", event("call-1", "same\nsame\n", true, 51200, 2002), false},
		{"cumulative bytes grew", event("call-1", "same\nsame\n", true, 51400, 2002), true},
		{"cumulative lines grew", event("call-1", "same\nsame\n", true, 51400, 2003), true},
		{"counters regressed", event("call-1", "same\nsame\n", true, 51000, 2001), false},
	}
	for _, step := range steps {
		if got := p.observe(step.evt); got != step.want {
			t.Fatalf("%s: observe = %v, want %v", step.name, got, step.want)
		}
	}

	p.end("call-1")
	if p.observe(event("call-1", "same\nsame\n", true, 99999, 9999)) {
		t.Fatal("progress observed after the tool ended")
	}

	p.start("call-1")
	if !p.observe(event("call-1", "same\nsame\n", true, 51200, 2002)) {
		t.Fatal("new call inherited the previous call's counters")
	}
}

// TestPiToolProgressKeepsPerCounterMaxima pins the cross-regression case: when
// the two cumulative counters oscillate, a field that regresses must not lower
// its own historical maximum, so the same pair cannot renew progress twice.
func TestPiToolProgressKeepsPerCounterMaxima(t *testing.T) {
	event := func(callID string, totalBytes, totalLines int64) *piStreamEvent {
		raw := fmt.Sprintf(`{"content":[{"type":"text","text":"constant"}],"details":{"truncation":{"truncated":true,"totalBytes":%d,"totalLines":%d,"outputBytes":10,"outputLines":2}}}`, totalBytes, totalLines)
		return &piStreamEvent{ToolCallID: callID, PartialResult: json.RawMessage(raw)}
	}
	p := newPiToolProgress()
	p.start("call-1")

	steps := []struct {
		name  string
		bytes int64
		lines int64
		want  bool
	}{
		{"first truncated evidence", 100, 10, true},
		{"duplicate", 100, 10, false},
		{"lines grow as bytes regress", 90, 11, true},
		{"same trade repeated", 90, 11, false},
		{"bytes return to their old value", 100, 10, false},
		{"bytes exceed their maximum", 101, 10, true},
		{"lines exceed their maximum", 101, 12, true},
		{"both regress", 100, 11, false},
	}
	for _, step := range steps {
		if got := p.observe(event("call-1", step.bytes, step.lines)); got != step.want {
			t.Fatalf("%s: observe(%d,%d) = %v, want %v", step.name, step.bytes, step.lines, got, step.want)
		}
	}
}

// TestPiToolProgressRejectsInvalidTruncationCounters pins the evidence
// requirement: truncated snapshots whose cumulative fields are absent, null,
// all zero or negative prove nothing. They must neither renew progress nor
// establish a baseline that a later duplicate could match.
func TestPiToolProgressRejectsInvalidTruncationCounters(t *testing.T) {
	event := func(callID, details string) *piStreamEvent {
		raw := fmt.Sprintf(`{"content":[{"type":"text","text":"constant"}],"details":%s}`, details)
		return &piStreamEvent{ToolCallID: callID, PartialResult: json.RawMessage(raw)}
	}
	invalid := []struct {
		name    string
		details string
	}{
		{"missing totals", `{"truncation":{"truncated":true}}`},
		{"null totals", `{"truncation":{"truncated":true,"totalBytes":null,"totalLines":null}}`},
		{"all-zero totals", `{"truncation":{"truncated":true,"totalBytes":0,"totalLines":0}}`},
		{"negative bytes", `{"truncation":{"truncated":true,"totalBytes":-1,"totalLines":10}}`},
		{"negative lines", `{"truncation":{"truncated":true,"totalBytes":100,"totalLines":-2}}`},
	}
	valid := `{"truncation":{"truncated":true,"totalBytes":100,"totalLines":10}}`

	p := newPiToolProgress()
	p.start("call-1")
	if !p.observe(event("call-1", `{}`)) {
		t.Fatal("initial text baseline did not produce progress")
	}
	for _, tc := range invalid {
		if p.observe(event("call-1", tc.details)) {
			t.Fatalf("%s produced progress", tc.name)
		}
	}
	if !p.observe(event("call-1", valid)) {
		t.Fatal("first valid cumulative evidence did not produce progress")
	}
	if p.observe(event("call-1", valid)) {
		t.Fatal("duplicate valid evidence produced progress")
	}

	// An invalid snapshot after a valid baseline must neither renew progress
	// nor disturb the stored maxima.
	p.start("call-2")
	if !p.observe(event("call-2", valid)) {
		t.Fatal("baseline for call-2 not accepted")
	}
	if p.observe(event("call-2", `{"truncation":{"truncated":true,"totalBytes":-5,"totalLines":-5}}`)) {
		t.Fatal("negative snapshot after a valid baseline produced progress")
	}
	if p.observe(event("call-2", valid)) {
		t.Fatal("duplicate after an invalid snapshot produced progress")
	}
}

// TestPiWarmTurnForwardsToolProgressAcrossReusedProcess runs two turns through
// one parked Pi process. Each turn gets the same growing/duplicate/empty update
// sequence under the same call ID; the second turn's first progress proves the
// per-turn tracker starts clean, while the single launch proves the process was
// reused rather than rebuilt after emitting progress.
func TestPiWarmTurnForwardsToolProgressAcrossReusedProcess(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(&piWarmTestLog{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "tool_updates"

	runTurn := func(prompt, resume string) (Result, []Message, string) {
		backend := newWarmPiBackend(t, fakePath, pool, env)
		sess, err := backend.Execute(context.Background(), prompt, ExecOptions{
			Cwd:                  dir,
			EnableTaskSupplement: true,
			ResumeSessionID:      resume,
			Timeout:              30 * time.Second,
		})
		if err != nil {
			t.Fatalf("execute %s: %v", prompt, err)
		}
		var messages []Message
		var text strings.Builder
		for msg := range sess.Messages {
			messages = append(messages, msg)
			if msg.Type == MessageText {
				text.WriteString(msg.Content)
			}
		}
		res := waitPiResult(t, sess, 30*time.Second)
		return res, messages, text.String()
	}

	assertTurn := func(label string, res Result, messages []Message) {
		t.Helper()
		if res.Status != "completed" {
			t.Fatalf("%s status = %q (error %q), want completed", label, res.Status, res.Error)
		}
		var got []string
		progress := 0
		toolOpen := false
		for _, msg := range messages {
			got = append(got, string(msg.Type))
			switch msg.Type {
			case MessageToolUse:
				if toolOpen {
					t.Fatalf("%s tool started twice: %v", label, got)
				}
				toolOpen = true
			case MessageProgress:
				if !toolOpen {
					t.Fatalf("%s progress outside the tool boundary: %v", label, got)
				}
				progress++
				if msg.Content != "" {
					t.Fatalf("%s progress carries content %q", label, msg.Content)
				}
				if msg.CallID != "call-warm" || msg.Tool != "bash" {
					t.Fatalf("%s progress = %+v, want call-warm/bash correlation", label, msg)
				}
			case MessageToolResult:
				if !toolOpen {
					t.Fatalf("%s tool result without a start: %v", label, got)
				}
				toolOpen = false
			}
		}
		// Duplicate, empty and empty-text snapshots must not become progress;
		// only the two growing snapshots count.
		if progress != 2 {
			t.Fatalf("%s forwarded %d progress messages, want 2 (messages: %v)", label, progress, got)
		}
		if toolOpen {
			t.Fatalf("%s tool boundary never closed: %v", label, got)
		}
	}

	turn1, messages1, text1 := runTurn("TURN-ONE", "")
	assertTurn("turn 1", turn1, messages1)
	if !strings.Contains(text1, "TURN-ONE") {
		t.Fatalf("turn 1 text = %q", text1)
	}

	turn2, messages2, text2 := runTurn("TURN-TWO", turn1.SessionID)
	assertTurn("turn 2", turn2, messages2)
	if !strings.Contains(text2, "TURN-TWO") || strings.Contains(text2, "TURN-ONE") {
		t.Fatalf("turn 2 text = %q, want only TURN-TWO", text2)
	}
	if launches := warmLaunchCount(t, stateDir); launches != 1 {
		t.Fatalf("pi was started %d times, want one reused process", launches)
	}
}

// TestPiWarmProgressCancelAbortsAndDoesNotPark cancels while the fake tool is
// still streaming updates: the turn must end aborted, its process must not be
// parked for reuse, and no further progress may arrive after cancellation.
func TestPiWarmProgressCancelAbortsAndDoesNotPark(t *testing.T) {
	fakePath := writeFakePiWarmScript(t)
	stateDir := t.TempDir()
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(&piWarmTestLog{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	pool := NewWarmSessionPool(WarmSessionPoolConfig{IdleTTL: time.Minute, MaxIdle: 2, Logger: logger})
	defer pool.Close()

	env := warmEnv(stateDir, "token-a", "task-1")
	env["FAKE_PI_MODE"] = "tool_updates_stream"
	backend := newWarmPiBackend(t, fakePath, pool, env)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess, err := backend.Execute(ctx, "TURN-STREAM", ExecOptions{
		Cwd:                  dir,
		EnableTaskSupplement: true,
		Timeout:              30 * time.Second,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	progress := 0
	var got []string
	for msg := range sess.Messages {
		got = append(got, string(msg.Type))
		if msg.Type == MessageProgress {
			progress++
			cancel()
		}
	}
	res := waitPiResult(t, sess, 15*time.Second)
	if progress == 0 {
		t.Fatalf("no progress observed before cancellation (messages: %v); the fixture never streamed an update", got)
	}
	if res.Status != "aborted" {
		t.Fatalf("status = %q (error %q), want aborted", res.Status, res.Error)
	}
	if got := pool.Len(); got != 0 {
		t.Fatalf("cancelled streaming turn left %d sessions parked", got)
	}
	if launches := warmLaunchCount(t, stateDir); launches != 1 {
		t.Fatalf("pi was started %d times, want 1", launches)
	}
}
