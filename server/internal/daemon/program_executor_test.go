package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/programsecret"
)

func makeProgramTempDir(t *testing.T) string {
	t.Helper()
	// Avoid /tmp itself (blacklisted root); t.TempDir() creates a subdirectory inside /tmp.
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return realDir
}

func makeLocalDirRef(t *testing.T, daemonID, localPath, mode string) (string, string) {
	t.Helper()
	refBytes, err := json.Marshal(localDirectoryRef{
		DaemonID:      daemonID,
		LocalPath:     localPath,
		ExecutionMode: mode,
	})
	if err != nil {
		t.Fatalf("marshal ref: %v", err)
	}
	fpMode := mode
	if fpMode == "" {
		fpMode = localDirectoryModeInPlace
	}
	fp := programsecret.ResourceFingerprint(localDirectoryResourceType, daemonID, filepath.Clean(localPath), fpMode)
	return string(refBytes), fp
}

func TestResolveProgramBashBinary(t *testing.T) {
	bashPath, err := ResolveProgramBashBinary("")
	if err != nil {
		t.Fatalf("ResolveProgramBashBinary default failed: %v", err)
	}
	if !filepath.IsAbs(bashPath) {
		t.Fatalf("expected absolute bash path, got %q", bashPath)
	}

	if _, err := ResolveProgramBashBinary("bash"); err == nil {
		t.Fatalf("expected relative configured bash path to be rejected")
	}
	if _, err := ResolveProgramBashBinary("/nonexistent/definitely/missing/bash"); err == nil {
		t.Fatalf("expected missing configured bash path to be rejected")
	}
}

func TestResolveProgramDirectoryValidationAndAuthz(t *testing.T) {
	authDir := makeProgramTempDir(t)
	otherDir := makeProgramTempDir(t)
	symlinkToOther := filepath.Join(makeProgramTempDir(t), "escape-link")
	if err := os.Symlink(otherDir, symlinkToOther); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	filePath := filepath.Join(authDir, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	// Happy path
	ref, fp := makeLocalDirRef(t, "daemon-1", authDir, "in_place")
	target, err := ResolveProgramDirectory("local_directory", ref, "daemon-1", fp, []string{authDir})
	if err != nil {
		t.Fatalf("expected authorized dir to resolve: %v", err)
	}
	if target.RealPath != authDir || target.ExecutionMode != "in_place" {
		t.Fatalf("unexpected target: %+v", target)
	}

	// Unauthorized directory
	unauthRef, unauthFP := makeLocalDirRef(t, "daemon-1", otherDir, "in_place")
	if _, err := ResolveProgramDirectory("local_directory", unauthRef, "daemon-1", unauthFP, []string{authDir}); err == nil {
		t.Fatalf("expected unauthorized directory to be rejected")
	}

	// Symlink escape to unauthorized directory
	symRef, symFP := makeLocalDirRef(t, "daemon-1", symlinkToOther, "in_place")
	if _, err := ResolveProgramDirectory("local_directory", symRef, "daemon-1", symFP, []string{authDir}); err == nil {
		t.Fatalf("expected symlink pointing to unauthorized directory to be rejected")
	}

	// Wrong daemon ID
	if _, err := ResolveProgramDirectory("local_directory", ref, "daemon-other", fp, []string{authDir}); err == nil {
		t.Fatalf("expected daemon_id mismatch to be rejected")
	}

	// Fingerprint mismatch
	if _, err := ResolveProgramDirectory("local_directory", ref, "daemon-1", strings.Repeat("0", 64), []string{authDir}); err == nil {
		t.Fatalf("expected resource fingerprint mismatch to be rejected")
	}

	// Unsupported execution mode (must fail closed, never fall back to in_place)
	badModeRef, _ := json.Marshal(localDirectoryRef{DaemonID: "daemon-1", LocalPath: authDir, ExecutionMode: "sandbox_v9"})
	if _, err := ResolveProgramDirectory("local_directory", string(badModeRef), "daemon-1", "", []string{authDir}); err == nil {
		t.Fatalf("expected unsupported execution_mode to be rejected")
	}

	// Non-directory path
	fileRef, fileFP := makeLocalDirRef(t, "daemon-1", filePath, "in_place")
	if _, err := ResolveProgramDirectory("local_directory", fileRef, "daemon-1", fileFP, []string{authDir, filePath}); err == nil {
		t.Fatalf("expected regular file path to be rejected")
	}

	// Missing directory
	missingDir := filepath.Join(authDir, "does-not-exist")
	missingRef, missingFP := makeLocalDirRef(t, "daemon-1", missingDir, "in_place")
	if _, err := ResolveProgramDirectory("local_directory", missingRef, "daemon-1", missingFP, []string{missingDir}); err == nil {
		t.Fatalf("expected missing directory to be rejected")
	}
}

func TestExecuteBashProgramRealExecutionAndEnvIsolation(t *testing.T) {
	bashPath, err := ResolveProgramBashBinary("")
	if err != nil {
		t.Fatalf("bash missing: %v", err)
	}
	dir := makeProgramTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("hello-from-fixture"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Set sensitive env vars in parent process to prove they are NOT leaked.
	t.Setenv("MULTICA_TOKEN", "pat_secret_parent_leak_test_1234567890")
	t.Setenv("OPENAI_API_KEY", "sk-parent-secret-leak-12345678901234567890")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-parent-secret-leak-1234567890123456")

	script := `set -euo pipefail
content="$(cat fixture.txt)"
echo "READ:${content}:ARGS=$#"
echo "ENV_CHECK:MT=${MULTICA_TOKEN:-unset}:OA=${OPENAI_API_KEY:-unset}:AN=${ANTHROPIC_API_KEY:-unset}"
echo "marker:${content}" > marker.out
echo "diag-stderr-line" >&2
`
	res := ExecuteBashProgram(context.Background(), bashPath, dir, script, nil)
	if !res.TerminatedNormally || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %+v", res)
	}
	if !strings.Contains(res.Stdout, "READ:hello-from-fixture:ARGS=0") {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "ENV_CHECK:MT=unset:OA=unset:AN=unset") {
		t.Fatalf("parent secrets leaked into bash env: %q", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "diag-stderr-line") {
		t.Fatalf("unexpected stderr: %q", res.Stderr)
	}
	markerBytes, err := os.ReadFile(filepath.Join(dir, "marker.out"))
	if err != nil || strings.TrimSpace(string(markerBytes)) != "marker:hello-from-fixture" {
		t.Fatalf("marker file mismatch: err=%v content=%q", err, string(markerBytes))
	}
}

func TestExecuteBashProgramNonZeroExitAndLargeConcurrentStreams(t *testing.T) {
	bashPath, err := ResolveProgramBashBinary("")
	if err != nil {
		t.Fatalf("bash missing: %v", err)
	}
	dir := makeProgramTempDir(t)

	// Write > 80 KiB to BOTH stdout and stderr concurrently, with a split secret and nonzero exit.
	script := `
printf 'secret_part=ghp_0123456789'
printf 'abcdef0123456789abcdef0123\n'
for i in $(seq 1 1200); do
  printf 'STDOUT-LINE-%04d-012345678901234567890123456789012345678901234567890123456789\n' "$i"
  printf 'STDERR-LINE-%04d-012345678901234567890123456789012345678901234567890123456789\n' "$i" >&2
done
exit 7
`
	res := ExecuteBashProgram(context.Background(), bashPath, dir, script, nil)
	if !res.TerminatedNormally || res.ExitCode == nil || *res.ExitCode != 7 {
		t.Fatalf("expected exit 7, got %+v", res)
	}
	if !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("expected both stdout and stderr truncated, got out=%v err=%v", res.StdoutTruncated, res.StderrTruncated)
	}
	if len(res.Stdout) > programsecret.MaxStreamBytes || len(res.Stderr) > programsecret.MaxStreamBytes {
		t.Fatalf("stream exceeded cap: stdout=%d stderr=%d", len(res.Stdout), len(res.Stderr))
	}
	if strings.Contains(res.Stdout, "ghp_012345") {
		t.Fatalf("split secret leaked in stdout")
	}
}

func TestExecuteBashProgramCancellationKillsProcessTree(t *testing.T) {
	bashPath, err := ResolveProgramBashBinary("")
	if err != nil {
		t.Fatalf("bash missing: %v", err)
	}
	dir := makeProgramTempDir(t)
	pidFile := filepath.Join(dir, "child.pid")

	ctx, cancel := context.WithCancel(context.Background())
	script := fmt.Sprintf(`sleep 60 &
echo $! > %q
wait
`, pidFile)

	done := make(chan programExecResult, 1)
	go func() {
		done <- ExecuteBashProgram(ctx, bashPath, dir, script, nil)
	}()

	// Wait until the grandchild sleep PID is written.
	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(data))); pErr == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatalf("grandchild sleep did not start in time")
	}

	cancel()
	res := <-done
	if res.TerminatedNormally || res.ExitCode != nil {
		t.Fatalf("expected cancelled abnormal termination with nil exitcode, got %+v", res)
	}
	if res.AbnormalReason != "cancelled" {
		t.Fatalf("expected reason=cancelled, got %q", res.AbnormalReason)
	}

	// Verify grandchild process is no longer alive.
	checkDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(checkDeadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			return // dead!
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild process %d survived process-tree cancellation", childPID)
}

func TestExecuteBashProgramTimeoutAndSignalNullExitCode(t *testing.T) {
	bashPath, err := ResolveProgramBashBinary("")
	if err != nil {
		t.Fatalf("bash missing: %v", err)
	}
	dir := makeProgramTempDir(t)

	// Timeout case
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res := ExecuteBashProgram(ctx, bashPath, dir, "sleep 10", nil)
	if res.TerminatedNormally || res.ExitCode != nil || res.AbnormalReason != "timed_out" {
		t.Fatalf("expected timed_out with nil exitcode, got %+v", res)
	}

	// Self-killed by signal case
	sigRes := ExecuteBashProgram(context.Background(), bashPath, dir, "kill -9 $$", nil)
	if sigRes.TerminatedNormally || sigRes.ExitCode != nil {
		t.Fatalf("expected signaled termination with nil exitcode, got %+v", sigRes)
	}
	if !strings.HasPrefix(sigRes.AbnormalReason, "killed_by_signal_") {
		t.Fatalf("unexpected signal reason: %q", sigRes.AbnormalReason)
	}
}

func TestPrepareProgramWorktreeIsolationAndNonGitFailClosed(t *testing.T) {
	bashPath, err := ResolveProgramBashBinary("")
	if err != nil {
		t.Fatalf("bash missing: %v", err)
	}

	// Non-git directory MUST fail closed and never fall back to in_place.
	nonGitDir := makeProgramTempDir(t)
	if _, _, err := prepareProgramWorktree(context.Background(), nonGitDir, ""); err == nil {
		t.Fatalf("expected non-git dir in worktree mode to fail closed")
	}

	// Real git repository -> isolated worktree execution does not mutate main working tree.
	repoDir := makeProgramTempDir(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("clean"), 0o600); err != nil {
		t.Fatalf("write base: %v", err)
	}
	runGit("add", "base.txt")
	runGit("commit", "-m", "init")

	wtDir, cleanup, err := prepareProgramWorktree(context.Background(), repoDir, "")
	if err != nil {
		t.Fatalf("prepareProgramWorktree: %v", err)
	}
	res := ExecuteBashProgram(context.Background(), bashPath, wtDir, "echo mutated > wt-only.txt && cat base.txt", nil)
	cleanup()

	if !res.TerminatedNormally || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("worktree bash failed: %+v", res)
	}
	if strings.TrimSpace(res.Stdout) != "clean" {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "wt-only.txt")); !os.IsNotExist(err) {
		t.Fatalf("worktree write leaked into main repo directory")
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatalf("worktree dir was not cleaned up: %s", wtDir)
	}
}
