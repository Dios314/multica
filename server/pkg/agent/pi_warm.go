package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Pi's RPC mode is a long-lived process protocol: one process serves every
// turn of one persisted session, agent_settled marks the idle boundary between
// turns, and stdin EOF is the orderly shutdown. The warm path below keeps such
// a process parked between turns of the same session so a follow-up turn skips
// process start, Node startup, extension loading and MCP registration.
//
// It is deliberately a same-session reuse: the pool key is the persisted
// transcript path, and a parked process only serves a turn that would have
// resumed that exact file. Cross-session reuse (new_session) is not attempted.
//
// The one-shot RPC path's teardown (close stdin at agent_settled, then reap)
// is not moved here: a pooled turn settles and detaches while its process
// stays alive. Termination - cancellation, provider-error grace expiry, or an
// unhealthy process - runs the same bounded process-tree cleanup the one-shot
// path uses before cmd.Wait, never after.

// piWarmState is the subset of get_state the pool relies on.
type piWarmState struct {
	IsStreaming bool   `json:"isStreaming"`
	SessionFile string `json:"sessionFile"`
	SessionID   string `json:"sessionId"`
}

type piWarmProbeResult struct {
	state piWarmState
	err   error
}

// piWarmProcess is one long-lived Pi RPC process. Its stdout reader runs for
// the whole process lifetime and routes records to the attached turn, if any;
// probe replies are answered while idle. The transcript lock and the task-env
// overlay live exactly as long as the process.
type piWarmProcess struct {
	fingerprint string
	sessionPath string
	sessionLock *os.File

	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdinOnce  sync.Once
	stdout     io.ReadCloser
	stderrRead io.ReadCloser
	stderr     *piStderrWatcher
	stderrDone chan struct{}
	// writeMu serializes every JSONL write: the initial prompt, steering,
	// extension responses, and idle probes. All turns of this process share it.
	writeMu *sync.Mutex

	extensionPath string
	sessionDir    string
	taskEnvFile   string
	cleanup       *piRunCleanup
	grace         time.Duration
	logger        *slog.Logger

	turnMu     sync.Mutex
	activeTurn *piWarmTurn
	scanErr    error
	exitErr    error

	// reapMu orders the terminating cleanup against the single cmd.Wait owned
	// by the reader, so a numeric process group is never signalled after its
	// leader has been reaped.
	reapMu             sync.Mutex
	stopping           bool
	reaped             bool
	terminateRequested atomic.Bool
	stopOnce           sync.Once
	cleanupErr         error
	cleanupErrMu       sync.Mutex

	probeMu      sync.Mutex
	probeSeq     uint64
	probeReplies map[string]chan piWarmProbeResult

	procDone  chan struct{}
	closed    atomic.Bool
	closeOnce sync.Once
}

func (p *piWarmProcess) Fingerprint() string { return p.fingerprint }

func (p *piWarmProcess) Alive() bool {
	if p.closed.Load() {
		return false
	}
	select {
	case <-p.procDone:
		return false
	default:
		return true
	}
}

func (p *piWarmProcess) closeStdin() {
	p.stdinOnce.Do(func() { _ = p.stdin.Close() })
}

func (p *piWarmProcess) closePipes() {
	closePiReadPipe(p.stdout)
	closePiReadPipe(p.stderrRead)
}

// clearTaskEnv drops the finished turn's credentials from the process's
// overlay so an idle pooled process holds no live task token.
func (p *piWarmProcess) clearTaskEnv() {
	if p.taskEnvFile != "" {
		_ = ClearTaskEnvFile(p.taskEnvFile)
	}
}

func (p *piWarmProcess) setCleanupErr(err error) {
	if err == nil {
		return
	}
	p.cleanupErrMu.Lock()
	p.cleanupErr = errors.Join(p.cleanupErr, err)
	p.cleanupErrMu.Unlock()
}

func (p *piWarmProcess) cleanupError() error {
	p.cleanupErrMu.Lock()
	defer p.cleanupErrMu.Unlock()
	return p.cleanupErr
}

// requestTerminate is the non-blocking cancellation step: EOF stdin so Pi can
// leave on its own, and record that the reader's cleanup must escalate to the
// terminating variant even if the stream ends cleanly. Detached tools a
// cancelled run left behind are found by that terminating finalize.
func (p *piWarmProcess) requestTerminate() {
	p.terminateRequested.Store(true)
	p.closeStdin()
}

// stop runs the bounded terminating cleanup at most once. It is serialized
// with the reader's Wait; when the leader has already been reaped there is no
// process group left to signal, so only handles and pipes are released.
func (p *piWarmProcess) stop() {
	p.stopOnce.Do(func() {
		p.terminateRequested.Store(true)
		p.reapMu.Lock()
		defer p.reapMu.Unlock()
		if p.reaped {
			p.setCleanupErr(p.cleanup.complete(p.closeStdin, p.closePipes))
			return
		}
		p.stopping = true
		p.setCleanupErr(p.cleanup.finish(p.cmd, p.closeStdin, p.closePipes, p.grace))
	})
}

// Close gracefully shuts the process down and removes every resource that
// belongs to it. It is also the release step for a process that already exited.
func (p *piWarmProcess) Close() bool {
	clean := true
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		p.clearTaskEnv()
		// EOF is the orderly shutdown; only a process that ignores it past the
		// grace window escalates to the terminating cleanup.
		p.closeStdin()
		select {
		case <-p.procDone:
			p.setCleanupErr(p.cleanup.complete(p.closeStdin, p.closePipes))
		case <-time.After(p.grace):
			p.stop()
			select {
			case <-p.procDone:
			case <-time.After(piCleanupBudget + time.Second):
				clean = false
			}
		}
		if p.cleanupError() != nil {
			clean = false
		}
		if !clean && p.logger != nil {
			pid := 0
			if p.cmd != nil && p.cmd.Process != nil {
				pid = p.cmd.Process.Pid
			}
			p.logger.Warn("pi warm process cleanup unconfirmed", "pid", pid, "error", p.cleanupError())
		}
		select {
		case <-p.stderrDone:
		case <-time.After(piExitPipeDrainGrace):
		}
		removePiMcpExtension(p.extensionPath)
		if p.sessionDir != "" {
			_ = os.RemoveAll(p.sessionDir)
		}
		releasePiSessionFileLock(p.sessionLock)
		p.sessionLock = nil
	})
	return clean
}

// attach hands the process to a turn. It fails when another turn is still
// attached or the process has already exited, so a pooled process never serves
// two turns at once.
func (p *piWarmProcess) attach(turn *piWarmTurn) bool {
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	if p.closed.Load() || p.activeTurn != nil {
		return false
	}
	select {
	case <-p.procDone:
		return false
	default:
	}
	p.activeTurn = turn
	return true
}

// detach waits out any in-flight dispatch, after which no further record can
// touch the finished turn's state or channels.
func (p *piWarmProcess) detach(turn *piWarmTurn) {
	p.turnMu.Lock()
	if p.activeTurn == turn {
		p.activeTurn = nil
	}
	p.turnMu.Unlock()
}

func (p *piWarmProcess) getErrors() (scanErr, exitErr error) {
	p.turnMu.Lock()
	defer p.turnMu.Unlock()
	return p.scanErr, p.exitErr
}

// writeCommand serializes one JSONL record onto the process's stdin. The
// shared writeMu keeps prompts, steering, extension responses and probes from
// interleaving their frames across turns.
func (p *piWarmProcess) writeCommand(ctx context.Context, command any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if pipe, ok := p.stdin.(interface{ SetWriteDeadline(time.Time) error }); ok {
		deadline := time.Now().Add(8 * time.Second)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		_ = pipe.SetWriteDeadline(deadline)
		defer pipe.SetWriteDeadline(time.Time{})
	}
	return json.NewEncoder(p.stdin).Encode(command)
}

// probeGetState verifies that the idle RPC loop still reads stdin and writes
// stdout. It emits no transcript message, so it cannot refresh the daemon's
// activity clock.
func (p *piWarmProcess) probeGetState(ctx context.Context) (piWarmState, error) {
	p.turnMu.Lock()
	busy := p.activeTurn != nil
	p.turnMu.Unlock()
	if busy {
		return piWarmState{}, fmt.Errorf("pi warm process still has an active turn")
	}
	p.probeMu.Lock()
	p.probeSeq++
	id := fmt.Sprintf("warm-probe-%d", p.probeSeq)
	reply := make(chan piWarmProbeResult, 1)
	if p.probeReplies == nil {
		p.probeReplies = make(map[string]chan piWarmProbeResult)
	}
	p.probeReplies[id] = reply
	p.probeMu.Unlock()
	defer func() {
		p.probeMu.Lock()
		delete(p.probeReplies, id)
		p.probeMu.Unlock()
	}()
	if err := p.writeCommand(ctx, map[string]string{"id": id, "type": "get_state"}); err != nil {
		return piWarmState{}, err
	}
	select {
	case res := <-reply:
		return res.state, res.err
	case <-ctx.Done():
		return piWarmState{}, ctx.Err()
	case <-p.procDone:
		return piWarmState{}, fmt.Errorf("pi process exited before the probe was answered")
	}
}

// dispatch routes one stdout record to the active turn. It holds turnMu for
// the duration of the turn's handler so detach is a hard boundary. While idle
// it only answers get_state probes.
func (p *piWarmProcess) dispatch(raw []byte) {
	p.turnMu.Lock()
	turn := p.activeTurn
	if turn != nil {
		turn.observe(raw)
		p.turnMu.Unlock()
		return
	}
	p.turnMu.Unlock()
	p.answerProbe(raw)
}

func (p *piWarmProcess) answerProbe(raw []byte) {
	var evt struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Command string `json:"command"`
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Data    piWarmState
	}
	if json.Unmarshal(raw, &evt) != nil || evt.Type != "response" || evt.Command != "get_state" {
		return
	}
	p.probeMu.Lock()
	reply := p.probeReplies[evt.ID]
	p.probeMu.Unlock()
	if reply == nil {
		return
	}
	res := piWarmProbeResult{state: evt.Data}
	if !evt.Success {
		res.err = fmt.Errorf("pi get_state rejected: %s", evt.Error)
	}
	select {
	case reply <- res:
	default:
	}
}

// readStdout consumes the process's event stream for its whole lifetime, then
// reaps it. The terminating cleanup decision is made here, before Wait, for
// the same reason the one-shot path keeps them in one goroutine: the leader
// must still be unreaped while its process group is being signalled.
func (p *piWarmProcess) readStdout() {
	defer close(p.procDone)
	scanner := newAgentStreamScanner(p.stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		p.dispatch([]byte(line))
	}
	scanErr := scanner.Err()

	p.reapMu.Lock()
	if !p.stopping && !p.reaped {
		if scanErr != nil || p.cleanup.tools.Load() > 0 || p.terminateRequested.Load() {
			p.stopping = true
			p.setCleanupErr(p.cleanup.finish(p.cmd, p.closeStdin, p.closePipes, p.grace))
		} else {
			p.setCleanupErr(p.cleanup.complete(p.closeStdin, p.closePipes))
		}
	}
	p.reaped = true
	exitErr := p.cmd.Wait()
	// Wait proved the runtime init exited: verify the kernel tore down its
	// namespace, including tools that detached from the process group.
	p.setCleanupErr(p.cleanup.verifyContainmentAfterExit())
	releaseProcessGroup(p.cmd)
	p.reapMu.Unlock()

	p.turnMu.Lock()
	p.scanErr = scanErr
	p.exitErr = exitErr
	p.turnMu.Unlock()
}

// piWarmTurn owns one turn's transcript state while its process stays alive.
// observe runs only on the process's stdout reader under the process turnMu,
// so after detach the finalizer can read these fields without further locking.
type piWarmTurn struct {
	proc        *piWarmProcess
	label       string
	opts        ExecOptions
	msgCh       chan Message
	resCh       chan Result
	supplements *piSupplementSession
	turnErrors  *piTurnErrorGuard

	settledCh  chan struct{}
	settleOnce sync.Once

	startTime     time.Time
	output        strings.Builder
	textBuffer    strings.Builder
	progress      *piToolProgress
	usage         map[string]TokenUsage
	finalStatus   string
	finalError    string
	settled       bool
	authoritative bool
}

func newPiWarmTurn(proc *piWarmProcess, label string, opts ExecOptions) *piWarmTurn {
	return &piWarmTurn{
		proc:        proc,
		label:       label,
		opts:        opts,
		msgCh:       make(chan Message, 256),
		resCh:       make(chan Result, 1),
		supplements: newPiSupplementSessionWithLock(proc.stdin, proc.writeMu),
		settledCh:   make(chan struct{}),
		startTime:   time.Now(),
		progress:    newPiToolProgress(),
		usage:       make(map[string]TokenUsage),
		finalStatus: "completed",
	}
}

// markSettled publishes the turn's terminal boundary exactly once. Both
// agent_settled and a prompt the runtime reports as "handled" (no run starts
// for it) end the turn.
func (t *piWarmTurn) markSettled(aborted bool) {
	t.settleOnce.Do(func() {
		t.settled = true
		if aborted && t.finalStatus == "completed" {
			t.finalStatus = "aborted"
			t.finalError = "pi execution aborted"
		}
		t.turnErrors.markTerminal()
		close(t.settledCh)
	})
}

// observe handles one parsed stdout record. The event handling mirrors the
// one-shot RPC path, with two deliberate differences: agent_settled detaches
// the turn instead of closing stdin, and print mode's agent_end quiet-period
// fallback never applies because RPC turns settle on agent_settled.
func (t *piWarmTurn) observe(raw []byte) {
	var evt piStreamEvent
	if err := json.Unmarshal(raw, &evt); err != nil {
		return
	}
	if response := piExtensionDialogResponse(raw); response != nil {
		proc := t.proc
		go func() {
			_ = proc.writeCommand(context.Background(), response)
		}()
	}
	if err := t.supplements.observe(raw); err != nil {
		// A prompt the runtime rejected means the process must not be reused:
		// the turn is authoritative and the reader's cleanup escalates.
		t.finalStatus = "failed"
		t.finalError = err.Error()
		t.authoritative = true
		t.supplements.stop()
		go t.proc.stop()
	}
	t.turnErrors.observeEvent(evt.Type)
	t.proc.cleanup.observe(evt.Type)

	switch evt.Type {
	case "agent_settled":
		t.markSettled(evt.Aborted)

	case "agent_start":
		trySend(t.msgCh, Message{Type: MessageStatus, Status: "running"})

	case "turn_start":
		t.output.Reset()
		t.textBuffer.Reset()
		t.progress.reset()

	case "auto_retry_start", "compaction_start":
		// Pi is continuing the run; nothing is terminal here.

	case "message_update":
		if evt.AssistantMessageEvent == nil {
			return
		}
		switch evt.AssistantMessageEvent.Type {
		case "text_delta":
			if d := drainPiTextBuffer(&t.textBuffer, evt.AssistantMessageEvent.Delta); d != "" {
				t.output.WriteString(d)
				trySend(t.msgCh, Message{Type: MessageText, Content: d})
			}
		case "thinking_delta":
			if d := evt.AssistantMessageEvent.Delta; d != "" {
				trySend(t.msgCh, Message{Type: MessageThinking, Content: d})
			}
		}

	case "tool_execution_start":
		t.progress.start(evt.ToolCallID)
		var params map[string]any
		if len(evt.Args) > 0 {
			_ = json.Unmarshal(evt.Args, &params)
		}
		trySend(t.msgCh, Message{
			Type:   MessageToolUse,
			Tool:   evt.ToolName,
			CallID: evt.ToolCallID,
			Input:  params,
		})

	case "tool_execution_update":
		// Activity-only: no content, so tool output never reaches the
		// transcript or logs. The daemon stamps activity on arrival.
		if t.progress.observe(&evt) {
			trySend(t.msgCh, Message{Type: MessageProgress, Tool: evt.ToolName, CallID: evt.ToolCallID})
		}

	case "tool_execution_end":
		t.progress.end(evt.ToolCallID)
		trySend(t.msgCh, Message{
			Type:   MessageToolResult,
			CallID: evt.ToolCallID,
			Output: decodePiResult(evt.Result),
		})

	case "turn_end":
		msg := decodePiMessage(evt.Message)
		if msg == nil {
			return
		}
		if msg.Usage != nil {
			model := msg.Model
			if model == "" {
				model = t.opts.Model
			}
			if model == "" {
				model = "unknown"
			}
			u := t.usage[model]
			u.InputTokens += msg.Usage.Input
			u.OutputTokens += msg.Usage.Output
			u.CacheReadTokens += msg.Usage.CacheRead
			u.CacheWriteTokens += msg.Usage.CacheWrite
			t.usage[model] = u
		}
		if msg.StopReason == "error" {
			turnError := msg.ErrorMessage
			if turnError == "" {
				turnError = t.label + " ended the turn with an error"
			}
			t.turnErrors.record(turnError)
		} else {
			t.turnErrors.clear()
		}

	case "agent_end":
		msg := lastPiAssistantMessage(evt.Messages)
		if msg != nil && msg.StopReason == "error" {
			runError := msg.ErrorMessage
			if runError == "" {
				runError = t.label + " ended the run with an error"
			}
			t.turnErrors.record(runError)
		}

	case "error":
		errText := decodePiString(evt.Message)
		trySend(t.msgCh, Message{Type: MessageError, Content: errText})
		if t.finalStatus == "completed" {
			t.finalStatus = "failed"
			t.finalError = errText
		}

	case "auto_retry_end":
		if evt.Success {
			t.turnErrors.clear()
		} else if t.finalStatus == "completed" {
			t.finalStatus = "failed"
			if evt.FinalError != "" {
				t.finalError = evt.FinalError
			} else {
				t.finalError = t.label + " exhausted automatic retries"
			}
		}
	}

	// A prompt answered "handled" starts no run, so no agent_settled follows.
	if !t.settled && t.supplements.isSettled() {
		t.markSettled(false)
	}
}

// piWarmFingerprint hashes every session-immutable launch input. The session
// path is the pool key and is intentionally absent: the process that spawned a
// session and the turn that resumes it must share one fingerprint.
func (b *piBackend) piWarmFingerprint(execPath string, opts ExecOptions) string {
	optsForFP := opts
	optsForFP.ResumeSessionID = ""
	optsForFP.piMcpExtensionPath = ""
	return computeWarmSessionFingerprint(WarmSessionFingerprintInput{
		Provider:      "pi",
		Executable:    execPath,
		LaunchPrefix:  b.cfg.LaunchPrefix,
		Args:          buildPiArgs("", optsForFP, b.cfg.Logger),
		Cwd:           opts.Cwd,
		Model:         opts.Model,
		ThinkingLevel: opts.ThinkingLevel,
		McpConfig:     opts.McpConfig,
		BriefHash:     opts.WarmPoolBriefHash,
		Env:           b.cfg.Env,
		ExtraFlags:    []string{fmt.Sprintf("supplement=%t", opts.EnableTaskSupplement)},
	})
}

// acquirePiWarmProcess checks out the process parked for sessionID, refreshes
// its task credentials, and verifies the RPC loop still answers before the
// turn is allowed to use it. Any failure evicts and closes the process, and
// the caller spawns a fresh one.
func (b *piBackend) acquirePiWarmProcess(sessionID, fingerprint string) *piWarmProcess {
	if sessionID == "" {
		return nil
	}
	acquired := b.cfg.WarmPool.Acquire("pi", sessionID, fingerprint)
	if acquired == nil {
		return nil
	}
	proc, ok := acquired.(*piWarmProcess)
	if !ok {
		acquired.Close()
		return nil
	}
	if err := WriteTaskEnvFile(proc.taskEnvFile, b.cfg.Env); err != nil {
		b.cfg.Logger.Warn("pi warm session: failed to refresh task env overlay; evicting", "error", err)
		proc.Close()
		return nil
	}
	timeout := b.warmProbeTimeout
	if timeout <= 0 {
		timeout = defaultPiWarmProbeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	state, err := proc.probeGetState(ctx)
	cancel()
	if err != nil || state.IsStreaming {
		b.cfg.Logger.Info("pi warm session failed its liveness probe; evicting",
			"pid", proc.cmd.Process.Pid, "error", err, "streaming", state.IsStreaming)
		proc.Close()
		return nil
	}
	if state.SessionFile != "" && !samePiSessionPath(state.SessionFile, sessionID) {
		b.cfg.Logger.Info("pi warm session serves a different transcript; evicting",
			"pid", proc.cmd.Process.Pid, "want", sessionID, "got", state.SessionFile)
		proc.Close()
		return nil
	}
	return proc
}

func samePiSessionPath(a, b string) bool {
	ca, errA := filepath.Abs(a)
	cb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(ca) == filepath.Clean(cb)
}

// spawnPiWarmProcess starts one long-lived RPC process with a private session
// dir and task-env overlay. Volatile credentials travel through the overlay,
// never the static environment. A session that another execution already
// holds returns the same transient resume-rejection a direct run produces.
func (b *piBackend) spawnPiWarmProcess(execName, lookedUp string, opts ExecOptions, fingerprint string) (*piWarmProcess, *Session, error) {
	label := "pi"
	sessionPath := opts.ResumeSessionID
	var err error
	if sessionPath == "" {
		sessionPath, err = newPiSessionPath()
		if err != nil {
			return nil, nil, fmt.Errorf("%s session path: %w", label, err)
		}
	}
	if err := ensurePiSessionFile(sessionPath); err != nil {
		return nil, nil, fmt.Errorf("%s session file: %w", label, err)
	}
	sessionLock, locked, err := tryLockPiSessionFile(sessionPath)
	if err != nil {
		return nil, nil, fmt.Errorf("%s session lock: %w", label, err)
	}
	if !locked {
		if opts.ResumeSessionID != "" {
			return nil, piResumeFailureSession(Result{
				Status:                  "failed",
				Error:                   fmt.Sprintf("%s session file %q is already in use by another execution", label, sessionPath),
				ResumeRejectedTransient: true,
			}), nil
		}
		return nil, nil, fmt.Errorf("%s session file %q is already in use", label, sessionPath)
	}

	cleanupLock := func() { releasePiSessionFileLock(sessionLock) }
	var extensionPath string
	cleanupExtension := func() { removePiMcpExtension(extensionPath) }
	extensionPath, err = b.preparePiMcpExtension(opts.McpConfig)
	if err != nil {
		cleanupLock()
		return nil, nil, fmt.Errorf("%s mcp extension: %w", label, err)
	}
	opts.piMcpExtensionPath = extensionPath

	sessionDir, err := os.MkdirTemp("", "multica-pi-warm-*")
	if err != nil {
		cleanupExtension()
		cleanupLock()
		return nil, nil, fmt.Errorf("create warm pi session dir: %w", err)
	}
	cleanupSessionDir := func() { _ = os.RemoveAll(sessionDir) }
	sessionTempDir := filepath.Join(sessionDir, "tmp")
	if err := os.MkdirAll(sessionTempDir, 0o700); err != nil {
		cleanupSessionDir()
		cleanupExtension()
		cleanupLock()
		return nil, nil, fmt.Errorf("create warm pi temp dir: %w", err)
	}
	taskEnvFile := filepath.Join(sessionDir, "task-env.json")
	if err := WriteTaskEnvFile(taskEnvFile, b.cfg.Env); err != nil {
		cleanupSessionDir()
		cleanupExtension()
		cleanupLock()
		return nil, nil, fmt.Errorf("write warm pi task env overlay: %w", err)
	}
	childEnv := PreparePooledChildEnv(b.cfg.Env, taskEnvFile, sessionTempDir)

	args := buildPiArgs(sessionPath, opts, b.cfg.Logger)
	cmd, _, _ := b.cfg.commandAt(execName).execVia(context.Background(), choosePiInvocation, lookedUp, args, b.cfg.Logger)
	cmd.Cancel = func() error { return nil }
	hideAgentWindow(cmd)
	b.cfg.logAgentCommand(cmd, newAgentCommandLogArgs(args))
	cmd.WaitDelay = 10 * time.Second
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = buildEnv(childEnv)
	// The runtime becomes init of its own PID namespace on hosts that allow an
	// unprivileged user namespace. The kernel then owns teardown: when init
	// exits, every descendant is SIGKILLed regardless of setsid or double-fork.
	piContained := applyPiNamespace(cmd)

	cleanupAll := func() {
		cleanupSessionDir()
		cleanupExtension()
		cleanupLock()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cleanupAll()
		return nil, nil, fmt.Errorf("%s stdout pipe: %w", label, err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		closePiReadPipe(stdout)
		cleanupAll()
		return nil, nil, fmt.Errorf("%s stdin pipe: %w", label, err)
	}
	stderrRead, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		closePiReadPipe(stdout)
		cleanupAll()
		return nil, nil, fmt.Errorf("%s stderr pipe: %w", label, err)
	}
	stderrWatch := newPiStderrWatcher(newLogWriter(b.cfg.Logger, "["+label+":stderr] "))
	if err := startOwnedProcessTree(cmd, b.cfg.Logger); err != nil {
		_ = stdin.Close()
		closePiReadPipe(stdout)
		closePiReadPipe(stderrRead)
		cleanupAll()
		return nil, nil, fmt.Errorf("start %s: %w", label, err)
	}
	stderrDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(stderrWatch, stderrRead)
		close(stderrDone)
	}()
	grace := b.terminateGrace
	if grace <= 0 {
		grace = 2 * time.Second
	}
	cleanup := newPiRunCleanup(cmd)
	if piContained {
		cleanup.setContainment(capturePiNamespace(cmd.Process.Pid))
	}
	proc := &piWarmProcess{
		fingerprint:   fingerprint,
		sessionPath:   sessionPath,
		sessionLock:   sessionLock,
		cmd:           cmd,
		stdin:         stdin,
		stdout:        stdout,
		stderrRead:    stderrRead,
		stderr:        stderrWatch,
		stderrDone:    stderrDone,
		writeMu:       &sync.Mutex{},
		extensionPath: extensionPath,
		sessionDir:    sessionDir,
		taskEnvFile:   taskEnvFile,
		cleanup:       cleanup,
		grace:         grace,
		logger:        b.cfg.Logger,
		procDone:      make(chan struct{}),
	}
	return proc, nil, nil
}

// executeWarm runs a turn on a pooled RPC process. handled=false means the run
// requires the direct path (transcript relocation cannot be served by a
// process that already holds the old inode).
func (b *piBackend) executeWarm(ctx context.Context, prompt string, opts ExecOptions) (*Session, error, bool) {
	label := "pi"
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("%s prompt must not be empty", label), true
	}
	execName := b.cfg.ExecutablePath
	if execName == "" {
		execName = b.defaultExecutable
	}
	if execName == "" {
		execName = "pi"
	}
	lookedUp, err := exec.LookPath(execName)
	if err != nil {
		return nil, fmt.Errorf("%s executable not found at %q: %w", label, execName, err), true
	}
	checkCleanup := b.cleanupPreflight
	if checkCleanup == nil {
		checkCleanup = checkPiCleanupSupport
	}
	if err := checkCleanup(); err != nil {
		return nil, fmt.Errorf("%s process cleanup unavailable before start: %w", label, err), true
	}

	// Relocation rewrites the transcript inode, which a parked process still
	// holds open. Evict it so the direct path can relocate under its own lock.
	if opts.ResumeSessionID != "" && opts.RelocatePiSessionCwd && b.cfg.BuiltinRuntime {
		b.cfg.WarmPool.Evict("pi", opts.ResumeSessionID)
		return nil, nil, false
	}

	if b.cfg.BuiltinRuntime && opts.SkillInvocation != nil {
		prompt = opts.SkillInvocation.piSkillPrompt(opts.PiSkillPaths, b.cfg.LaunchPrefix, opts.ExtraArgs, opts.CustomArgs)
	}

	runCtx, cancel := runContext(ctx, opts.Timeout)

	fingerprint := b.piWarmFingerprint(execName, opts)
	var proc *piWarmProcess
	warmHit := false
	if opts.ResumeSessionID != "" {
		proc = b.acquirePiWarmProcess(opts.ResumeSessionID, fingerprint)
		warmHit = proc != nil
	}
	spawn := func() error {
		var failed *Session
		var spawnErr error
		proc, failed, spawnErr = b.spawnPiWarmProcess(execName, lookedUp, opts, fingerprint)
		if spawnErr != nil {
			return spawnErr
		}
		if failed != nil {
			cancel()
			return errPiWarmResumeRejected{session: failed}
		}
		return nil
	}
	if proc == nil {
		if err := spawn(); err != nil {
			var rejected errPiWarmResumeRejected
			if errors.As(err, &rejected) {
				return rejected.session, nil, true
			}
			cancel()
			return nil, err, true
		}
	}

	var turn *piWarmTurn
	attach := func() bool {
		turnErrorGrace := b.turnErrorGrace
		if turnErrorGrace <= 0 {
			turnErrorGrace = defaultPiTurnErrorGrace
		}
		turn = newPiWarmTurn(proc, label, opts)
		turn.turnErrors = newPiTurnErrorGuard(turnErrorGrace, func() {
			b.cfg.Logger.Info(label + " turn error recovery grace expired; stopping warm runtime")
			go proc.stop()
		})
		return proc.attach(turn)
	}
	if !attach() {
		// The process died between the probe and the handover. Replace it once
		// with a fresh spawn; the released lock lets the resume proceed.
		proc.Close()
		warmHit = false
		if err := spawn(); err != nil {
			var rejected errPiWarmResumeRejected
			if errors.As(err, &rejected) {
				return rejected.session, nil, true
			}
			cancel()
			return nil, err, true
		}
		if !attach() {
			proc.Close()
			cancel()
			return nil, fmt.Errorf("%s warm process exited before the turn started", label), true
		}
	}
	if warmHit {
		b.cfg.Logger.Info("pi warm session reused",
			"pid", proc.cmd.Process.Pid,
			"session_id", proc.sessionPath,
			"cwd", opts.Cwd,
			"model", opts.Model,
		)
		trySend(turn.msgCh, Message{Type: MessageStatus, Status: "running", SessionID: proc.sessionPath})
	} else {
		// Start reading only after a turn is attached so no early record is lost.
		go proc.readStdout()
	}

	writeErrCh := make(chan error, 1)
	go func() {
		err := turn.supplements.write(runCtx, map[string]string{"id": "initial-prompt", "type": "prompt", "message": prompt})
		if err != nil {
			go proc.stop()
		}
		writeErrCh <- err
	}()

	go func() {
		defer cancel()
		defer turn.supplements.stop()
		defer close(turn.msgCh)
		defer close(turn.resCh)

		select {
		case <-turn.settledCh:
		case <-proc.procDone:
			// A settle that raced the exit still owns the outcome.
			select {
			case <-turn.settledCh:
			default:
			}
		case <-runCtx.Done():
			proc.requestTerminate()
			select {
			case <-proc.procDone:
			case <-time.After(piSettledExitGrace):
				proc.stop()
				select {
				case <-proc.procDone:
				case <-time.After(piCleanupBudget + time.Second):
				}
			}
		}

		proc.detach(turn)
		writeErr := <-writeErrCh
		lastTurnError, turnErrorGraceExpired := turn.turnErrors.finish()
		scanErr, exitErr := proc.getErrors()

		finalStatus := turn.finalStatus
		finalError := turn.finalError
		authoritative := turn.authoritative
		settled := turn.settled

		switch {
		case settled:
			if lastTurnError != "" && finalStatus == "completed" {
				finalStatus = "failed"
				finalError = lastTurnError
			}
			authoritative = true
		case runCtx.Err() == context.DeadlineExceeded:
			finalStatus = "timeout"
			finalError = fmt.Sprintf("%s timed out after %s", label, opts.Timeout)
		case runCtx.Err() == context.Canceled:
			if lastTurnError != "" {
				finalStatus = "failed"
				finalError = lastTurnError
				authoritative = true
			} else {
				finalStatus = "aborted"
				finalError = "execution cancelled"
			}
		case turnErrorGraceExpired:
			finalStatus = "failed"
			finalError = lastTurnError
			authoritative = true
		case scanErr != nil && finalStatus == "completed":
			authoritative = true
			finalStatus = "failed"
			finalError = fmt.Sprintf("%s stdout read error: %v", label, scanErr)
			if lastTurnError != "" {
				finalError = lastTurnError + "; " + finalError
			}
		case runCtx.Err() == nil && finalStatus == "completed":
			authoritative = true
			finalStatus = "failed"
			finalError = "pi RPC exited before agent_settled"
		case exitErr != nil && finalStatus == "completed":
			authoritative = true
			finalStatus = "failed"
			if lastTurnError != "" {
				finalError = fmt.Sprintf("%s; %s exited with error: %v", lastTurnError, label, exitErr)
			} else {
				finalError = fmt.Sprintf("%s exited with error: %v", label, exitErr)
			}
		case writeErr != nil && finalStatus == "completed":
			authoritative = true
			finalStatus = "failed"
			finalError = fmt.Sprintf("%s prompt write failed: %v", label, writeErr)
		case lastTurnError != "" && finalStatus == "completed":
			authoritative = true
			finalStatus = "failed"
			finalError = lastTurnError
		case runCtx.Err() == nil:
			authoritative = true
		}

		parked := proc.Alive() &&
			settled &&
			finalStatus == "completed" &&
			lastTurnError == "" &&
			!turnErrorGraceExpired &&
			scanErr == nil &&
			writeErr == nil &&
			runCtx.Err() == nil &&
			proc.cleanup.tools.Load() == 0 &&
			proc.sessionPath != ""
		if parked {
			proc.clearTaskEnv()
			b.cfg.WarmPool.Park("pi", proc.sessionPath, proc)
		} else {
			if !proc.Close() {
				authoritative = true
				finalStatus = "cleanup_unconfirmed"
				finalError = fmt.Sprintf("%s process cleanup unconfirmed: background processes may still be running. Check them before manually rerunning this task. %s", label, finalError)
			}
		}
		if cleanupErr := proc.cleanupError(); cleanupErr != nil && finalStatus != "cleanup_unconfirmed" {
			authoritative = true
			finalStatus = "cleanup_unconfirmed"
			finalError = fmt.Sprintf("%s process cleanup unconfirmed: %v; background processes may still be running. Check them before manually rerunning this task. %s", label, cleanupErr, finalError)
		}
		// Match the direct path: a runtime that exited with a tool in flight
		// before its descendants could be recorded may have left a detached
		// process behind. The turn must not report clean.
		if ownershipErr := proc.cleanup.toolOwnershipError(); ownershipErr != nil && finalStatus != "cleanup_unconfirmed" {
			authoritative = true
			finalStatus = "cleanup_unconfirmed"
			finalError = fmt.Sprintf("%s process cleanup unconfirmed: %v; background processes may still be running. Check them before manually rerunning this task. %s", label, ownershipErr, finalError)
		}

		duration := time.Since(turn.startTime)
		b.cfg.Logger.Info(label+" finished", "pid", proc.cmd.Process.Pid, "status", finalStatus, "warm_pool", parked, "duration", duration.Round(time.Millisecond).String())
		if authoritative {
			turn.turnErrors.markTerminal()
		}

		turn.resCh <- Result{
			Status:         finalStatus,
			Output:         turn.output.String(),
			Error:          finalError,
			DurationMs:     duration.Milliseconds(),
			SessionID:      proc.sessionPath,
			Usage:          turn.usage,
			ResumeRejected: opts.ResumeSessionID != "" && proc.stderr.resumeRefused(),
		}
	}()

	session := &Session{
		CleanupRequired:  true,
		Messages:         turn.msgCh,
		Result:           turn.resCh,
		TerminalObserved: turn.turnErrors.terminalObserved,
		Supplement:       turn.supplements.send,
		SupplementReady:  turn.supplements.ready,
		Probe:            turn.supplements.probe,
	}
	return session, nil, true
}

// errPiWarmResumeRejected carries the transient-rejection Session out of the
// spawn closure without a second return channel.
type errPiWarmResumeRejected struct {
	session *Session
}

func (e errPiWarmResumeRejected) Error() string { return "pi warm resume rejected" }
