package daemonlog

import (
	"bytes"
	"context"
	"log/slog"
	"sync"

	"github.com/google/uuid"
	"github.com/lmittmann/tint"
)

// LogTimeFormat is the timestamp layout of every daemon log line: full local
// date, millisecond precision, and numeric UTC offset, so a line can be
// attributed to a calendar day and timezone without consulting the file name.
const LogTimeFormat = "2006-01-02T15:04:05.000Z07:00"

// NewInstanceID returns the per-process UUID written on every record as
// instance_id, distinguishing runs across restarts.
func NewInstanceID() string { return uuid.NewString() }

// Handler is an slog.Handler that encodes one complete record at a time,
// stamps it with instance_id and event_seq, and hands it to the Writer.
// Records are serialized through a shared mutex, so lines from concurrent
// goroutines are never interleaved and the on-disk order matches event_seq.
type Handler struct {
	inner slog.Handler
	core  *handlerCore
}

type handlerCore struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	writer     *Writer
	instanceID string
	seq        uint64
}

// NewHandler builds the handler around a no-color tint encoder writing the
// full date/timezone timestamp.
func NewHandler(w *Writer, instanceID string, level slog.Level) *Handler {
	core := &handlerCore{writer: w, instanceID: instanceID}
	inner := tint.NewHandler(core, &tint.Options{
		Level:      level,
		TimeFormat: LogTimeFormat,
		NoColor:    true,
	})
	return &Handler{inner: inner, core: core}
}

func (c *handlerCore) Write(p []byte) (int, error) { return c.buf.Write(p) }

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	c := h.core
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	c.buf.Reset()
	r2 := r.Clone()
	r2.AddAttrs(
		slog.String("instance_id", c.instanceID),
		slog.Uint64("event_seq", c.seq),
	)
	if err := h.inner.Handle(ctx, r2); err != nil {
		return err
	}
	if c.buf.Len() == 0 {
		return nil
	}
	data := make([]byte, c.buf.Len())
	copy(data, c.buf.Bytes())
	c.writer.Enqueue(c.seq, data)
	return nil
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Handler{inner: h.inner.WithAttrs(attrs), core: h.core}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name), core: h.core}
}
