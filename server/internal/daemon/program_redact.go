package daemon

import (
	"bytes"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/programsecret"
)

// programStreamOverlap is the extra buffer captured beyond the output limit so
// that any secret pattern straddling the final byte cap or split across small
// chunks is fully matched and redacted before the final truncation cut.
const programStreamOverlap = 4096

// programStreamCapture is a concurrency-safe bounded writer for a single
// subprocess stream (stdout or stderr). It drains all bytes written by the
// child process without blocking or erroring, keeps memory bounded to
// limit+programStreamOverlap bytes, and performs full-window secret redaction,
// NUL stripping, invalid UTF-8 replacement, and rune-safe truncation on Finish.
type programStreamCapture struct {
	mu           sync.Mutex
	limit        int
	extraSecrets []string
	buf          bytes.Buffer
	overflowed   bool
}

func newProgramStreamCapture(limit int, extraSecrets []string) *programStreamCapture {
	if limit <= 0 {
		limit = programsecret.MaxStreamBytes
	}
	var cleaned []string
	for _, s := range extraSecrets {
		s = strings.TrimSpace(s)
		if len(s) >= 8 {
			cleaned = append(cleaned, s)
		}
	}
	return &programStreamCapture{
		limit:        limit,
		extraSecrets: cleaned,
	}
}

func (c *programStreamCapture) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	maxCap := c.limit + programStreamOverlap
	for _, b := range p {
		if b == 0 {
			// Strip NUL bytes cleanly so PostgreSQL text columns and JSON stay clean.
			continue
		}
		if c.buf.Len() < maxCap {
			c.buf.WriteByte(b)
		} else {
			c.overflowed = true
		}
	}
	return len(p), nil
}

// Finish returns the sanitized, redacted, UTF-8-valid string capped at limit
// bytes, along with whether the stream was truncated.
func (c *programStreamCapture) Finish() (string, bool) {
	c.mu.Lock()
	raw := c.buf.Bytes()
	overflowed := c.overflowed
	c.mu.Unlock()

	// Convert invalid UTF-8 sequences after reassembling all chunks so valid
	// multi-byte characters split across Write calls stay intact.
	s := strings.ToValidUTF8(string(raw), "\uFFFD")

	// Redact built-in secret patterns across the whole captured window so
	// secrets split across chunk boundaries are always caught.
	s = programsecret.RedactText(s)

	// Redact any runtime-specific secret values (daemon token, lease token, etc.).
	for _, sec := range c.extraSecrets {
		if strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}

	truncated := overflowed
	if len(s) > c.limit {
		truncated = true
		cut := c.limit
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s, truncated
}
