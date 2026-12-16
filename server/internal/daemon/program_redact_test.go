package daemon

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/programsecret"
)

func TestProgramStreamCaptureRedactsChunkSplitSecrets(t *testing.T) {
	extraToken := "pat_live_superSecretRuntimeToken987654321"
	cap := newProgramStreamCapture(programsecret.MaxStreamBytes, []string{extraToken})

	payload := "start ghp_0123456789abcdef0123456789abcdef0123 mid " +
		"Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abc123def456 " +
		"extra=" + extraToken + " end"

	// Write 3 bytes at a time so every secret spans multiple writes.
	for i := 0; i < len(payload); i += 3 {
		end := i + 3
		if end > len(payload) {
			end = len(payload)
		}
		if n, err := cap.Write([]byte(payload[i:end])); err != nil || n != end-i {
			t.Fatalf("Write(%d:%d) = (%d, %v)", i, end, n, err)
		}
	}

	got, truncated := cap.Finish()
	if truncated {
		t.Fatalf("expected truncated=false")
	}
	for _, leaked := range []string{"ghp_012345", "eyJhbGciOiJIUz", extraToken} {
		if strings.Contains(got, leaked) {
			t.Fatalf("secret leaked in redacted output: %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in %q", got)
	}
}

func TestProgramStreamCaptureBoundsUTF8AndStripsNUL(t *testing.T) {
	const limit = 128
	cap := newProgramStreamCapture(limit, nil)

	// Valid multi-byte UTF-8 split across writes + invalid byte + NUL + overflow.
	multi := []byte("你好世界") // 12 bytes
	_, _ = cap.Write(multi[:2])
	_, _ = cap.Write(multi[2:])
	_, _ = cap.Write([]byte{0x00, 0xff, 'A', 'B'})
	_, _ = cap.Write(bytes.Repeat([]byte("测"), 60)) // 180 bytes -> exceeds limit

	got, truncated := cap.Finish()
	if !truncated {
		t.Fatalf("expected truncated=true")
	}
	if len(got) > limit {
		t.Fatalf("len(got)=%d exceeds limit=%d", len(got), limit)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("output is not valid UTF-8: %q", got)
	}
	if strings.ContainsRune(got, 0) {
		t.Fatalf("output contains NUL byte")
	}
	if !strings.HasPrefix(got, "你好世界\uFFFDAB") {
		t.Fatalf("unexpected prefix: %q", got)
	}
}

func TestProgramStreamCaptureRedactsSecretNearCapBoundary(t *testing.T) {
	const limit = 64
	cap := newProgramStreamCapture(limit, nil)

	prefix := strings.Repeat("x", 55)
	secret := "ghp_0123456789abcdef0123456789abcdef0123"
	_, _ = cap.Write([]byte(prefix))
	_, _ = cap.Write([]byte(secret))
	_, _ = cap.Write([]byte("tail"))

	got, truncated := cap.Finish()
	if !truncated {
		t.Fatalf("expected truncated=true")
	}
	if strings.Contains(got, "ghp_") || strings.Contains(got, "012345") {
		t.Fatalf("secret straddling cap boundary leaked: %q", got)
	}
}
