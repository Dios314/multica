// Package daemonlog owns the daemon's structured log sink inside the process:
// an asynchronous, daily-rotating, bounded-memory file writer plus the slog
// handler that stamps every record with a process instance id and a sequence
// number.
//
// Callers only encode and enqueue; disk writes, rotation, cleanup and failure
// accounting all happen on one writer goroutine, so a slow or read-only disk
// can never block a business path. When the in-memory queue is exhausted the
// writer drops the record but keeps observable loss counters and the sequence
// range of the gap, and emits a rate-limited warning on an independent sink.
// Zero blocking and zero loss cannot both hold under a stalled disk; this
// package guarantees the former and makes every loss of the latter visible.
package daemonlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults for the queue/flush policy. Each entry is capped at a few hundred
// bytes in practice (one structured line); the byte budget covers pathological
// oversized records, and the entry budget is the one that bounds memory in the
// normal case.
const (
	DefaultMaxQueueEntries = 16384
	DefaultMaxQueueBytes   = 16 << 20
	DefaultBatchMaxEntries = 256
	DefaultBatchMaxBytes   = 256 << 10
	DefaultFlushInterval   = 250 * time.Millisecond
	DefaultDrainTimeout    = 5 * time.Second
	DefaultWarnInterval    = 30 * time.Second
	DefaultRetentionDays   = 30

	// FileDateLayout is the calendar-date layout embedded in every log file
	// name. The active file for a local calendar day is also that day's
	// archive once the day ends: nothing is renamed, so any file matching
	// OwnedFilePattern is both the queryable active file while it is today and
	// the queryable daily archive afterwards.
	FileDateLayout = "2006-01-02"
	filePrefix     = "daemon-"
	fileSuffix     = ".log"
)

// OwnedFilePattern matches exactly the files this writer creates and may
// delete. Anything else in the directory - the legacy daemon.log, the
// daemon.err.log crash sink, operator files, compressed archives from the old
// rotator - never matches and is never touched.
var OwnedFilePattern = regexp.MustCompile(`^daemon-(\d{4}-\d{2}-\d{2})\.log$`)

// FileNameForDate returns the owned log file name for a local calendar date.
func FileNameForDate(day time.Time) string {
	return filePrefix + day.Format(FileDateLayout) + fileSuffix
}

// Config configures a Writer. Zero values fall back to the package defaults.
type Config struct {
	// Dir is the directory log files are written to. It must already exist or
	// be creatable; New creates it with 0o755.
	Dir string

	RetentionDays   int
	MaxQueueEntries int
	MaxQueueBytes   int64
	BatchMaxEntries int
	BatchMaxBytes   int64
	FlushInterval   time.Duration
	DrainTimeout    time.Duration
	WarnInterval    time.Duration

	// Location is the calendar timezone used for daily rotation and dates in
	// file names. Nil means time.Local (the deployment's local timezone).
	Location *time.Location

	// Now is the clock used for file dating and retention. Nil means
	// time.Now. Injected by tests.
	Now func() time.Time

	// OpenFile opens a log file for appending. Nil means os.OpenFile with
	// O_CREATE|O_WRONLY|O_APPEND and 0o600 (owner-only; log records carry
	// task correlation and operational detail). Injected by tests to simulate
	// slow, failing or read-only storage.
	OpenFile func(path string) (io.WriteCloser, error)

	// Health receives rate-limited writer fault warnings. It must not be the
	// writer's own output. Nil means os.Stderr as observed at New time.
	Health io.Writer
}

func (c *Config) applyDefaults() {
	if c.RetentionDays <= 0 {
		c.RetentionDays = DefaultRetentionDays
	}
	if c.MaxQueueEntries <= 0 {
		c.MaxQueueEntries = DefaultMaxQueueEntries
	}
	if c.MaxQueueBytes <= 0 {
		c.MaxQueueBytes = DefaultMaxQueueBytes
	}
	if c.BatchMaxEntries <= 0 {
		c.BatchMaxEntries = DefaultBatchMaxEntries
	}
	if c.BatchMaxBytes <= 0 {
		c.BatchMaxBytes = DefaultBatchMaxBytes
	}
	if c.BatchMaxEntries > c.MaxQueueEntries {
		c.BatchMaxEntries = c.MaxQueueEntries
	}
	if c.BatchMaxBytes > c.MaxQueueBytes {
		c.BatchMaxBytes = c.MaxQueueBytes
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = DefaultFlushInterval
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = DefaultDrainTimeout
	}
	if c.WarnInterval <= 0 {
		c.WarnInterval = DefaultWarnInterval
	}
	if c.Location == nil {
		c.Location = time.Local
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.OpenFile == nil {
		c.OpenFile = func(path string) (io.WriteCloser, error) {
			return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		}
	}
	if c.Health == nil {
		c.Health = os.Stderr
	}
}

// Stats is a point-in-time snapshot of the writer's counters. Received counts
// records accepted for writing; Written counts records whose batch write
// reported success; Dropped counts records refused because the queue was full,
// the byte budget was exhausted, or the writer was closing; LostOnWrite counts
// records in batches whose file write failed (a partially written batch is
// counted as fully lost: the writer never retries a batch, so it cannot
// duplicate records, but it also cannot know which prefix reached the file).
// The sequence min/max pairs are the event_seq range of each loss category.
type Stats struct {
	Received  uint64
	Written   uint64
	Dropped   uint64
	WriteFail uint64

	QueueEntries int64
	QueueBytes   int64
	// QueuePeakEntries and QueuePeakBytes are the high-water marks since the
	// writer started. They show how close normal load came to the configured
	// capacity, which a point-in-time depth cannot.
	QueuePeakEntries int64
	QueuePeakBytes   int64

	DroppedSeqMin uint64
	DroppedSeqMax uint64
	LostSeqMin    uint64
	LostSeqMax    uint64

	WriteErrors   uint64
	CleanupErrors uint64
	Removed       uint64

	ActiveDate string
}

type entry struct {
	seq  uint64
	data []byte
}

type seqRangeAcc struct {
	min atomic.Uint64
	max atomic.Uint64
}

func (r *seqRangeAcc) add(seq uint64) {
	for {
		cur := r.min.Load()
		if cur != 0 && cur <= seq {
			break
		}
		if r.min.CompareAndSwap(cur, seq) {
			break
		}
	}
	for {
		cur := r.max.Load()
		if cur >= seq {
			break
		}
		if r.max.CompareAndSwap(cur, seq) {
			break
		}
	}
}

// Writer is the asynchronous daily-rotating file sink. Enqueue is safe for
// concurrent use and never blocks on I/O. Close flushes and stops the writer.
type Writer struct {
	cfg      Config
	loc      *time.Location
	now      func() time.Time
	openFile func(string) (io.WriteCloser, error)
	health   io.Writer

	queue   chan entry
	stop    chan struct{}
	flushCh chan chan struct{}
	done    chan struct{}

	// Health warnings are formatted on the caller and written by a separate
	// goroutine, so a slow or blocked health sink can never stall Enqueue or
	// the writer loop. healthCh holds at most one pending warning; the rate
	// limiter already collapses bursts.
	healthCh   chan string
	healthStop chan struct{}

	closeOnce sync.Once
	mu        sync.Mutex // guards closing; serializes enqueue with Close
	closing   bool

	memEntries  atomic.Int64
	memBytes    atomic.Int64
	peakEntries atomic.Int64
	peakBytes   atomic.Int64

	received  atomic.Uint64
	written   atomic.Uint64
	dropped   atomic.Uint64
	lostWrite atomic.Uint64
	writeFail atomic.Uint64
	writeErrs atomic.Uint64
	cleanErrs atomic.Uint64
	removed   atomic.Uint64

	droppedSeq seqRangeAcc
	lostSeq    seqRangeAcc

	activeDate atomic.Value // string

	// Owned by the writer goroutine.
	file     io.WriteCloser
	fileDate string

	lastWarn atomic.Int64 // unix nanos of last health warning
}

// New creates the log directory if needed, runs the startup compensation pass
// (deleting this logger's own archives older than the retention window, which
// also covers a rotation missed while the daemon was down), and starts the
// writer goroutine.
func New(cfg Config) (*Writer, error) {
	cfg.applyDefaults()
	if cfg.Dir == "" {
		return nil, errors.New("daemonlog: Dir is empty")
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("daemonlog: create log dir: %w", err)
	}
	w := &Writer{
		cfg:        cfg,
		loc:        cfg.Location,
		now:        cfg.Now,
		openFile:   cfg.OpenFile,
		health:     cfg.Health,
		queue:      make(chan entry, cfg.MaxQueueEntries),
		stop:       make(chan struct{}),
		flushCh:    make(chan chan struct{}),
		done:       make(chan struct{}),
		healthCh:   make(chan string, 1),
		healthStop: make(chan struct{}),
	}
	today := w.now().In(w.loc).Format(FileDateLayout)
	w.fileDate = today
	w.activeDate.Store(today)
	w.cleanup(w.now()) // startup compensation for missed cleanup
	go w.run()
	go w.runHealth()
	return w, nil
}

// Enqueue hands one encoded record to the writer. It never blocks on disk; it
// returns false only when the record was dropped (queue full, byte budget
// exhausted, or writer closing), in which case the loss is counted and the
// event sequence is recorded in the gap range.
func (w *Writer) Enqueue(seq uint64, p []byte) bool {
	if len(p) == 0 {
		return true
	}
	w.mu.Lock()
	if w.closing {
		w.mu.Unlock()
		w.recordDrop(seq)
		return false
	}
	if w.memEntries.Load() >= int64(w.cfg.MaxQueueEntries) ||
		w.memBytes.Load()+int64(len(p)) > w.cfg.MaxQueueBytes {
		w.mu.Unlock()
		w.recordDrop(seq)
		return false
	}
	select {
	case w.queue <- entry{seq: seq, data: p}:
		entries := w.memEntries.Add(1)
		bytes := w.memBytes.Add(int64(len(p)))
		bumpPeak(&w.peakEntries, entries)
		bumpPeak(&w.peakBytes, bytes)
		w.received.Add(1)
		w.mu.Unlock()
		return true
	default:
		w.mu.Unlock()
		w.recordDrop(seq)
		return false
	}
}

func bumpPeak(dst *atomic.Int64, v int64) {
	for {
		cur := dst.Load()
		if v <= cur || dst.CompareAndSwap(cur, v) {
			return
		}
	}
}

func (w *Writer) recordDrop(seq uint64) {
	w.dropped.Add(1)
	w.droppedSeq.add(seq)
	w.warn("queue exhausted")
}

// Flush asks the writer goroutine to write everything queued so far and run
// its housekeeping checks (date switch, retention cleanup), then returns.
func (w *Writer) Flush(ctx context.Context) error {
	ack := make(chan struct{})
	select {
	case w.flushCh <- ack:
	case <-w.done:
		return errors.New("daemonlog: writer closed")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops accepting records, drains the queue for at most DrainTimeout,
// writes what it can, and closes the active file. Records still queued when
// the drain deadline passes are counted as lost with their sequence range.
// Close itself also waits only a bounded multiple of DrainTimeout: a file
// write stuck in an uninterruptible syscall cannot delay process shutdown,
// though the writer goroutine then stays stranded until the process exits.
func (w *Writer) Close() error {
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closing = true
		w.mu.Unlock()
		close(w.stop)
		select {
		case <-w.done:
		case <-time.After(w.cfg.DrainTimeout + time.Second):
		}
		close(w.healthStop)
	})
	return nil
}

// Stats returns the current counters.
func (w *Writer) Stats() Stats {
	date, _ := w.activeDate.Load().(string)
	return Stats{
		Received:         w.received.Load(),
		Written:          w.written.Load(),
		Dropped:          w.dropped.Load(),
		WriteFail:        w.lostWrite.Load(),
		QueueEntries:     w.memEntries.Load(),
		QueueBytes:       w.memBytes.Load(),
		QueuePeakEntries: w.peakEntries.Load(),
		QueuePeakBytes:   w.peakBytes.Load(),
		DroppedSeqMin:    w.droppedSeq.min.Load(),
		DroppedSeqMax:    w.droppedSeq.max.Load(),
		LostSeqMin:       w.lostSeq.min.Load(),
		LostSeqMax:       w.lostSeq.max.Load(),
		WriteErrors:      w.writeErrs.Load(),
		CleanupErrors:    w.cleanErrs.Load(),
		Removed:          w.removed.Load(),
		ActiveDate:       date,
	}
}

func (w *Writer) run() {
	defer close(w.done)

	flush := time.NewTimer(w.cfg.FlushInterval)
	defer flush.Stop()
	midnight := time.NewTimer(w.untilNextMidnight())
	defer midnight.Stop()

	var batch []entry
	var batchBytes int64

	resetFlush := func() {
		if !flush.Stop() {
			select {
			case <-flush.C:
			default:
			}
		}
		flush.Reset(w.cfg.FlushInterval)
	}
	writeBatch := func() {
		if len(batch) == 0 {
			w.housekeep()
			return
		}
		w.writeEntries(batch)
		batch = batch[:0]
		batchBytes = 0
		w.housekeep()
	}
	// absorb pulls everything currently queued into the in-flight batch, so a
	// Flush or a midnight tick covers records enqueued before it, not only
	// those the loop happened to consume already.
	absorb := func() {
		for {
			select {
			case e := <-w.queue:
				batch = append(batch, e)
				batchBytes += int64(len(e.data))
				if len(batch) >= w.cfg.BatchMaxEntries || batchBytes >= w.cfg.BatchMaxBytes {
					writeBatch()
				}
			default:
				return
			}
		}
	}

	for {
		select {
		case e := <-w.queue:
			batch = append(batch, e)
			batchBytes += int64(len(e.data))
			if len(batch) >= w.cfg.BatchMaxEntries || batchBytes >= w.cfg.BatchMaxBytes {
				writeBatch()
				resetFlush()
			}
		case <-flush.C:
			writeBatch()
			resetFlush()
		case ack := <-w.flushCh:
			absorb()
			writeBatch()
			resetFlush()
			ack <- struct{}{}
		case <-midnight.C:
			absorb()
			writeBatch()
			midnight.Reset(w.untilNextMidnight())
		case <-w.stop:
			w.drain(&batch, &batchBytes, writeBatch)
			w.closeFile()
			return
		}
	}
}

func (w *Writer) untilNextMidnight() time.Duration {
	now := w.now().In(w.loc)
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, w.loc)
	d := next.Sub(now)
	if d <= 0 {
		// A backward clock jump can make the computed instant non-future;
		// retry shortly rather than spinning.
		return time.Second
	}
	return d
}

// drain writes queued records until the queue is empty or DrainTimeout
// expires. Close has already set closing under the same mutex Enqueue holds,
// so once the queue is observed empty no producer can add to it.
func (w *Writer) drain(batch *[]entry, batchBytes *int64, writeBatch func()) {
	deadline := time.NewTimer(w.cfg.DrainTimeout)
	defer deadline.Stop()
	for {
		select {
		case e := <-w.queue:
			*batch = append(*batch, e)
			*batchBytes += int64(len(e.data))
			if len(*batch) >= w.cfg.BatchMaxEntries || *batchBytes >= w.cfg.BatchMaxBytes {
				writeBatch()
			}
		case <-deadline.C:
			writeBatch()
			for {
				select {
				case e := <-w.queue:
					w.noteWriteLoss(e.seq)
					w.disposeEntry(e)
				default:
					return
				}
			}
		default:
			writeBatch()
			return
		}
	}
}

// housekeep switches the active file date when the local calendar day changed
// and runs retention cleanup. It runs even when no records are flowing (the
// midnight timer and every flush reach it), so rotation and cleanup are not
// coupled to business log volume.
func (w *Writer) housekeep() {
	now := w.now()
	key := now.In(w.loc).Format(FileDateLayout)
	if key == w.fileDate {
		return
	}
	w.closeFile()
	w.fileDate = key
	w.activeDate.Store(key)
	w.cleanup(now)
}

// writeEntries appends one batch in a single sequential write. A failed batch
// is counted as lost in full and never retried, so a failed write can never
// duplicate records; the failure is observable via Stats and a rate-limited
// warning. The file is closed so the next batch reopens it (recovering from a
// transient write error or a rolled-away/read-only path).
func (w *Writer) writeEntries(batch []entry) {
	var buf bytes.Buffer
	for _, e := range batch {
		buf.Write(e.data)
	}
	if err := w.append(buf.Bytes()); err != nil {
		w.writeErrs.Add(1)
		for _, e := range batch {
			w.noteWriteLoss(e.seq)
			w.disposeEntry(e)
		}
		w.warn("write failed")
		w.closeFile()
		return
	}
	w.written.Add(uint64(len(batch)))
	for _, e := range batch {
		w.disposeEntry(e)
	}
}

func (w *Writer) noteWriteLoss(seq uint64) {
	w.lostWrite.Add(1)
	w.lostSeq.add(seq)
}

func (w *Writer) disposeEntry(e entry) {
	w.memEntries.Add(-1)
	w.memBytes.Add(-int64(len(e.data)))
}

func (w *Writer) append(p []byte) error {
	w.housekeep()
	if w.file == nil {
		path := filepath.Join(w.cfg.Dir, filePrefix+w.fileDate+fileSuffix)
		f, err := w.openFile(path)
		if err != nil {
			return err
		}
		w.file = f
	}
	_, err := w.file.Write(p)
	return err
}

func (w *Writer) closeFile() {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

// cleanup deletes only files matching OwnedFilePattern whose latest possible
// event instant is older than the retention window. An archive dated D can
// contain events up to (but not including) local midnight at the start of
// D+1, so its age is measured from D+1 00:00; deletion requires that instant
// plus RetentionDays to be strictly before now. At the exact boundary the
// file is kept: retention can over-retain by up to one cleanup pass, never
// delete early. The active date is never deleted even if the clock jumped far
// enough forward for it to look expired.
func (w *Writer) cleanup(now time.Time) {
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		w.cleanErrs.Add(1)
		return
	}
	for _, de := range entries {
		name := de.Name()
		m := OwnedFilePattern.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		if de.IsDir() || m[1] == w.fileDate {
			continue
		}
		day, err := time.ParseInLocation(FileDateLayout, m[1], w.loc)
		if err != nil {
			continue
		}
		latestPossible := day.AddDate(0, 0, 1)
		if !now.After(latestPossible.AddDate(0, 0, w.cfg.RetentionDays)) {
			continue
		}
		path := filepath.Join(w.cfg.Dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil {
			w.cleanErrs.Add(1)
			continue
		}
		w.removed.Add(1)
	}
}

// warn hands one rate-limited fault line to the independent health sink. The
// line carries only counters and sequence ranges, never record content.
// Formatting happens here but the write is done by runHealth, and the pending
// slot is non-blocking: a blocked health sink can never delay the producer or
// the writer. At most one warning is queued at a time; the rate limiter
// already collapses bursts, so dropping an overlapping one adds no blind spot.
func (w *Writer) warn(kind string) {
	now := time.Now().UnixNano()
	interval := int64(w.cfg.WarnInterval)
	last := w.lastWarn.Load()
	if last != 0 && now-last < interval {
		return
	}
	if !w.lastWarn.CompareAndSwap(last, now) {
		return
	}
	st := w.Stats()
	msg := fmt.Sprintf(
		"%s daemonlog writer fault: %s; dropped=%d dropped_seq=[%d,%d] lost_on_write=%d lost_seq=[%d,%d] write_errors=%d queue_entries=%d queue_bytes=%d queue_peak_entries=%d queue_peak_bytes=%d active_date=%s\n",
		time.Now().Format(time.RFC3339), kind,
		st.Dropped, st.DroppedSeqMin, st.DroppedSeqMax,
		st.WriteFail, st.LostSeqMin, st.LostSeqMax,
		st.WriteErrors, st.QueueEntries, st.QueueBytes, st.QueuePeakEntries, st.QueuePeakBytes, st.ActiveDate)
	select {
	case w.healthCh <- msg:
	default:
	}
}

// runHealth drains health warnings on its own goroutine. A sink that never
// returns strands only this goroutine; Close does not wait for it.
func (w *Writer) runHealth() {
	for {
		select {
		case msg := <-w.healthCh:
			_, _ = io.WriteString(w.health, msg)
		case <-w.healthStop:
			return
		}
	}
}
