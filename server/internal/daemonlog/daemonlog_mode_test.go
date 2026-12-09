package daemonlog

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// TestWriterTightensReopenedFile pins the upgrade-day path: a dated file left
// group/world-readable by an older build becomes owner-only the first time the
// writer reopens it, and its existing content is preserved.
func TestWriterTightensReopenedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not meaningful on Windows")
	}
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	path := filepath.Join(dir, FileNameForDate(now))
	if err := os.WriteFile(path, []byte("old line\n"), 0o644); err != nil {
		t.Fatalf("seed old file: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("seed mode: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("precondition mode = %v (err %v), want 0644", info.Mode().Perm(), err)
	}

	w, err := New(Config{Dir: dir, Now: func() time.Time { return now }, WarnInterval: time.Hour})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	slog.New(NewHandler(w, "tighten-instance", slog.LevelInfo)).Info("reopened")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat after reopen: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("reopened file mode = %#o, want 0600", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read reopened file: %v", err)
	}
	if string(data[:9]) != "old line\n" {
		t.Fatalf("old content was not preserved: %q", string(data))
	}
	if !strings.Contains(string(data), "reopened") {
		t.Fatal("new record was not appended")
	}
}

// TestWriterRefusesSymlinkedLogFile pins that neither the writer nor the
// opener follows a symlink planted at the dated path: the target keeps its
// content and the failure is counted instead of hidden.
func TestWriterRefusesSymlinkedLogFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("target line\n"), 0o600); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatalf("target mode: %v", err)
	}
	link := filepath.Join(dir, FileNameForDate(now))
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	w, err := New(Config{Dir: dir, Now: func() time.Time { return now }, WarnInterval: time.Hour, Health: io.Discard})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	slog.New(NewHandler(w, "symlink-instance", slog.LevelInfo)).Info("must not follow")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(data) != "target line\n" {
		t.Fatalf("symlink target changed: %q", string(data))
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("symlink target mode changed: %v (err %v)", info.Mode().Perm(), err)
	}
	if stats := w.Stats(); stats.WriteErrors == 0 {
		t.Fatal("symlink refusal was not counted as a write error")
	}
	if stats := w.Stats(); stats.Written != 0 {
		t.Fatalf("writer reported %d written records through a symlink", stats.Written)
	}
}

// TestOpenOwnedLogFileRejectsForeignName pins the "explicit daemon log file"
// scope: even the opener itself refuses a path that is not one of the dated
// files this writer owns.
func TestOpenOwnedLogFileRejectsForeignName(t *testing.T) {
	if _, err := openOwnedLogFile(filepath.Join(t.TempDir(), "other.log")); err == nil {
		t.Fatal("opener accepted a non-owned log name")
	}
}
