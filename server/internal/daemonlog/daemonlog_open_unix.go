//go:build unix

package daemonlog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// openOwnedLogFile opens one of the writer's dated files for append. It
// refuses symlinks (O_NOFOLLOW), non-regular files and files owned by another
// user, then narrows the mode to owner-only so a file created by an older,
// looser build is private again as soon as the fixed daemon appends to it.
// Only the exact path the writer computed is touched; no directory scan and
// no recursive chmod.
func openOwnedLogFile(path string) (io.WriteCloser, error) {
	if !OwnedFilePattern.MatchString(filepath.Base(path)) {
		return nil, fmt.Errorf("daemonlog: refusing non-owned log name %q", filepath.Base(path))
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("daemonlog: %s is not a regular file", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		_ = f.Close()
		return nil, fmt.Errorf("daemonlog: %s is owned by another user", path)
	}
	if info.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}
