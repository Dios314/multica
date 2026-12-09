//go:build !unix

package daemonlog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// openOwnedLogFile is the non-Unix fallback. It refuses symlinks, non-regular
// files and foreign log names, but there are no POSIX permission bits to
// narrow here.
func openOwnedLogFile(path string) (io.WriteCloser, error) {
	if !OwnedFilePattern.MatchString(filepath.Base(path)) {
		return nil, fmt.Errorf("daemonlog: refusing non-owned log name %q", filepath.Base(path))
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("daemonlog: refusing symlink %s", path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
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
	return f, nil
}
