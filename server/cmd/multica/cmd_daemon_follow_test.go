package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type followBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *followBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *followBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func waitForFollowOutput(t *testing.T, buf *followBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("followed output never contained %q; got %q", want, buf.String())
}

func TestNewerDatedDaemonLogOnlyMovesForward(t *testing.T) {
	dir := t.TempDir()
	day := func(d string) string { return filepath.Join(dir, "daemon-"+d+".log") }
	for _, name := range []string{"daemon-2026-12-08.log", "daemon-2026-12-09.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := newerDatedDaemonLog(day("2026-12-09")), day("2026-12-09"); got != want {
		t.Fatalf("newerDatedDaemonLog = %q, want current %q", got, want)
	}
	if err := os.WriteFile(day("2026-12-10"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := newerDatedDaemonLog(day("2026-12-09")), day("2026-12-10"); got != want {
		t.Fatalf("newerDatedDaemonLog = %q, want next day %q", got, want)
	}
	// A legacy pre-upgrade file is replaced by the dated sink as soon as one
	// exists.
	if got, want := newerDatedDaemonLog(filepath.Join(dir, "daemon.log")), day("2026-12-10"); got != want {
		t.Fatalf("legacy current = %q, want newest dated %q", got, want)
	}
	// A directory with no dated files keeps the current target.
	other := t.TempDir()
	current := filepath.Join(other, "daemon.log")
	if got := newerDatedDaemonLog(current); got != current {
		t.Fatalf("newerDatedDaemonLog = %q, want unchanged %q", got, current)
	}
}

func TestDaemonLogFollowSwitchesToNextDatedFile(t *testing.T) {
	dir := t.TempDir()
	day1 := filepath.Join(dir, "daemon-2026-12-09.log")
	if err := os.WriteFile(day1, []byte("day-one\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out followBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- tailAndFollow(ctx, day1, 50, true, &out, 50*time.Millisecond) }()

	waitForFollowOutput(t, &out, "day-one\n")

	// Appends during the same day keep streaming.
	f, err := os.OpenFile(day1, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("day-one-late\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	waitForFollowOutput(t, &out, "day-one-late\n")

	// Midnight: the old file still receives its last appends in the same poll
	// window that creates the next dated file. The follower must print that
	// tail before it switches, so the line stays visible exactly once and in
	// day order regardless of whether a poll ran between the two writes.
	f, err = os.OpenFile(day1, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("day-one-final\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	day2 := filepath.Join(dir, "daemon-2026-12-10.log")
	if err := os.WriteFile(day2, []byte("day-two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForFollowOutput(t, &out, "day-two\n")
	got := out.String()
	finalAt, dayTwoAt := strings.Index(got, "day-one-final\n"), strings.Index(got, "day-two\n")
	if finalAt < 0 {
		t.Fatalf("follower lost the previous day's final append; got %q", got)
	}
	if finalAt > dayTwoAt {
		t.Fatalf("previous day's final append printed after the new day; got %q", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow returned %v, want nil on cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follow did not stop after cancellation")
	}
}

func TestTailAndFollowWithoutFollowReturnsAfterTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon-2026-12-09.log")
	var body strings.Builder
	for i := 0; i < 10; i++ {
		body.WriteString("line-" + string(rune('0'+i)) + "\n")
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var out followBuffer
	if err := tailAndFollow(context.Background(), path, 2, false, &out, time.Second); err != nil {
		t.Fatalf("tailAndFollow: %v", err)
	}
	if got, want := out.String(), "line-8\nline-9\n"; got != want {
		t.Fatalf("tail output = %q, want %q", got, want)
	}
}
