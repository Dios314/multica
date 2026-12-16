// Package programsecret protects immutable Bash Program script versions using
// the server data key facility (internal/datakey) with authenticated context
// bound to (workspace_id, program_id, version). It also defines shared script,
// name, stream redaction, and digest helpers used by server and daemon layers.
package programsecret

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/datakey"
	"github.com/multica-ai/multica/server/pkg/redact"
)

const (
	// EnvStaticKeyBase64 is an optional local/self-hosted 32-byte base64 key
	// fallback when AWS KMS data keys are not configured. When neither KMS
	// nor this env var is configured, Program script storage fails closed.
	EnvStaticKeyBase64 = "MULTICA_PROGRAM_DATA_KEY_BASE64"

	MaxNameRunes       = 120
	MaxDescRunes       = 1000
	MaxScriptBytes     = 64 << 10  // 64 KiB
	MaxStreamBytes     = 64 << 10  // 64 KiB per stream (stdout / stderr)
	MaxResultBodyBytes = 256 << 10 // 256 KiB total daemon result envelope
	MaxReasonBytes     = 512
	MaxEventIDBytes    = 255
)

var (
	ErrUnavailable   = errors.New("programsecret: encryption key is unavailable")
	ErrScriptEmpty   = errors.New("script must not be empty or whitespace-only")
	ErrScriptInvalid = errors.New("script must be valid UTF-8 without NUL bytes")
	ErrScriptTooBig  = errors.New("script exceeds 64 KiB limit")
	ErrNameInvalid   = errors.New("name must be 1..120 non-control characters")
)

// Codec seals and opens immutable Program script bytes with a shared datakey.Keyring.
type Codec struct {
	keys *datakey.Keyring
}

// NewCodec wraps an existing server datakey.Keyring. Returns nil when keys is nil.
func NewCodec(keys *datakey.Keyring) *Codec {
	if keys == nil {
		return nil
	}
	return &Codec{keys: keys}
}

// NewStaticCodec constructs a Codec from fixed 32-byte keys (for tests and local setups).
func NewStaticCodec(keys map[uint32][]byte) (*Codec, error) {
	ring, err := datakey.NewStaticKeyring(keys)
	if err != nil {
		return nil, err
	}
	return &Codec{keys: ring}, nil
}

// LoadFromEnv loads a static 32-byte key from MULTICA_PROGRAM_DATA_KEY_BASE64 when set.
// Returns (nil, nil) when unset so callers fail closed unless a KMS keyring is present.
func LoadFromEnv() (*Codec, error) {
	raw := strings.TrimSpace(os.Getenv(EnvStaticKeyBase64))
	if raw == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("programsecret: decode %s: %w", EnvStaticKeyBase64, err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("programsecret: %s must decode to 32 bytes, got %d", EnvStaticKeyBase64, len(key))
	}
	return NewStaticCodec(map[uint32][]byte{1: key})
}

// HasKey reports whether a data key is loaded for sealing.
func (c *Codec) HasKey() bool {
	return c != nil && c.keys != nil && c.keys.HasKey()
}

func versionAAD(workspaceID, programID pgtype.UUID, version int64) []byte {
	const prefix = "program_version.source"
	buf := make([]byte, 0, len(prefix)+1+16+1+16+1+8)
	buf = append(buf, prefix...)
	buf = append(buf, 0)
	buf = append(buf, workspaceID.Bytes[:]...)
	buf = append(buf, 0)
	buf = append(buf, programID.Bytes[:]...)
	buf = append(buf, 0)
	var v [8]byte
	binary.BigEndian.PutUint64(v[:], uint64(version))
	buf = append(buf, v[:]...)
	return buf
}

// Seal encrypts exact Bash script bytes bound to (workspaceID, programID, version).
func (c *Codec) Seal(workspaceID, programID pgtype.UUID, version int64, source []byte) ([]byte, error) {
	if !c.HasKey() {
		return nil, ErrUnavailable
	}
	if !workspaceID.Valid || !programID.Valid || version < 1 {
		return nil, errors.New("programsecret: invalid encryption context")
	}
	sealed, err := c.keys.Seal(versionAAD(workspaceID, programID, version), source)
	if err != nil {
		if errors.Is(err, datakey.ErrNoKey) {
			return nil, ErrUnavailable
		}
		return nil, fmt.Errorf("programsecret: seal: %w", err)
	}
	return sealed, nil
}

// Open decrypts and authenticates script bytes for (workspaceID, programID, version).
func (c *Codec) Open(workspaceID, programID pgtype.UUID, version int64, sealed []byte) ([]byte, error) {
	if c == nil || c.keys == nil {
		return nil, ErrUnavailable
	}
	if !workspaceID.Valid || !programID.Valid || version < 1 {
		return nil, errors.New("programsecret: invalid decryption context")
	}
	plain, err := c.keys.Open(versionAAD(workspaceID, programID, version), sealed)
	if err != nil {
		return nil, fmt.Errorf("programsecret: open: %w", err)
	}
	return plain, nil
}

// ValidateName trims a Program display name, rejects empty/control-only/oversized
// names, and returns (display, normalized) for case-insensitive uniqueness.
func ValidateName(raw string) (display string, normalized string, err error) {
	display = strings.TrimSpace(raw)
	if display == "" {
		return "", "", ErrNameInvalid
	}
	count := 0
	for _, r := range display {
		if unicode.IsControl(r) {
			return "", "", ErrNameInvalid
		}
		count++
		if count > MaxNameRunes {
			return "", "", ErrNameInvalid
		}
	}
	return display, strings.ToLower(display), nil
}

// ValidateScript checks exact Bash bytes without altering whitespace or newlines
// and returns the lowercase hex SHA-256 digest.
func ValidateScript(source string) (string, error) {
	if !utf8.ValidString(source) || strings.ContainsRune(source, 0) {
		return "", ErrScriptInvalid
	}
	if strings.TrimSpace(source) == "" {
		return "", ErrScriptEmpty
	}
	if len(source) > MaxScriptBytes {
		return "", ErrScriptTooBig
	}
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:]), nil
}

// HashToken returns the lowercase SHA-256 hex digest of a secret lease token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ResourceFingerprint computes a stable SHA-256 hex fingerprint over the
// normalized local_directory resource attributes.
func ResourceFingerprint(resourceType, daemonID, localPath, executionMode string) string {
	payload, _ := json.Marshal(struct {
		ResourceType  string `json:"resource_type"`
		DaemonID      string `json:"daemon_id"`
		LocalPath     string `json:"local_path"`
		ExecutionMode string `json:"execution_mode"`
	}{
		ResourceType:  strings.TrimSpace(resourceType),
		DaemonID:      strings.TrimSpace(daemonID),
		LocalPath:     strings.TrimSpace(localPath),
		ExecutionMode: strings.TrimSpace(executionMode),
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// TargetFingerprint hashes the target binding for event deduplication comparison.
func TargetFingerprint(programID, projectID, projectResourceID, issueID string) []byte {
	payload, _ := json.Marshal(struct {
		ProgramID         string `json:"program_id"`
		ProjectID         string `json:"project_id"`
		ProjectResourceID string `json:"project_resource_id"`
		IssueID           string `json:"issue_id,omitempty"`
	}{
		ProgramID:         programID,
		ProjectID:         projectID,
		ProjectResourceID: projectResourceID,
		IssueID:           issueID,
	})
	sum := sha256.Sum256(payload)
	return sum[:]
}

// ResultDigest hashes a normalized terminal Program Run result for idempotent
// resubmission comparison.
func ResultDigest(stdout, stderr string, exitCode *int, stdoutTruncated, stderrTruncated bool, terminatedNormally bool, abnormalReason string) string {
	payload, _ := json.Marshal(struct {
		Stdout             string `json:"stdout"`
		Stderr             string `json:"stderr"`
		ExitCode           *int   `json:"exitcode"`
		StdoutTruncated    bool   `json:"stdout_truncated"`
		StderrTruncated    bool   `json:"stderr_truncated"`
		TerminatedNormally bool   `json:"terminated_normally"`
		AbnormalReason     string `json:"abnormal_reason"`
	}{
		Stdout:             stdout,
		Stderr:             stderr,
		ExitCode:           exitCode,
		StdoutTruncated:    stdoutTruncated,
		StderrTruncated:    stderrTruncated,
		TerminatedNormally: terminatedNormally,
		AbnormalReason:     abnormalReason,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

var extraTokenPattern = regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-(?:ant|proj)-[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{16,}|(?:moa|mor|mocd|mocs|mpl|mul|mat)_[A-Za-z0-9._-]{8,})`)

// RedactText applies Multica's secret redactor plus Program/MCP token masking
// and replaces invalid UTF-8 / NUL bytes so stored text is safe for PostgreSQL.
func RedactText(s string) string {
	if s == "" {
		return ""
	}
	clean := strings.ReplaceAll(s, "\x00", "")
	clean = strings.ToValidUTF8(clean, "\uFFFD")
	clean = redact.Text(clean)
	clean = extraTokenPattern.ReplaceAllString(clean, "[REDACTED]")
	return clean
}

// RedactAndBoundStream redacts known secrets and sanitizes UTF-8 BEFORE
// bounding to maxBytes at a valid UTF-8 rune boundary.
func RedactAndBoundStream(raw string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(raw) > 0
	}
	redacted := RedactText(raw)
	if len(redacted) <= maxBytes {
		return redacted, false
	}
	b := []byte(redacted[:maxBytes])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b), true
}

// SanitizeReason bounds and redacts an abnormal execution reason string.
func SanitizeReason(raw string) string {
	s, _ := RedactAndBoundStream(strings.TrimSpace(raw), MaxReasonBytes)
	return s
}
