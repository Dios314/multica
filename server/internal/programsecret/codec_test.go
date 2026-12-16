package programsecret

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/datakey"
)

func testUUID(t *testing.T) pgtype.UUID {
	t.Helper()
	var u pgtype.UUID
	id := uuid.New()
	u.Bytes = id
	u.Valid = true
	return u
}

func TestCodecSealOpenContextBindingAndFailures(t *testing.T) {
	key1 := bytes.Repeat([]byte{0x11}, 32)
	key2 := bytes.Repeat([]byte{0x22}, 32)

	codec, err := NewStaticCodec(map[uint32][]byte{1: key1})
	if err != nil {
		t.Fatalf("NewStaticCodec: %v", err)
	}

	ws1 := testUUID(t)
	ws2 := testUUID(t)
	prog1 := testUUID(t)
	prog2 := testUUID(t)

	script := "#!/usr/bin/env bash\nset -euo pipefail\necho 'line 1'\nprintf '日本語\\n'\n"
	sealed, err := codec.Seal(ws1, prog1, 1, []byte(script))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(sealed, []byte("line 1")) {
		t.Fatal("sealed ciphertext contains plaintext script")
	}

	// Exact multiline round trip.
	plain, err := codec.Open(ws1, prog1, 1, sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(plain) != script {
		t.Fatalf("round trip mismatch:\ngot:  %q\nwant: %q", string(plain), script)
	}

	// Swapped workspace, program, or version must fail authentication.
	if _, err := codec.Open(ws2, prog1, 1, sealed); !errors.Is(err, datakey.ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for swapped workspace, got %v", err)
	}
	if _, err := codec.Open(ws1, prog2, 1, sealed); !errors.Is(err, datakey.ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for swapped program, got %v", err)
	}
	if _, err := codec.Open(ws1, prog1, 2, sealed); !errors.Is(err, datakey.ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for swapped version, got %v", err)
	}

	// Corrupted ciphertext must fail authentication.
	corrupt := append([]byte(nil), sealed...)
	corrupt[len(corrupt)-1] ^= 0xff
	if _, err := codec.Open(ws1, prog1, 1, corrupt); !errors.Is(err, datakey.ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for corrupt ciphertext, got %v", err)
	}

	// Nil / unavailable keyring must fail closed.
	var nilCodec *Codec
	if _, err := nilCodec.Seal(ws1, prog1, 1, []byte(script)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on nil Seal, got %v", err)
	}
	if _, err := nilCodec.Open(ws1, prog1, 1, sealed); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on nil Open, got %v", err)
	}

	// Key rotation: key 2 seals new values while key 1 still opens older versions.
	rotated, err := NewStaticCodec(map[uint32][]byte{1: key1, 2: key2})
	if err != nil {
		t.Fatalf("NewStaticCodec(rotated): %v", err)
	}
	if got, err := rotated.Open(ws1, prog1, 1, sealed); err != nil || string(got) != script {
		t.Fatalf("rotated Open(v1) failed: %v", err)
	}
}

func TestValidateScriptAndNameBoundaries(t *testing.T) {
	if _, _, err := ValidateName("   "); !errors.Is(err, ErrNameInvalid) {
		t.Fatalf("expected ErrNameInvalid for blank name, got %v", err)
	}
	if _, _, err := ValidateName("foo\nbar"); !errors.Is(err, ErrNameInvalid) {
		t.Fatalf("expected ErrNameInvalid for control char, got %v", err)
	}
	disp, norm, err := ValidateName("  Build & Verify  ")
	if err != nil || disp != "Build & Verify" || norm != "build & verify" {
		t.Fatalf("unexpected ValidateName result: %q %q %v", disp, norm, err)
	}

	if _, err := ValidateScript("  \n\t "); !errors.Is(err, ErrScriptEmpty) {
		t.Fatalf("expected ErrScriptEmpty, got %v", err)
	}
	if _, err := ValidateScript("echo ok\x00bad"); !errors.Is(err, ErrScriptInvalid) {
		t.Fatalf("expected ErrScriptInvalid for NUL, got %v", err)
	}
	if _, err := ValidateScript(string([]byte{0xff, 0xfe, 'a'})); !errors.Is(err, ErrScriptInvalid) {
		t.Fatalf("expected ErrScriptInvalid for invalid UTF-8, got %v", err)
	}

	exact := strings.Repeat("a", MaxScriptBytes)
	if _, err := ValidateScript(exact); err != nil {
		t.Fatalf("exact limit script rejected: %v", err)
	}
	if _, err := ValidateScript(exact + "b"); !errors.Is(err, ErrScriptTooBig) {
		t.Fatalf("expected ErrScriptTooBig, got %v", err)
	}
}

func TestRedactAndBoundStream(t *testing.T) {
	secret := "token=mul_" + strings.Repeat("a", 40) + " and sk-1234567890abcdefghijklmno"
	out, trunc := RedactAndBoundStream(secret, 1024)
	if trunc {
		t.Fatal("unexpected truncation")
	}
	if strings.Contains(out, "mul_"+strings.Repeat("a", 40)) || strings.Contains(out, "sk-1234567890") {
		t.Fatalf("secret leaked in redacted stream: %q", out)
	}

	// Exact limit vs oversized UTF-8 multibyte boundary.
	exact, trunc := RedactAndBoundStream("hello", 5)
	if trunc || exact != "hello" {
		t.Fatalf("exact limit failed: %q trunc=%v", exact, trunc)
	}
	over, trunc := RedactAndBoundStream("你好世界", 7)
	if !trunc || len(over) > 7 || over != "你好" {
		t.Fatalf("UTF-8 truncation failed: %q len=%d trunc=%v", over, len(over), trunc)
	}
}
