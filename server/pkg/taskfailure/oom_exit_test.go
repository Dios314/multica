package taskfailure

import "testing"

// TestClassifyOOMExit pins the OOM rule. The daemon never causes 137 itself —
// its own force stop is classified from the watchdog verdict, not from error
// text — so any of these strings reaching Classify is the host or the runtime
// running out of memory.
func TestClassifyOOMExit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
	}{
		{"v8 heap", "FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory"},
		{"bash oom", "bash: fork: Cannot allocate memory"},
		{"kernel oom kill", "signal: killed (exit status 137)"},
		{"docker exit 137", "container exited with exit code 137"},
		{"oom killer", "Process 1234 was killed by the OOM killer"},
		{"c++ bad alloc", "terminate called after throwing an instance of 'std::bad_alloc'"},
		{"windows heap", "The process terminated with exception code 0xC0000017"},
		{"windows commit limit", "-1073741670 (0xC000009A)"},
		{"decimal insufficient resources", "Exit code: 3221225626"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.in); got != ReasonOOMExit {
				t.Fatalf("Classify(%q) = %q, want %q", tc.in, got, ReasonOOMExit)
			}
		})
	}
}

// TestOOMExitIsPlatformSide keeps the operator response distinct from a
// provider failure: the fix is host capacity, not retrying the agent.
func TestOOMExitIsPlatformSide(t *testing.T) {
	t.Parallel()

	if ReasonOOMExit.IsAgentError() {
		t.Fatal("oom_exit must classify as platform-side host exhaustion, not an agent error")
	}
}

// TestNewLivenessReasonsAreCanonical guards the registry shape the failure
// dashboards and client fixtures depend on.
func TestNewLivenessReasonsAreCanonical(t *testing.T) {
	t.Parallel()

	want := []Reason{
		ReasonProbeTimeout,
		ReasonToolWatchdog,
		ReasonTerminalHandoffTimeout,
		ReasonOOMExit,
		ReasonProcessCleanupUnconfirmed,
	}
	have := make(map[Reason]bool, len(allReasons))
	for _, r := range allReasons {
		have[r] = true
	}
	for _, r := range want {
		if !have[r] {
			t.Fatalf("reason %q missing from allReasons", r)
		}
	}
	if ReasonToolWatchdog == ReasonIdleWatchdog {
		t.Fatal("tool_watchdog must stay distinguishable from idle_watchdog")
	}
	if ReasonProbeTimeout == ReasonIdleWatchdog {
		t.Fatal("probe_timeout must stay distinguishable from idle_watchdog")
	}
}
