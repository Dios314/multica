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
	text, input, output string
}

func (b logRedactionBackend) Execute(_ context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	msgs := make(chan agent.Message, 4)
	res := make(chan agent.Result, 1)
	msgs <- agent.Message{Type: agent.MessageText, Content: b.text}
	msgs <- agent.Message{Type: agent.MessageToolUse, Tool: "bash", CallID: "redaction-call", Input: map[string]any{"command": b.input}}
	msgs <- agent.Message{Type: agent.MessageToolResult, Tool: "bash", CallID: "redaction-call", Output: b.output}
	close(msgs)
	res <- agent.Result{Status: "completed", Output: "done"}
	close(res)
	return &agent.Session{Messages: msgs, Result: res}, nil
}

// TestExecuteAndDrain_LogsAgentTextMetadataWithoutContent pins the dated-log
// boundary: the task-correlated agent event and its text length stay, while
// the agent's body and the tool input/output never reach the file sink.
func TestExecuteAndDrain_LogsAgentTextMetadataWithoutContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	w, err := daemonlog.New(daemonlog.Config{Dir: dir, WarnInterval: time.Hour})
	if err != nil {
		t.Fatalf("daemonlog.New: %v", err)
	}
	base := slog.New(daemonlog.NewHandler(w, "redaction-instance", slog.LevelDebug)).With("component", "daemon")
	taskID := "task-redaction-0001"
	taskLog := base.With("task", taskID)
	d := &Daemon{client: NewClient(srv.URL), logger: base}

	text := "CANARY_AGENT_BODY_7f3a9 正文"
	inCanary := "CANARY_TOOL_INPUT_7f3a9"
	outCanary := "CANARY_TOOL_OUTPUT_7f3a9"
	if _, _, err := d.executeAndDrain(context.Background(), logRedactionBackend{text, inCanary, outCanary}, "p", agent.ExecOptions{}, taskLog, taskID, "", new(atomic.Int32)); err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	matches, err := filepath.Glob(filepath.Join(dir, "daemon-*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("dated files = %v (err %v), want exactly 1", matches, err)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read dated log: %v", err)
	}
	body := string(data)

	for _, canary := range []string{"CANARY_AGENT_BODY_7f3a9", inCanary, outCanary} {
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
}
