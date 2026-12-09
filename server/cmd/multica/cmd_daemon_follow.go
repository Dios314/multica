package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The daemon writes each local day to its own daemon-YYYY-MM-DD.log and never
// renames it, so a follower pinned to one path would go silent at midnight.
// tailAndFollow re-resolves the newest dated file in the same directory and
// switches to it when the clock rolls over or a stale legacy daemon.log is
// being followed after an upgrade.
const daemonLogFollowPoll = 500 * time.Millisecond

const daemonLogDateLayout = "2006-01-02"

func isDatedDaemonLogName(name string) bool {
	prefix, suffix := "daemon-", ".log"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return false
	}
	date := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
	if len(date) != len(daemonLogDateLayout) {
		return false
	}
	_, err := time.Parse(daemonLogDateLayout, date)
	return err == nil
}

// newerDatedDaemonLog returns the file the follower should read on the next
// tick. It only moves forward: a deleted or older archive never steals the
// tail, and a clock jump backwards leaves the reader on the file it has.
func newerDatedDaemonLog(current string) string {
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(current), "daemon-????-??-??.log"))
	if err != nil || len(matches) == 0 {
		return current
	}
	sort.Strings(matches)
	newest := matches[len(matches)-1]
	if !isDatedDaemonLogName(filepath.Base(current)) {
		return newest
	}
	if filepath.Base(newest) > filepath.Base(current) {
		return newest
	}
	return current
}

// openTail opens path and positions it at the start of the last lines lines.
// The reverse scan avoids reading a whole day file into memory just to show
// its tail.
func openTail(path string, lines int) (*os.File, error) {
	f, err := openDaemonLogFollow(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := fi.Size()
	var tailStart int64
	if lines <= 0 {
		tailStart = size
	}
	if size > 0 && lines > 0 {
		scanBuf := make([]byte, 8192)
		nlCount := 0
		pos := size
	scan:
		for pos > 0 {
			chunk := int64(len(scanBuf))
			if chunk > pos {
				chunk = pos
			}
			pos -= chunk
			if _, err := f.ReadAt(scanBuf[:chunk], pos); err != nil {
				f.Close()
				return nil, err
			}
			for i := chunk - 1; i >= 0; i-- {
				if scanBuf[i] == '\n' {
					nlCount++
					if nlCount > lines {
						tailStart = pos + i + 1
						break scan
					}
				}
			}
		}
	}
	if _, err := f.Seek(tailStart, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// tailAndFollow streams the last lines of path and, when follow is set, keeps
// streaming appends until ctx is cancelled. A new dated file for the next day
// is picked up automatically; the whole new file is printed because none of it
// has been shown yet.
func tailAndFollow(ctx context.Context, path string, lines int, follow bool, out io.Writer, poll time.Duration) error {
	f, err := openTail(path, lines)
	if err != nil {
		return err
	}
	stream := func() error {
		if _, err := io.Copy(out, f); err != nil {
			return err
		}
		return nil
	}
	if err := stream(); err != nil {
		f.Close()
		return err
	}
	if !follow {
		return f.Close()
	}
	defer func() { f.Close() }()

	current := path
	offset, _ := f.Seek(0, io.SeekCurrent)
	buf := make([]byte, 32*1024)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		if next := newerDatedDaemonLog(current); next != current {
			nf, err := openDaemonLogFollow(next)
			if err == nil {
				// Appends to the old file between the last poll and the date
				// switch belong before the new day; drain them before moving
				// on so the follower never loses the previous day's tail.
				if _, err := io.Copy(out, f); err != nil {
					nf.Close()
					return err
				}
				f.Close()
				f = nf
				current = next
				offset = 0
				fmt.Fprintf(os.Stderr, "Switched to %s\n", next)
			}
		}

		// Rotation at a fixed path (legacy daemon.log) shows up as a smaller
		// file: reopen by name and replay it from the start.
		if fi, statErr := os.Stat(current); statErr == nil && fi.Size() < offset {
			if nf, reopenErr := openDaemonLogFollow(current); reopenErr == nil {
				f.Close()
				f = nf
				offset = 0
			}
		}

		n, readErr := f.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			offset += int64(n)
		}
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
	}
}
