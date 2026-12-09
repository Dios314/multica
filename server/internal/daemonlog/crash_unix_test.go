//go:build unix

package daemonlog

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestCrashHelperProcess is the child half of
// TestSigkillSelfCreatedChildIntegrity. It is a no-op unless the parent
// re-executes the test binary with DAEMONLOG_CRASH_HELPER=1. The child writes
// to a real file through the package's default os.OpenFile path, reports its
// own PID and progress on stdout, and then blocks until the parent SIGKILLs
// it. The parent only ever signals the PID returned by exec.Cmd.Start, so no
// other process can be hit.
func TestCrashHelperProcess(t *testing.T) {
	if os.Getenv("DAEMONLOG_CRASH_HELPER") != "1" {
		t.Skip("helper process for TestSigkillSelfCreatedChildIntegrity")
	}
	dir := os.Getenv("DAEMONLOG_CRASH_DIR")
	mode := os.Getenv("DAEMONLOG_CRASH_MODE")
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	cfg := Config{
		Dir:      dir,
		Location: time.Local,
		Now:      func() time.Time { return fixed },
		Health:   io.Discard,
	}
	switch mode {
	case "flush":
		// The explicit Flush is the only writer progress before the kill;
		// enqueued extras must stay in memory and be lost.
		cfg.FlushInterval = time.Hour
	case "stream":
		// Continuous small-batch writing, so the kill can land mid-flight.
		cfg.FlushInterval = 5 * time.Millisecond
		cfg.BatchMaxEntries = 16
		cfg.BatchMaxBytes = 4 << 10
	default:
		fmt.Printf("ERROR unknown mode %q\n", mode)
		os.Exit(2)
	}
	w, err := New(cfg)
	if err != nil {
		fmt.Printf("ERROR %v\n", err)
		os.Exit(2)
	}
	pid := os.Getpid()
	if mode == "flush" {
		const flushed = 200
		const queued = 50
		for seq := uint64(1); seq <= flushed; seq++ {
			if !w.Enqueue(seq, line(seq)) {
				fmt.Printf("ERROR enqueue %d refused\n", seq)
				os.Exit(2)
			}
		}
		if err := w.Flush(context.Background()); err != nil {
			fmt.Printf("ERROR flush: %v\n", err)
			os.Exit(2)
		}
		for seq := uint64(flushed + 1); seq <= flushed+queued; seq++ {
			if !w.Enqueue(seq, line(seq)) {
				fmt.Printf("ERROR enqueue %d refused\n", seq)
				os.Exit(2)
			}
		}
		fmt.Printf("READY %d %d %d\n", pid, flushed, queued)
	} else {
		fmt.Printf("READY %d 0 0\n", pid)
		// Slow enough that the bounded queue never fills: a dropped record
		// would create a legitimate sequence gap and muddy the assertion.
		for seq := uint64(1); ; seq++ {
			w.Enqueue(seq, line(seq))
			time.Sleep(50 * time.Microsecond)
		}
	}
	select {} // wait for SIGKILL
}

type crashChild struct {
	cmd    *exec.Cmd
	stdout *bufio.Reader
	pid    int
}

func startCrashChild(t *testing.T, dir, mode string) *crashChild {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"DAEMONLOG_CRASH_HELPER=1",
		"DAEMONLOG_CRASH_DIR="+dir,
		"DAEMONLOG_CRASH_MODE="+mode,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &crashChild{cmd: cmd, stdout: bufio.NewReader(stdout), pid: cmd.Process.Pid}
	// Only this PID, never a process found by name.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return child
}

func (c *crashChild) awaitReady(t *testing.T, mode string) (flushed, queued int) {
	t.Helper()
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		s, err := c.stdout.ReadString('\n')
		ch <- lineResult{s, err}
	}()
	var first string
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read helper readiness: %v", res.err)
		}
		first = strings.TrimSpace(res.line)
	case <-time.After(30 * time.Second):
		t.Fatal("helper did not report readiness")
	}
	if strings.HasPrefix(first, "ERROR") {
		t.Fatalf("helper: %s", first)
	}
	var pid int
	if _, err := fmt.Sscanf(first, "READY %d %d %d", &pid, &flushed, &queued); err != nil {
		t.Fatalf("helper readiness line %q: %v", first, err)
	}
	if pid != c.pid {
		t.Fatalf("helper PID %d does not match exec.Cmd PID %d", pid, c.pid)
	}
	if pid == os.Getpid() {
		t.Fatalf("helper PID equals the test process PID %d", pid)
	}
	t.Logf("started helper mode=%s pid=%d (test pid=%d)", mode, pid, os.Getpid())
	return flushed, queued
}

func readLogLines(t *testing.T, dir string) (lines []string, tornTail bool) {
	t.Helper()
	day := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	path := filepath.Join(dir, FileNameForDate(day))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	content := string(raw)
	if content == "" {
		return nil, false
	}
	complete := content
	if !strings.HasSuffix(complete, "\n") {
		tornTail = true
		if idx := strings.LastIndexByte(complete, '\n'); idx >= 0 {
			complete = complete[:idx+1]
		} else {
			complete = ""
		}
	}
	complete = strings.TrimSuffix(complete, "\n")
	if complete == "" {
		return nil, tornTail
	}
	return strings.Split(complete, "\n"), tornTail
}

var crashSeqRe = regexp.MustCompile(`event_seq=(\d+)$`)

func checkContiguous(t *testing.T, lines []string, wantCount int) {
	t.Helper()
	if wantCount >= 0 && len(lines) != wantCount {
		t.Fatalf("got %d complete lines, want %d", len(lines), wantCount)
	}
	for i, l := range lines {
		m := crashSeqRe.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("line %d is not a complete structured record: %q", i, l)
		}
		var seq uint64
		if _, err := fmt.Sscanf(m[1], "%d", &seq); err != nil {
			t.Fatalf("line %d seq parse: %v", i, err)
		}
		if seq != uint64(i+1) {
			t.Fatalf("line %d has event_seq=%d, want %d (gap or reorder)", i, seq, i+1)
		}
	}
}

// TestSigkillSelfCreatedChildIntegrity kills only the test-created child
// process (SIGKILL via the PID returned by exec.Cmd.Start) and checks what a
// reader can still rely on:
//
//   - after an explicit Flush, every flushed record is in the file and every
//     line is complete and contiguous; records still in the async queue are
//     lost, which is the documented durability boundary;
//   - when the kill lands during continuous small-batch writing, every
//     newline-terminated line is complete and contiguous, and at most the
//     final unterminated line is torn.
func TestSigkillSelfCreatedChildIntegrity(t *testing.T) {
	t.Run("flushed_prefix_survives_queued_tail_is_lost", func(t *testing.T) {
		dir := t.TempDir()
		child := startCrashChild(t, dir, "flush")
		flushed, queued := child.awaitReady(t, "flush")

		// Flush returned before READY, so the whole prefix must already be
		// visible to another process (written to the OS file, not fsynced).
		lines, torn := readLogLines(t, dir)
		if torn {
			t.Fatalf("file ended mid-line before the kill")
		}
		checkContiguous(t, lines, flushed)

		if err := child.cmd.Process.Kill(); err != nil {
			t.Fatalf("SIGKILL child %d: %v", child.pid, err)
		}
		_ = child.cmd.Wait()

		lines, torn = readLogLines(t, dir)
		if torn {
			t.Fatalf("file ended mid-line even though the kill landed after Flush")
		}
		checkContiguous(t, lines, flushed)
		if len(lines) != flushed {
			t.Fatalf("after kill got %d lines, want exactly %d", len(lines), flushed)
		}
		t.Logf("SIGKILL pid=%d: %d flushed records survived with complete contiguous lines; %d queued (unflushed) records were lost",
			child.pid, flushed, queued)
	})

	t.Run("kill_under_load_keeps_complete_lines_contiguous", func(t *testing.T) {
		dir := t.TempDir()
		child := startCrashChild(t, dir, "stream")
		child.awaitReady(t, "stream")
		time.Sleep(150 * time.Millisecond)
		if err := child.cmd.Process.Kill(); err != nil {
			t.Fatalf("SIGKILL child %d: %v", child.pid, err)
		}
		_ = child.cmd.Wait()

		lines, torn := readLogLines(t, dir)
		if len(lines) < 10 {
			t.Fatalf("expected sustained writes before the kill, got %d lines", len(lines))
		}
		checkContiguous(t, lines, -1)
		t.Logf("SIGKILL under load pid=%d: %d complete records, each line intact and sequences contiguous; torn tail present=%t",
			child.pid, len(lines), torn)
	})
}
