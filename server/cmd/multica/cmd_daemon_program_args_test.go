package main

import (
	"slices"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type daemonFlagSnapshot struct {
	value   string
	changed bool
	slice   []string
	isSlice bool
}

func snapshotDaemonFlags(cmd *cobra.Command) map[string]daemonFlagSnapshot {
	out := make(map[string]daemonFlagSnapshot)
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		snap := daemonFlagSnapshot{value: f.Value.String(), changed: f.Changed}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			snap.isSlice = true
			snap.slice = append([]string(nil), sv.GetSlice()...)
		}
		out[f.Name] = snap
	})
	return out
}

func restoreDaemonFlags(cmd *cobra.Command, snap map[string]daemonFlagSnapshot) {
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		saved, ok := snap[f.Name]
		if !ok {
			return
		}
		if saved.isSlice {
			if sv, isSlice := f.Value.(pflag.SliceValue); isSlice {
				_ = sv.Replace(saved.slice)
			}
		} else {
			_ = f.Value.Set(saved.value)
		}
		f.Changed = saved.changed
	})
}

// A background start/restart must hand the foreground child the same Program
// execution authorization; dropping it silently unregisters approved directories.
func TestBuildDaemonStartArgsForwardsProgramFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{"start", daemonStartCmd},
		{"restart", daemonRestartCmd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := snapshotDaemonFlags(tc.cmd)
			t.Cleanup(func() { restoreDaemonFlags(tc.cmd, snap) })

			for _, set := range [][2]string{
				{"program-dir", "/srv/prog-a"},
				{"program-dir", "/srv/prog-b"},
				{"program-visibility", "public"},
				{"program-shared-with", "11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222"},
				{"program-bash-path", "/usr/bin/bash"},
			} {
				if err := tc.cmd.Flags().Set(set[0], set[1]); err != nil {
					t.Fatalf("set %s: %v", set[0], err)
				}
			}

			args := buildDaemonStartArgs(tc.cmd)

			if len(args) < 3 || args[0] != "daemon" || args[1] != "start" || args[2] != "--foreground" {
				t.Fatalf("unexpected child command prefix: %v", args)
			}
			for _, want := range []string{
				"--program-dir", "/srv/prog-a",
				"/srv/prog-b",
				"--program-visibility", "public",
				"--program-shared-with", "11111111-1111-1111-1111-111111111111",
				"22222222-2222-2222-2222-222222222222",
				"--program-bash-path", "/usr/bin/bash",
			} {
				if !slices.Contains(args, want) {
					t.Fatalf("%s: missing %q in forwarded args %v", tc.name, want, args)
				}
			}
			if got := countDaemonFlagOccurrences(args, "--program-dir"); got != 2 {
				t.Fatalf("%s: expected both program dirs forwarded, got %d in %v", tc.name, got, args)
			}
			if got := countDaemonFlagOccurrences(args, "--program-shared-with"); got != 2 {
				t.Fatalf("%s: expected both shared principals forwarded, got %d in %v", tc.name, got, args)
			}
		})
	}
}

func TestBuildDaemonStartArgsOmitsUnsetProgramFlags(t *testing.T) {
	snap := snapshotDaemonFlags(daemonStartCmd)
	t.Cleanup(func() { restoreDaemonFlags(daemonStartCmd, snap) })

	args := buildDaemonStartArgs(daemonStartCmd)
	for _, flag := range []string{"--program-dir", "--program-visibility", "--program-shared-with", "--program-bash-path"} {
		if slices.Contains(args, flag) {
			t.Fatalf("unset %s must not be forwarded: %v", flag, args)
		}
	}
}

func countDaemonFlagOccurrences(args []string, flag string) int {
	n := 0
	for _, a := range args {
		if a == flag {
			n++
		}
	}
	return n
}
