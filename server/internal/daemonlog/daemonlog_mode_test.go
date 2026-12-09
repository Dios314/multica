package daemonlog

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestWriterCreatesOwnerOnlyFiles pins the permission of dated log files: the
// writer's default opener must create them owner-only, not world-readable.
func TestWriterCreatesOwnerOnlyFiles(t *testing.T) {
	dir := t.TempDir()
	w, err := New(Config{Dir: dir, WarnInterval: time.Hour})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	slog.New(NewHandler(w, "mode-instance", slog.LevelInfo)).Info("mode check")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	matches, err := filepath.Glob(filepath.Join(dir, "daemon-*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("dated files = %v (err %v), want exactly 1", matches, err)
	}
	info, err := os.Stat(matches[0])
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("dated log mode = %#o, want 0600", got)
	}
}
