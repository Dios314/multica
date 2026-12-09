package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemonlog"
	"github.com/multica-ai/multica/server/pkg/agent"
)

type logRedactionBackend struct {
	text, input, output, errText string
}

func (b logRedactionBackend) Execute(_ context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	msgs := make(chan agent.Message, 5)
	res := make(chan agent.Result, 1)
	msgs <- agent.Message{Type: agent.MessageText, Content: b.text}
	msgs <- agent.Message{Type: agent.MessageToolUse, Tool: "bash", CallID: "redaction-call", Input: map[string]any{"command": b.input}}
	msgs <- agent.Message{Type: agent.MessageToolResult, Tool: "bash", CallID: "redaction-call", Output: b.output}
	msgs <- agent.Message{Type: agent.MessageError, Content: b.errText, SessionID: "redaction-session"}
	close(msgs)
	res <- agent.Result{Status: "completed", Output: "done"}
	close(res)
	return &agent.Session{Messages: msgs, Result: res}, nil
}

// newDatedTestLogger builds the real dated sink at the production DEBUG level.
func newDatedTestLogger(t *testing.T, instance string) (string, *slog.Logger, *daemonlog.Writer) {
	t.Helper()
	dir := t.TempDir()
	w, err := daemonlog.New(daemonlog.Config{Dir: dir, WarnInterval: time.Hour})
	if err != nil {
		t.Fatalf("daemonlog.New: %v", err)
	}
	logger := slog.New(daemonlog.NewHandler(w, instance, slog.LevelDebug))
	return dir, logger, w
}

func readDatedTestLog(t *testing.T, dir string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "daemon-*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("dated files = %v (err %v), want exactly 1", matches, err)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read dated log: %v", err)
	}
	return string(data)
}

// TestExecuteAndDrain_LogsAgentTextMetadataWithoutContent pins the dated-log
// boundary for the whole stream: agent body and error body, tool input and
// tool output never reach the file sink, while the task-correlated events,
// their classes, sizes and tool identity stay.
func TestExecuteAndDrain_LogsAgentTextMetadataWithoutContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	dir, base, w := newDatedTestLogger(t, "redaction-instance")
	base = base.With("component", "daemon")
	taskID := "task-redaction-0001"
	taskLog := base.With("task", taskID)
	d := &Daemon{client: NewClient(srv.URL), logger: base}

	text := "CANARY_AGENT_BODY_7f3a9 正文"
	inCanary := "CANARY_TOOL_INPUT_7f3a9"
	outCanary := "CANARY_TOOL_OUTPUT_7f3a9"
	errCanary := "CANARY_AGENT_ERROR_7f3a9 错误正文"
	if _, _, err := d.executeAndDrain(context.Background(), logRedactionBackend{text, inCanary, outCanary, errCanary}, "p", agent.ExecOptions{}, taskLog, taskID, "", new(atomic.Int32)); err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	body := readDatedTestLog(t, dir)
	for _, canary := range []string{"CANARY_AGENT_BODY_7f3a9", inCanary, outCanary, "CANARY_AGENT_ERROR_7f3a9"} {
		if strings.Contains(body, canary) {
			t.Errorf("dated log contains %q; content must not leave the task transcript path", canary)
		}
	}
	if !strings.Contains(body, "DBG agent ") {
		t.Error("dated log is missing the agent event")
	}
	if want := fmt.Sprintf("text_chars=%d", len([]rune(text))); !strings.Contains(body, want) {
		t.Errorf("dated log is missing %q", want)
	}
	if !strings.Contains(body, "task="+taskID) {
		t.Error("dated log is missing the task correlation")
	}
	if !strings.Contains(body, "tool #1: bash") || !strings.Contains(body, "tool_result observed") {
		t.Error("dated log is missing the tool events")
	}
	if !strings.Contains(body, "ERR agent error") {
		t.Error("dated log is missing the agent error event")
	}
	if !strings.Contains(body, "error_type=agent_message") || !strings.Contains(body, "stage=agent_stream") {
		t.Error("dated log is missing the fixed error class/stage")
	}
	if want := fmt.Sprintf("content_chars=%d", len([]rune(errCanary))); !strings.Contains(body, want) {
		t.Errorf("dated log is missing %q", want)
	}
	if !strings.Contains(body, "session_id=redaction-session") {
		t.Error("dated log is missing the error session correlation")
	}
}

// TestLogAgentResultDetail_RedactsResultError pins the terminal-result line:
// result.Error can quote the provider or prompt, so only its class and size
// survive next to the status and correlation fields.
func TestLogAgentResultDetail_RedactsResultError(t *testing.T) {
	dir, base, w := newDatedTestLogger(t, "result-instance")
	taskLog := base.With("component", "daemon").With("task", "task-result-0001")

	canary := "CANARY_RESULT_ERROR_7f3a9 结果错误"
	logAgentResultDetail(taskLog, agent.Result{
		Status:    "failed",
		Output:    "x",
		SessionID: "sess-result",
		Error:     canary,
		Usage:     map[string]agent.TokenUsage{"m": {}},
	})
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	body := readDatedTestLog(t, dir)
	if strings.Contains(body, "CANARY_RESULT_ERROR_7f3a9") {
		t.Error("dated log contains the result error body")
	}
	for _, want := range []string{
		"DBG agent result detail",
		"status=failed",
		"error_type=agent_result",
		fmt.Sprintf("error_chars=%d", len([]rune(canary))),
		"output_bytes=1",
		"session_id=sess-result",
		"models_with_usage=1",
		"task=task-result-0001",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dated log is missing %q", want)
		}
	}
}

// TestLogSessionResumeFailure_RedactsProviderError pins the resume-fallback
// warning: the provider error text stays out, the fixed class and size remain.
func TestLogSessionResumeFailure_RedactsProviderError(t *testing.T) {
	dir, base, w := newDatedTestLogger(t, "resume-instance")
	taskLog := base.With("component", "daemon").With("task", "task-resume-0001")

	canary := "CANARY_RESUME_ERROR_7f3a9 提供方错误"
	logSessionResumeFailure(taskLog, canary)
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	body := readDatedTestLog(t, dir)
	if strings.Contains(body, "CANARY_RESUME_ERROR_7f3a9") {
		t.Error("dated log contains the provider error body")
	}
	for _, want := range []string{
		"WRN session resume failed, retrying with fresh session",
		"reason=resume_fallback",
		"error_type=session_resume",
		fmt.Sprintf("error_chars=%d", len([]rune(canary))),
		"task=task-resume-0001",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dated log is missing %q", want)
		}
	}
}
