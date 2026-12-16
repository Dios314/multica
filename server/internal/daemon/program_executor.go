package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/processtree"
	"github.com/multica-ai/multica/server/internal/programsecret"
)

const (
	defaultProgramExecTimeout = 5 * time.Minute
	programSafePath           = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// programTargetDir is the validated execution target resolved on the daemon host.
type programTargetDir struct {
	AbsPath       string
	RealPath      string
	ExecutionMode string
	Fingerprint   string
}

// programExecResult captures the exact observed process outcome of a Bash Run.
type programExecResult struct {
	Stdout             string
	Stderr             string
	ExitCode           *int
	StdoutTruncated    bool
	StderrTruncated    bool
	TerminatedNormally bool
	AbnormalReason     string
}

// ResolveProgramBashBinary finds a trusted absolute path to bash.
// When configuredPath is non-empty, only that explicit absolute executable is
// accepted (fail closed). Otherwise standard system locations are checked first
// to avoid untrusted PATH hijacking.
func ResolveProgramBashBinary(configuredPath string) (string, error) {
	if trimmed := strings.TrimSpace(configuredPath); trimmed != "" {
		if !filepath.IsAbs(trimmed) {
			return "", fmt.Errorf("configured bash path must be absolute: %q", trimmed)
		}
		if err := verifyExecutableFile(trimmed); err != nil {
			return "", fmt.Errorf("configured bash path invalid: %w", err)
		}
		return trimmed, nil
	}

	candidates := []string{
		"/bin/bash",
		"/usr/bin/bash",
		"/usr/local/bin/bash",
		"/opt/homebrew/bin/bash",
	}
	for _, cand := range candidates {
		if err := verifyExecutableFile(cand); err == nil {
			return cand, nil
		}
	}
	return "", errors.New("bash executable not found in trusted system locations")
}

func verifyExecutableFile(p string) error {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", p)
	}
	if info.Mode()&0o111 == 0 {
		return fmt.Errorf("%q is not executable", p)
	}
	return nil
}

// CanonicalizeAuthorizedProgramDirs cleans and resolves symlinks for all
// daemon-owner-approved execution directories. Invalid or non-directory entries
// are ignored (fail closed) and returned as errors when requested.
func CanonicalizeAuthorizedProgramDirs(dirs []string) ([]string, error) {
	seen := make(map[string]struct{}, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, raw := range dirs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		absPath, err := normalizeLocalPath(trimmed)
		if err != nil {
			return nil, fmt.Errorf("authorized program dir %q: %w", raw, err)
		}
		if err := validateLocalPath(absPath); err != nil {
			return nil, fmt.Errorf("authorized program dir %q: %w", raw, err)
		}
		realPath, err := filepath.EvalSymlinks(absPath)
		if err != nil {
			return nil, fmt.Errorf("authorized program dir %q: %w", raw, err)
		}
		realPath = filepath.Clean(realPath)
		if _, dup := seen[realPath]; !dup {
			seen[realPath] = struct{}{}
			out = append(out, realPath)
		}
	}
	return out, nil
}

// ResolveProgramDirectory validates that the claimed Run's project resource
// refers to an existing, non-blacklisted, positively authorized local_directory
// bound to this exact daemon with an intact resource fingerprint.
func ResolveProgramDirectory(
	resourceType string,
	resourceRef string,
	expectedDaemonID string,
	expectedFingerprint string,
	authorizedDirs []string,
) (*programTargetDir, error) {
	if resourceType != localDirectoryResourceType {
		return nil, fmt.Errorf("unsupported resource_type %q", resourceType)
	}
	var ref localDirectoryRef
	if err := json.Unmarshal([]byte(resourceRef), &ref); err != nil {
		return nil, fmt.Errorf("invalid local_directory resource_ref: %w", err)
	}
	ref.DaemonID = strings.TrimSpace(ref.DaemonID)
	if ref.DaemonID == "" || ref.DaemonID != strings.TrimSpace(expectedDaemonID) {
		return nil, errors.New("local_directory daemon_id does not match this daemon")
	}

	absPath, err := normalizeLocalPath(ref.LocalPath)
	if err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(ref.ExecutionMode)
	if mode == "" {
		mode = localDirectoryModeInPlace
	}
	if mode != localDirectoryModeInPlace && mode != localDirectoryModeWorktree {
		return nil, fmt.Errorf("unsupported local_directory execution_mode %q (refusing to fall back to in_place)", mode)
	}

	fp := programsecret.ResourceFingerprint(resourceType, ref.DaemonID, absPath, mode)
	if expectedFingerprint != "" && fp != expectedFingerprint {
		return nil, errors.New("project resource fingerprint mismatch")
	}

	if err := validateLocalPath(absPath); err != nil {
		return nil, err
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical path: %w", err)
	}
	realPath = filepath.Clean(realPath)

	// Positive daemon-owner directory allowlist check (exact canonical match).
	authorized := false
	for _, allowed := range authorizedDirs {
		allowedClean := filepath.Clean(strings.TrimSpace(allowed))
		if allowedClean == "" {
			continue
		}
		if allowedReal, err := filepath.EvalSymlinks(allowedClean); err == nil {
			allowedClean = filepath.Clean(allowedReal)
		}
		if allowedClean == realPath {
			authorized = true
			break
		}
	}
	if !authorized {
		return nil, fmt.Errorf("directory %q is not in this daemon's authorized program directories", absPath)
	}

	return &programTargetDir{
		AbsPath:       absPath,
		RealPath:      realPath,
		ExecutionMode: mode,
		Fingerprint:   fp,
	}, nil
}

// prepareProgramWorktree creates an isolated detached git worktree from the
// authorized repository directory. Fails closed if the directory is not a git
// repository — never falls back to in_place.
func prepareProgramWorktree(ctx context.Context, repoRealPath, baseRoot string) (string, func(), error) {
	checkCmd := exec.Command("git", "-C", repoRealPath, "rev-parse", "--is-inside-work-tree")
	out, err := processtree.Output(ctx, checkCmd, 2*time.Second)
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return "", nil, errors.New("worktree execution mode requires a git repository (refusing to fall back to in_place)")
	}

	wtParent := baseRoot
	if wtParent != "" {
		if err := os.MkdirAll(wtParent, 0o700); err != nil {
			wtParent = ""
		}
	}
	wtDir, err := os.MkdirTemp(wtParent, "multica-program-wt-*")
	if err != nil {
		return "", nil, fmt.Errorf("create worktree dir: %w", err)
	}
	// git worktree add expects a fresh non-existent target path or empty dir.
	_ = os.RemoveAll(wtDir)

	addCmd := exec.Command("git", "-C", repoRealPath, "worktree", "add", "--detach", wtDir, "HEAD")
	if addOut, err := processtree.CombinedOutput(ctx, addCmd, 5*time.Second); err != nil {
		_ = os.RemoveAll(wtDir)
		return "", nil, fmt.Errorf("git worktree add failed: %s", strings.TrimSpace(string(addOut)))
	}

	cleanup := func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		rmCmd := exec.Command("git", "-C", repoRealPath, "worktree", "remove", "--force", wtDir)
		_ = processtree.Run(rmCtx, rmCmd, 2*time.Second)
		_ = os.RemoveAll(wtDir)
	}
	return wtDir, cleanup, nil
}

// ExecuteBashProgram runs script via non-interactive bash (`--noprofile --norc -s`)
// with stdin carrying the script, no caller arguments, a minimal allowlisted
// environment, isolated temp HOME/TMPDIR, concurrent bounded/redacted streams,
// and full process-tree cleanup on cancellation or timeout.
func ExecuteBashProgram(
	ctx context.Context,
	bashPath string,
	workDir string,
	script string,
	extraSecrets []string,
) programExecResult {
	tempBase, err := os.MkdirTemp("", "multica-program-run-*")
	if err != nil {
		return programExecResult{
			TerminatedNormally: false,
			AbnormalReason:     "runtime_tempdir_error",
		}
	}
	defer os.RemoveAll(tempBase)

	homeDir := filepath.Join(tempBase, "home")
	tmpDir := filepath.Join(tempBase, "tmp")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return programExecResult{TerminatedNormally: false, AbnormalReason: "runtime_tempdir_error"}
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return programExecResult{TerminatedNormally: false, AbnormalReason: "runtime_tempdir_error"}
	}

	stdoutCap := newProgramStreamCapture(programsecret.MaxStreamBytes, extraSecrets)
	stderrCap := newProgramStreamCapture(programsecret.MaxStreamBytes, extraSecrets)

	cmd := exec.Command(bashPath, "--noprofile", "--norc", "-s")
	cmd.Dir = workDir
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = stdoutCap
	cmd.Stderr = stderrCap
	cmd.ExtraFiles = nil
	cmd.Env = []string{
		"PATH=" + programSafePath,
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"TMP=" + tmpDir,
		"TEMP=" + tmpDir,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
		"MULTICA_PROGRAM_EXECUTION=1",
	}

	runErr := processtree.Run(ctx, cmd, 2*time.Second)

	stdout, outTrunc := stdoutCap.Finish()
	stderr, errTrunc := stderrCap.Finish()

	// Check explicit context cancellation or deadline first so interrupted runs
	// always report abnormal termination with null exitcode.
	if ctx.Err() != nil {
		reason := "cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			reason = "timed_out"
		}
		return programExecResult{
			Stdout:             stdout,
			Stderr:             stderr,
			ExitCode:           nil,
			StdoutTruncated:    outTrunc,
			StderrTruncated:    errTrunc,
			TerminatedNormally: false,
			AbnormalReason:     reason,
		}
	}

	if runErr == nil {
		zero := 0
		return programExecResult{
			Stdout:             stdout,
			Stderr:             stderr,
			ExitCode:           &zero,
			StdoutTruncated:    outTrunc,
			StderrTruncated:    errTrunc,
			TerminatedNormally: true,
		}
	}

	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return programExecResult{
					Stdout:             stdout,
					Stderr:             stderr,
					ExitCode:           nil,
					StdoutTruncated:    outTrunc,
					StderrTruncated:    errTrunc,
					TerminatedNormally: false,
					AbnormalReason:     fmt.Sprintf("killed_by_signal_%s", ws.Signal().String()),
				}
			}
			if ws.Exited() {
				code := ws.ExitStatus()
				return programExecResult{
					Stdout:             stdout,
					Stderr:             stderr,
					ExitCode:           &code,
					StdoutTruncated:    outTrunc,
					StderrTruncated:    errTrunc,
					TerminatedNormally: true,
				}
			}
		}
		if code := exitErr.ExitCode(); code >= 0 {
			return programExecResult{
				Stdout:             stdout,
				Stderr:             stderr,
				ExitCode:           &code,
				StdoutTruncated:    outTrunc,
				StderrTruncated:    errTrunc,
				TerminatedNormally: true,
			}
		}
	}

	return programExecResult{
		Stdout:             stdout,
		Stderr:             stderr,
		ExitCode:           nil,
		StdoutTruncated:    outTrunc,
		StderrTruncated:    errTrunc,
		TerminatedNormally: false,
		AbnormalReason:     programsecret.SanitizeReason("spawn_error: " + runErr.Error()),
	}
}
