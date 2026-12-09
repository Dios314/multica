package daemonlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a mutex-guarded manual clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{t: t} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// memSink is an in-memory implementation of the injectable file opener.
type memSink struct {
	mu         sync.Mutex
	files      map[string]*bytes.Buffer
	gate       chan struct{} // when non-nil, writes block until it is closed
	failWrites int
	openErr    error
	discard    bool // count writes without retaining content
}

func newMemSink() *memSink { return &memSink{files: map[string]*bytes.Buffer{}} }

func (s *memSink) OpenFile(path string) (io.WriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openErr != nil {
		return nil, s.openErr
	}
	name := filepath.Base(path)
	if s.files[name] == nil {
		s.files[name] = &bytes.Buffer{}
	}
	return &memFile{sink: s, name: name}, nil
}

func (s *memSink) Block() {
	s.mu.Lock()
	s.gate = make(chan struct{})
	s.mu.Unlock()
}

func (s *memSink) Release() {
	s.mu.Lock()
	if s.gate != nil {
		close(s.gate)
		s.gate = nil
	}
	s.mu.Unlock()
}

func (s *memSink) SetFailWrites(n int) {
	s.mu.Lock()
	s.failWrites = n
	s.mu.Unlock()
}

func (s *memSink) SetOpenErr(err error) {
	s.mu.Lock()
	s.openErr = err
	s.mu.Unlock()
}

// Discard makes Writes count-only, so a high-volume measurement test does not
// retain every line in memory.
func (s *memSink) Discard() {
	s.mu.Lock()
	s.discard = true
	s.mu.Unlock()
}

func (s *memSink) contents(t *testing.T, name string) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[name] == nil {
		return ""
	}
	return s.files[name].String()
}

type memFile struct {
	sink *memSink
	name string
}

var errInjected = errors.New("injected write failure")

func (f *memFile) Write(p []byte) (int, error) {
	f.sink.mu.Lock()
	gate := f.sink.gate
	f.sink.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.sink.mu.Lock()
	defer f.sink.mu.Unlock()
	if f.sink.failWrites > 0 {
		f.sink.failWrites--
		return 0, errInjected
	}
	if f.sink.discard {
		return len(p), nil
	}
	if f.sink.files[f.name] == nil {
		f.sink.files[f.name] = &bytes.Buffer{}
	}
	return f.sink.files[f.name].Write(p)
}

func (f *memFile) Close() error { return nil }

var tz = time.FixedZone("CST", 8*3600)

func localDate(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, tz)
}

func newTestWriter(t *testing.T, dir string, clock *fakeClock, sink *memSink, health io.Writer, mutate func(*Config)) *Writer {
	t.Helper()
	cfg := Config{
		Dir:      dir,
		Location: tz,
		Now:      clock.Now,
		OpenFile: sink.OpenFile,
		Health:   health,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func flush(t *testing.T, w *Writer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func line(seq uint64) []byte {
	return []byte(fmt.Sprintf("line-event_seq=%d\n", seq))
}

func TestWritesDailyFile(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)

	w.Enqueue(1, line(1))
	w.Enqueue(2, line(2))
	flush(t, w)

	got := sink.contents(t, "daemon-2026-12-08.log")
	if want := "line-event_seq=1\nline-event_seq=2\n"; got != want {
		t.Fatalf("file contents = %q, want %q", got, want)
	}
	st := w.Stats()
	if st.Written != 2 || st.Dropped != 0 || st.ActiveDate != "2026-12-08" {
		t.Fatalf("stats = %+v", st)
	}
}

func TestRotationAtMidnightRoutesNewDay(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(23 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)

	w.Enqueue(1, line(1))
	flush(t, w)

	clock.Add(2 * time.Hour) // 2026-12-09 01:00
	w.Enqueue(2, line(2))
	flush(t, w)

	if got := sink.contents(t, "daemon-2026-12-08.log"); !strings.Contains(got, "event_seq=1") {
		t.Fatalf("day1 file lost its record: %q", got)
	}
	if got := sink.contents(t, "daemon-2026-12-09.log"); !strings.Contains(got, "event_seq=2") {
		t.Fatalf("day2 file missing record: %q", got)
	}
}

// gatedFile blocks the first Write until released, so a record can be
// enqueued before midnight and written after it against a real file.
type gatedFile struct {
	f       *os.File
	gate    <-chan struct{}
	started chan<- struct{}
}

func (g *gatedFile) Write(p []byte) (int, error) {
	select {
	case g.started <- struct{}{}:
	default:
	}
	<-g.gate
	return g.f.Write(p)
}

func (g *gatedFile) Close() error { return g.f.Close() }

// TestDelayedRecordArchivedByWriteDateNeverEarlyDeleted holds a record in the
// queue across local midnight, then releases the disk: the record is written
// into the new day's file. Archiving is by write date, so the retained window
// starts later than the record's creation instant - retention can only keep it
// too long, never delete it early.
func TestDelayedRecordArchivedByWriteDateNeverEarlyDeleted(t *testing.T) {
	dir := t.TempDir()
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()
	open := func(path string) (io.WriteCloser, error) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		return &gatedFile{f: f, gate: gate, started: started}, nil
	}
	clock := newFakeClock(localDate(2026, 12, 8).Add(23*time.Hour + 59*time.Minute + 59*time.Second))
	cfg := Config{
		Dir: dir, Location: tz, Now: clock.Now, OpenFile: open, Health: io.Discard,
		BatchMaxEntries: 1,
	}
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	w.Enqueue(1, line(1))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("writer never attempted the first file write")
	}
	w.Enqueue(2, line(2))      // created 23:59:59, still queued
	clock.Add(2 * time.Second) // now 2026-12-09 00:00:01
	release()
	flush(t, w)

	day8, err := os.ReadFile(filepath.Join(dir, "daemon-2026-12-08.log"))
	if err != nil || !strings.Contains(string(day8), "event_seq=1") || strings.Contains(string(day8), "event_seq=2") {
		t.Fatalf("day-8 file = %q, err = %v; want only seq 1", day8, err)
	}
	day9, err := os.ReadFile(filepath.Join(dir, "daemon-2026-12-09.log"))
	if err != nil || !strings.Contains(string(day9), "event_seq=2") {
		t.Fatalf("delayed record not written to its write-date file: day9=%q err=%v", day9, err)
	}

	// At 2027-01-08 12:00 the day-8 window has expired (2026-12-09 00:00 +
	// 30d = 2027-01-08 00:00), but the day-9 file holding the delayed record
	// is still inside its write-date window.
	clock.Set(localDate(2027, 1, 8).Add(12 * time.Hour))
	flush(t, w) // date change triggers cleanup
	if _, err := os.Stat(filepath.Join(dir, "daemon-2026-12-08.log")); !os.IsNotExist(err) {
		t.Fatalf("day-8 archive not cleaned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "daemon-2026-12-09.log")); err != nil {
		t.Fatalf("delayed record's write-date archive was deleted early: %v", err)
	}

	// Once the write-date window itself expires it is deleted as usual.
	clock.Set(localDate(2027, 1, 9).Add(time.Millisecond))
	flush(t, w)
	if _, err := os.Stat(filepath.Join(dir, "daemon-2026-12-09.log")); !os.IsNotExist(err) {
		t.Fatalf("day-9 archive not cleaned after its window: %v", err)
	}
}

func TestNoLogMidnightStillRotatesAndCleans(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "daemon-2026-10-01.log")
	if err := os.WriteFile(old, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock(localDate(2026, 12, 9).Add(10 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)

	// Day change with no records at all: housekeeping still runs.
	clock.Add(24 * time.Hour)
	flush(t, w)

	if st := w.Stats(); st.ActiveDate != "2026-12-10" {
		t.Fatalf("active date = %q, want 2026-12-10", st.ActiveDate)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired archive not removed on no-log midnight: %v", err)
	}
}

// TestIdleMidnightTimerRotatesWithoutRecords drives the real midnight timer
// rather than a Flush: the clock reaches local midnight a few hundred
// milliseconds into the test, no record is ever enqueued, and the writer must
// still switch to the new day's file on its own.
func TestIdleMidnightTimerRotatesWithoutRecords(t *testing.T) {
	loc := tz
	now := time.Now().In(loc)
	midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, loc)
	base := midnight.Add(-250 * time.Millisecond)
	started := time.Now()
	clock := func() time.Time { return base.Add(time.Since(started)) }
	sink := newMemSink()
	w, err := New(Config{
		Dir: t.TempDir(), Location: loc, Now: clock,
		OpenFile: sink.OpenFile, Health: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	want := midnight.Format(FileDateLayout)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := w.Stats().ActiveDate; got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle midnight never rotated: active_date = %q, want %q", w.Stats().ActiveDate, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStartupCompensationCleansExpiredArchives(t *testing.T) {
	dir := t.TempDir()
	// now = 2026-12-09 00:00 local.
	now := localDate(2026, 12, 9)
	for _, name := range []string{
		"daemon-2026-11-07.log", // latest event < 2026-11-08 00:00; +30d = 2026-12-08 00:00 < now -> delete
		"daemon-2026-11-08.log", // latest event < 2026-11-09 00:00; +30d = 2026-12-09 00:00 == now -> keep (conservative boundary)
		"daemon.log",            // legacy, not owned
		"daemon.err.log",        // crash sink, not owned
		"other-2020-01-01.log",  // not owned
		"daemon-2020-01-01.log.gz",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	clock := newFakeClock(now)
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)

	if _, err := os.Stat(filepath.Join(dir, "daemon-2026-11-07.log")); !os.IsNotExist(err) {
		t.Fatalf("archive older than the conservative boundary was not deleted: %v", err)
	}
	for _, name := range []string{
		"daemon-2026-11-08.log", "daemon.log", "daemon.err.log",
		"other-2020-01-01.log", "daemon-2020-01-01.log.gz",
	} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s must be kept: %v", name, err)
		}
	}
	if st := w.Stats(); st.Removed != 1 || st.CleanupErrors != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestRetentionBoundary(t *testing.T) {
	base := localDate(2026, 12, 9)
	cases := []struct {
		name string
		now  time.Time
		day  string
		keep bool
	}{
		{"exactly_30d_kept", base, "2026-11-08", true}, // boundary equality
		{"just_over_30d_deleted", base.Add(time.Millisecond), "2026-11-08", false},
		{"29d_kept", base.Add(-24 * time.Hour), "2026-11-08", true},
		{"30d_kept", base.Add(-time.Millisecond), "2026-11-08", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "daemon-"+tc.day+".log")
			if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			clock := newFakeClock(tc.now)
			sink := newMemSink()
			_ = newTestWriter(t, dir, clock, sink, io.Discard, nil)
			_, err := os.Stat(path)
			if tc.keep && err != nil {
				t.Fatalf("expected keep, stat err = %v", err)
			}
			if !tc.keep && !os.IsNotExist(err) {
				t.Fatalf("expected delete, err = %v", err)
			}
		})
	}
}

func TestForwardAndBackwardClockJumps(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 10).Add(9 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)

	w.Enqueue(1, line(1))
	flush(t, w)
	// Forward jump of two days: day 12 is active; day 10/11 remain.
	clock.Add(48 * time.Hour)
	w.Enqueue(2, line(2))
	flush(t, w)
	// Backward jump to day 11: appends to day 11's file, deletes nothing.
	clock.Set(localDate(2026, 12, 11).Add(3 * time.Hour))
	w.Enqueue(3, line(3))
	flush(t, w)

	for name, want := range map[string]string{
		"daemon-2026-12-10.log": "event_seq=1",
		"daemon-2026-12-12.log": "event_seq=2",
		"daemon-2026-12-11.log": "event_seq=3",
	} {
		if got := sink.contents(t, name); !strings.Contains(got, want) {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	if st := w.Stats(); st.ActiveDate != "2026-12-11" {
		t.Fatalf("active date = %q", st.ActiveDate)
	}
}

func TestQueueExhaustionDropsWithSeqRangeAndRecovers(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	var health bytes.Buffer
	var healthMu sync.Mutex
	healthWriter := writerFunc(func(p []byte) (int, error) {
		healthMu.Lock()
		defer healthMu.Unlock()
		return health.Write(p)
	})
	w := newTestWriter(t, dir, clock, sink, healthWriter, func(c *Config) {
		c.MaxQueueEntries = 8
		c.BatchMaxEntries = 8
		c.WarnInterval = time.Millisecond
	})

	sink.Block() // writer blocks on the first batch, filling the queue
	w.Enqueue(1, line(1))
	// Give the writer goroutine a moment to pick up entry 1 and block.
	waitFor(t, func() bool { return sinkHasOpenBlockedWrite(sink) })
	for seq := uint64(2); seq <= 20; seq++ {
		w.Enqueue(seq, line(seq))
	}
	st := w.Stats()
	if st.Dropped != 12 {
		t.Fatalf("dropped = %d, want 12 (stats %+v)", st.Dropped, st)
	}
	if st.DroppedSeqMin != 9 || st.DroppedSeqMax != 20 {
		t.Fatalf("dropped seq range = [%d,%d], want [9,20]", st.DroppedSeqMin, st.DroppedSeqMax)
	}

	sink.Release()
	flush(t, w)
	if st := w.Stats(); st.Written != 8 || st.Dropped != 12 {
		t.Fatalf("after flush stats = %+v", st)
	}
	content := sink.contents(t, "daemon-2026-12-08.log")
	for seq := 1; seq <= 8; seq++ {
		if !strings.Contains(content, fmt.Sprintf("event_seq=%d", seq)) {
			t.Fatalf("accepted record %d missing from file", seq)
		}
	}
	warned := waitForHealth(t, &healthMu, &health, "queue exhausted")
	if !strings.Contains(warned, "dropped_seq=[9,") ||
		!strings.Contains(warned, "queue_entries=") || !strings.Contains(warned, "active_date=2026-12-08") {
		t.Fatalf("warning = %q", warned)
	}
	if strings.Contains(warned, "event_seq=") || strings.Contains(warned, "line-event") {
		t.Fatalf("warning leaked record content: %q", warned)
	}

	// Recovery: once drained, new records are written again.
	w.Enqueue(21, line(21))
	flush(t, w)
	if st := w.Stats(); st.Written != 9 {
		t.Fatalf("post-recovery stats = %+v", st)
	}
}

func sinkHasOpenBlockedWrite(s *memSink) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gate != nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not reached")
}

// waitForHealth polls the shared buffer until substr appears; health warnings
// are written by a dedicated goroutine, so a synchronous read would race it.
func waitForHealth(t *testing.T, mu *sync.Mutex, buf *bytes.Buffer, substr string) string {
	t.Helper()
	var got string
	waitFor(t, func() bool {
		mu.Lock()
		got = buf.String()
		mu.Unlock()
		return strings.Contains(got, substr)
	})
	return got
}

func TestWriteFailureCountsLossAndRecovers(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	var health bytes.Buffer
	var healthMu sync.Mutex
	healthWriter := writerFunc(func(p []byte) (int, error) {
		healthMu.Lock()
		defer healthMu.Unlock()
		return health.Write(p)
	})
	w := newTestWriter(t, dir, clock, sink, healthWriter, func(c *Config) {
		c.WarnInterval = time.Millisecond
	})

	sink.SetFailWrites(1)
	w.Enqueue(1, line(1))
	w.Enqueue(2, line(2))
	flush(t, w)
	st := w.Stats()
	if st.WriteFail != 2 || st.WriteErrors != 1 || st.Written != 0 {
		t.Fatalf("stats after failed write = %+v", st)
	}
	if st.LostSeqMin != 1 || st.LostSeqMax != 2 {
		t.Fatalf("lost seq range = [%d,%d]", st.LostSeqMin, st.LostSeqMax)
	}
	warned := waitForHealth(t, &healthMu, &health, "write failed")
	if !strings.Contains(warned, "lost_on_write=2") {
		t.Fatalf("warning = %q", warned)
	}

	w.Enqueue(3, line(3))
	flush(t, w)
	if st := w.Stats(); st.Written != 1 || st.WriteFail != 2 {
		t.Fatalf("stats after recovery = %+v", st)
	}
	if got := sink.contents(t, "daemon-2026-12-08.log"); !strings.Contains(got, "event_seq=3") {
		t.Fatalf("recovered write missing: %q", got)
	}
}

// TestBlockedHealthSinkDoesNotBackpressureEnqueue pins the isolation guarantee:
// warnings travel to the health sink on their own goroutine, so a health sink
// stuck in Write must not delay Enqueue rejections or the writer's disk path.
func TestBlockedHealthSinkDoesNotBackpressureEnqueue(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	releaseHealth := make(chan struct{})
	healthBlocked := make(chan struct{}, 1)
	healthWriter := writerFunc(func(p []byte) (int, error) {
		select {
		case healthBlocked <- struct{}{}:
		default:
		}
		<-releaseHealth
		return len(p), nil
	})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHealth) }) }
	defer release()

	w := newTestWriter(t, dir, clock, sink, healthWriter, func(c *Config) {
		c.MaxQueueEntries = 4
		c.BatchMaxEntries = 4
		c.WarnInterval = time.Millisecond
	})

	sink.Block() // writer takes seq 1 and blocks in the disk write
	w.Enqueue(1, line(1))
	waitFor(t, func() bool { return sinkHasOpenBlockedWrite(sink) })
	for seq := uint64(2); seq <= 4; seq++ {
		w.Enqueue(seq, line(seq)) // accepted, queue now full
	}
	for seq := uint64(5); seq <= 100; seq++ {
		w.Enqueue(seq, line(seq)) // rejected; first rejection emits a warning
	}

	select {
	case <-healthBlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("health warning never reached the sink")
	}

	// The health sink is now stuck inside Write. Rejections must still return.
	enqueueDone := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		for seq := uint64(1000); seq < 11000; seq++ {
			w.Enqueue(seq, line(seq))
		}
		enqueueDone <- time.Since(start)
	}()
	select {
	case d := <-enqueueDone:
		if d > 2*time.Second {
			t.Fatalf("10000 rejections took %s while the health sink was blocked", d)
		}
		t.Logf("10000 rejections in %s with a blocked health sink", d)
	case <-time.After(5 * time.Second):
		t.Fatal("Enqueue blocked behind a blocked health sink")
	}

	// The writer goroutine must also keep making progress: release the disk
	// and verify the accepted records land while health is still stuck.
	sink.Release()
	flush(t, w)
	st := w.Stats()
	if st.Received != 4 || st.Dropped != 10096 || st.Written != 4 {
		t.Fatalf("stats = %+v, want received=4 dropped=10096 written=4", st)
	}
	if st.QueuePeakEntries != 4 {
		t.Fatalf("queue peak entries = %d, want 4", st.QueuePeakEntries)
	}
	content := sink.contents(t, "daemon-2026-12-08.log")
	for seq := 1; seq <= 4; seq++ {
		if !strings.Contains(content, fmt.Sprintf("event_seq=%d", seq)) {
			t.Fatalf("accepted record %d missing from file", seq)
		}
	}

	release()
	w.Close()
}

func TestOpenFailureIsObservableAndRecovers(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)

	sink.SetOpenErr(errors.New("read-only filesystem"))
	w.Enqueue(1, line(1))
	flush(t, w)
	if st := w.Stats(); st.WriteErrors != 1 || st.WriteFail != 1 {
		t.Fatalf("stats = %+v", st)
	}
	sink.SetOpenErr(nil)
	w.Enqueue(2, line(2))
	flush(t, w)
	if st := w.Stats(); st.Written != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestCloseDrainsEverything(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	cfg := Config{Dir: dir, Location: tz, Now: clock.Now, OpenFile: sink.OpenFile, Health: io.Discard}
	w, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 500; seq++ {
		if !w.Enqueue(seq, line(seq)) {
			t.Fatalf("enqueue %d rejected", seq)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got := sink.contents(t, "daemon-2026-12-08.log")
	if n := strings.Count(got, "event_seq="); n != 500 {
		t.Fatalf("drained %d records, want 500", n)
	}
	if st := w.Stats(); st.Written != 500 || st.Dropped != 0 || st.WriteFail != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestCloseIsBoundedWhenWriteStalls(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	cfg := Config{
		Dir: dir, Location: tz, Now: clock.Now, OpenFile: sink.OpenFile,
		Health: io.Discard, DrainTimeout: 50 * time.Millisecond,
	}
	w, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sink.Block()
	w.Enqueue(1, line(1))
	waitFor(t, func() bool { return sinkHasOpenBlockedWrite(sink) })
	start := time.Now()
	_ = w.Close()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Close took %v with a stalled write", elapsed)
	}
	sink.Release()
}

func TestEnqueueAfterCloseIsCounted(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	cfg := Config{Dir: dir, Location: tz, Now: clock.Now, OpenFile: sink.OpenFile, Health: io.Discard}
	w, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if w.Enqueue(7, line(7)) {
		t.Fatal("enqueue after close must be refused")
	}
	if st := w.Stats(); st.Dropped != 1 || st.DroppedSeqMax != 7 {
		t.Fatalf("stats = %+v", st)
	}
}

// TestEnqueueCloseContentionIsBounded races Close against concurrent producers,
// half calling Enqueue directly and half going through the slog handler, and
// measures every individual call. Enqueue holds its mutex only for the
// accept/drop decision and a non-blocking channel send, so no producer may be
// trapped behind Close's drain; the test reports p50/p90/p99/max rather than a
// batch average.
func TestEnqueueCloseContentionIsBounded(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	sink.Discard()
	cfg := Config{
		Dir: dir, Location: tz, Now: clock.Now, OpenFile: sink.OpenFile,
		Health: io.Discard, MaxQueueEntries: 4096, BatchMaxEntries: 512,
		DrainTimeout: 200 * time.Millisecond,
	}
	w, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(NewHandler(w, "iid-contend", slog.LevelInfo))

	const producers = 4
	const perProducer = 50000
	var calls atomic.Int64
	samples := make([][]time.Duration, producers)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for g := 0; g < producers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			durs := make([]time.Duration, 0, perProducer)
			payload := []byte("contention-event fixed payload\n")
			<-start
			for i := 0; i < perProducer; i++ {
				begin := time.Now()
				if g%2 == 0 {
					w.Enqueue(uint64(g)<<32|uint64(i+1), payload)
				} else {
					logger.Info("contention record", "g", g, "i", i)
				}
				durs = append(durs, time.Since(begin))
				calls.Add(1)
			}
			samples[g] = durs
		}(g)
	}

	close(start)
	closeDone := make(chan time.Duration, 1)
	go func() {
		// Close lands mid-run rather than after the producers finish.
		for calls.Load() < 10000 {
			time.Sleep(100 * time.Microsecond)
		}
		begin := time.Now()
		_ = w.Close()
		closeDone <- time.Since(begin)
	}()

	wg.Wait()
	closeElapsed := <-closeDone

	all := make([]time.Duration, 0, producers*perProducer)
	for _, s := range samples {
		all = append(all, s...)
	}
	p50, p90, p99, max, mean := latencyStats(all)
	st := w.Stats()
	t.Logf("Enqueue/handler under concurrent Close: n=%d p50=%.0fns p90=%.0fns p99=%.0fns max=%.0fns mean=%.1fns close=%s received=%d dropped=%d written=%d write_fail=%d",
		len(all), p50, p90, p99, max, mean, closeElapsed, st.Received, st.Dropped, st.Written, st.WriteFail)

	if total := uint64(producers * perProducer); st.Received+st.Dropped != total {
		t.Fatalf("received+dropped = %d, want %d (stats %+v)", st.Received+st.Dropped, total, st)
	}
	if st.Dropped == 0 || st.Received == 0 {
		t.Fatalf("Close did not race the producers (stats %+v)", st)
	}
	if max > float64(2*time.Second.Nanoseconds()) {
		t.Fatalf("max single call took %.3fms behind Close", max/1e6)
	}
	if closeElapsed > 3*time.Second {
		t.Fatalf("Close took %s", closeElapsed)
	}
}

func TestHandlerStampsInstanceAndSequenceAcrossConcurrency(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, func(c *Config) {
		c.MaxQueueEntries = 8192
		c.BatchMaxEntries = 512
	})
	logger := slog.New(NewHandler(w, "11111111-2222-3333-4444-555555555555", slog.LevelDebug))

	const goroutines = 8
	const perG = 500
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				logger.Info("concurrent record", "g", g, "i", i)
			}
		}(g)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	content := sink.contents(t, "daemon-2026-12-08.log")
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if len(lines) != goroutines*perG {
		t.Fatalf("got %d lines, want %d", len(lines), goroutines*perG)
	}
	seqRe := regexp.MustCompile(`event_seq=(\d+)`)
	prev := uint64(0)
	for i, l := range lines {
		m := seqRe.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("line %d has no event_seq: %q", i, l)
		}
		seq, _ := strconv.ParseUint(m[1], 10, 64)
		if seq != prev+1 {
			t.Fatalf("line %d seq %d not contiguous after %d (corruption or reordering)", i, seq, prev)
		}
		prev = seq
		if !strings.Contains(l, "instance_id=11111111-2222-3333-4444-555555555555") {
			t.Fatalf("line %d missing instance_id: %q", i, l)
		}
		if !strings.HasPrefix(l, "2026-") && !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}[+-]\d{2}:\d{2}`).MatchString(l) {
			t.Fatalf("line %d lacks full date+offset timestamp: %q", i, l)
		}
	}
	if st := w.Stats(); st.Received != goroutines*perG || st.Written != goroutines*perG || st.Dropped != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestHandlerWithAttrsAndLevel(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)
	logger := slog.New(NewHandler(w, "iid", slog.LevelInfo)).With("component", "daemon").WithGroup("grp")

	logger.Debug("dropped by level")
	logger.Info("kept", "claim_seq", 3)
	flush(t, w)
	content := sink.contents(t, "daemon-2026-12-08.log")
	if strings.Contains(content, "dropped by level") {
		t.Fatalf("debug line leaked: %q", content)
	}
	if !strings.Contains(content, "kept") || !strings.Contains(content, "component=daemon") ||
		!strings.Contains(content, "claim_seq=3") || !strings.Contains(content, "event_seq=1") {
		t.Fatalf("content = %q", content)
	}
}

// TestTimelineReconstructionFromLogsAlone replays the stall-diagnosis chain as
// logging calls with the field names the instrumented daemon emits, and checks
// that a reader with only the file can order the chain and tell local evidence
// from server-acknowledged evidence.
func TestTimelineReconstructionFromLogsAlone(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	w := newTestWriter(t, dir, clock, sink, io.Discard, nil)
	logger := slog.New(NewHandler(w, "iid-1", slog.LevelDebug)).With("component", "daemon")

	logger.Info("task wakeup received", "wakeup_seq", 1, "runtime_id", "rt-1", "task_id", "task-1", "delivered", true, "coalesced", false)
	logger.Info("claim cycle start", "claim_seq", 1, "runtime_count", 1, "slots", 2, "force_recheck_runtimes", []string{"rt-1"})
	logger.Info("claim cycle result", "claim_seq", 1, "task_count", 0, "empty_claim", true, "transport", "ws", "claim_poll_hint_supported", true, "duration_ms", 41)
	logger.Warn("claim cycle failed", "claim_seq", 2, "error_class", "server_error", "http_status", 503, "duration_ms", 17, "retry_in_ms", 10000)
	logger.Info("claim cycle start", "claim_seq", 3, "runtime_count", 1, "slots", 2, "force_recheck_runtimes", []string{"rt-1"})
	logger.Info("claim cycle result", "claim_seq", 3, "task_count", 1, "empty_claim", false, "transport", "http", "duration_ms", 55)
	logger.Info("task dispatched", "task", "task-1", "target", "issue-1", "claim_seq", 3, "task_seq", 1, "slot", 0)
	logger.Info("task disposition", "execution_status", "cleanup_unconfirmed", "process_disposition", "reclamation_unconfirmed", "cleanup_unconfirmed_sticky", true)
	logger.Info("terminal report attempt", "task", "task-1", "kind", "fail", "attempt_seq", 1, "source", "primary", "persisted", true)
	logger.Warn("terminal report result", "task", "task-1", "kind", "fail", "attempt_seq", 1, "source", "primary", "result", "failed", "error_class", "server_error", "http_status", 503, "outbox", "pending_replay")
	logger.Info("terminal report attempt", "task", "task-1", "kind", "fail", "attempt_seq", 2, "source", "replay", "persisted", true)
	logger.Info("terminal report result", "task", "task-1", "kind", "fail", "attempt_seq", 2, "source", "replay", "result", "acknowledged", "outbox", "removed")
	flush(t, w)

	content := sink.contents(t, "daemon-2026-12-08.log")
	order := []string{
		"task wakeup received", "claim cycle failed", "task dispatched",
		"task disposition", "terminal report attempt", "source=replay",
		"outbox=removed",
	}
	last := -1
	for _, marker := range order {
		idx := strings.Index(content, marker)
		if idx < 0 {
			t.Fatalf("missing %q in log", marker)
		}
		if idx <= last {
			t.Fatalf("%q out of order", marker)
		}
		last = idx
	}
	for _, field := range []string{
		"event_seq=1", "instance_id=iid-1",
		"wakeup_seq=1", "claim_seq=1", "claim_seq=2", "claim_seq=3", "task_seq=1",
		"empty_claim=true", "error_class=server_error", "http_status=503",
		"process_disposition=reclamation_unconfirmed",
		"source=replay", "result=acknowledged", "outbox=removed",
	} {
		if !strings.Contains(content, field) {
			t.Fatalf("missing field %q", field)
		}
	}
}

func BenchmarkHandlerHandle(b *testing.B) {
	dir := b.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	cfg := Config{Dir: dir, Location: tz, Now: clock.Now, OpenFile: sink.OpenFile, Health: io.Discard}
	w, err := New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()
	logger := slog.New(NewHandler(w, "bench", slog.LevelDebug))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		logger.Info("bench record", "task_id", "t", "claim_seq", i)
	}
	b.StopTimer()
	flushBench(b, w)
}

func flushBench(b *testing.B, w *Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.Flush(ctx); err != nil {
		b.Fatal(err)
	}
}

// latencyStats renders true per-call samples: one timing per Enqueue/Info
// call, never a batch total divided by its size.
func latencyStats(samples []time.Duration) (p50, p90, p99, max, mean float64) {
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	at := func(pct int) float64 {
		idx := len(samples) * pct / 100
		if idx >= len(samples) {
			idx = len(samples) - 1
		}
		return float64(samples[idx].Nanoseconds())
	}
	var sum time.Duration
	for _, s := range samples {
		sum += s
	}
	return at(50), at(90), at(99), float64(samples[len(samples)-1].Nanoseconds()),
		float64(sum.Nanoseconds()) / float64(len(samples))
}

// TestLoggingLatencyPercentiles is a measurement harness, not a pass/fail
// threshold: it reports individual-call enqueue and encode+enqueue latency,
// the queue high-water mark, and the full-queue rejection path separately.
// Batch averages would hide tail latency, so every sample times exactly one
// call.
func TestLoggingLatencyPercentiles(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	sink.Discard()
	w := newTestWriter(t, dir, clock, sink, io.Discard, func(c *Config) {
		c.MaxQueueEntries = 1 << 24
		c.MaxQueueBytes = 1 << 31
		c.BatchMaxEntries = 4096
		c.BatchMaxBytes = 1 << 20
	})
	payload := line(1)
	const enqueueCalls = 200000
	enqueue := make([]time.Duration, 0, enqueueCalls)
	for i := 0; i < enqueueCalls; i++ {
		start := time.Now()
		if !w.Enqueue(uint64(i+1), payload) {
			t.Fatalf("enqueue %d was dropped with an oversized queue", i)
		}
		enqueue = append(enqueue, time.Since(start))
	}
	logger := slog.New(NewHandler(w, "bench", slog.LevelInfo))
	const handleCalls = 50000
	handle := make([]time.Duration, 0, handleCalls)
	for i := 0; i < handleCalls; i++ {
		start := time.Now()
		logger.Info("claim cycle result", "claim_seq", i, "task_count", 1, "empty_claim", false,
			"transport", "ws", "duration_ms", 3, "claim_poll_hint_supported", true)
		handle = append(handle, time.Since(start))
	}
	flush(t, w)
	st := w.Stats()
	if st.Received != uint64(enqueueCalls+handleCalls) || st.Dropped != 0 || st.Written != st.Received {
		t.Fatalf("stats = %+v, want %d received, 0 dropped, all written", st, enqueueCalls+handleCalls)
	}
	ep50, ep90, ep99, emax, emean := latencyStats(enqueue)
	hp50, hp90, hp99, hmax, hmean := latencyStats(handle)
	t.Logf("enqueue per-call latency: n=%d p50=%.0fns p90=%.0fns p99=%.0fns max=%.0fns mean=%.1fns",
		enqueueCalls, ep50, ep90, ep99, emax, emean)
	t.Logf("handler encode+enqueue per-call latency: n=%d p50=%.0fns p90=%.0fns p99=%.0fns max=%.0fns mean=%.1fns",
		handleCalls, hp50, hp90, hp99, hmax, hmean)
	t.Logf("writer counters: received=%d written=%d dropped=%d write_fail=%d queue_peak_entries=%d queue_peak_bytes=%d",
		st.Received, st.Written, st.Dropped, st.WriteFail, st.QueuePeakEntries, st.QueuePeakBytes)

	// Rejection path, measured on its own writer so its latency is not mixed
	// with the accepted path. The writer is parked in a blocked file write and
	// the queue holds one record; every timed call must be refused.
	rejDir := t.TempDir()
	rejClock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	rejSink := newMemSink()
	rejSink.Block()
	rej := newTestWriter(t, rejDir, rejClock, rejSink, io.Discard, func(c *Config) {
		// The writer holds one entry in flight while blocked in Write; the
		// entry budget counts it until the write returns, so capacity 2 lets
		// one more wait in the channel before rejections begin.
		c.MaxQueueEntries = 2
		c.MaxQueueBytes = 1 << 20
		c.BatchMaxEntries = 1
		c.WarnInterval = time.Hour
	})
	if !rej.Enqueue(1, payload) {
		t.Fatal("first enqueue was refused")
	}
	waitFor(t, func() bool { return sinkHasOpenBlockedWrite(rejSink) })
	if !rej.Enqueue(2, payload) {
		t.Fatal("second enqueue was refused before the queue was full")
	}
	const rejectionCalls = 100000
	rejected := make([]time.Duration, 0, rejectionCalls)
	for i := 0; i < rejectionCalls; i++ {
		start := time.Now()
		ok := rej.Enqueue(uint64(3+i), payload)
		rejected = append(rejected, time.Since(start))
		if ok {
			t.Fatalf("enqueue %d was accepted into a full queue", i)
		}
	}
	rst := rej.Stats()
	if rst.Received != 2 || rst.Dropped != rejectionCalls {
		t.Fatalf("rejection stats = %+v, want received=2 dropped=%d", rst, rejectionCalls)
	}
	rp50, rp90, rp99, rmax, rmean := latencyStats(rejected)
	t.Logf("full-queue rejection latency: n=%d p50=%.0fns p90=%.0fns p99=%.0fns max=%.0fns mean=%.1fns received=%d dropped=%d queue_peak_entries=%d queue_peak_bytes=%d",
		rejectionCalls, rp50, rp90, rp99, rmax, rmean, rst.Received, rst.Dropped, rst.QueuePeakEntries, rst.QueuePeakBytes)
	rejSink.Release()
	flush(t, rej)
}

func BenchmarkEnqueue(b *testing.B) {
	dir := b.TempDir()
	clock := newFakeClock(localDate(2026, 12, 8).Add(10 * time.Hour))
	sink := newMemSink()
	cfg := Config{Dir: dir, Location: tz, Now: clock.Now, OpenFile: sink.OpenFile, Health: io.Discard}
	w, err := New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()
	p := line(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Enqueue(uint64(i+1), p)
	}
	b.StopTimer()
	flushBench(b, w)
}
