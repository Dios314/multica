package agent

import (
	"testing"
	"time"
)

// TestLivenessProfileFor pins the registry matrix: which provider gets which
// budget, and that a provider-specific budget only ever narrows the daemon-wide
// one. The Pi/DSH entries are the load-bearing ones — without them those
// runtimes keep the multi-hour daemon default and their short budgets are dead
// configuration.
func TestLivenessProfileFor(t *testing.T) {
	opts := LivenessOptions{
		FirstEvent:       5 * time.Minute,
		Silent:           2 * time.Hour,
		NoProgressSilent: 5 * time.Minute,
		OpenCodeSilent:   10 * time.Minute,
		Tool:             2 * time.Hour,
		ShortTool:        10 * time.Minute,
		ProbeInterval:    30 * time.Second,
		ProbeFailures:    3,
	}
	daemonWide := LivenessProfile{
		FirstEvent:    opts.FirstEvent,
		Silent:        opts.Silent,
		NoProbeSilent: opts.Silent,
		Tool:          opts.Tool,
		ProbeInterval: opts.ProbeInterval,
		ProbeFailures: opts.ProbeFailures,
	}
	tests := []struct {
		name     string
		provider string
		want     LivenessProfile
	}{
		{
			name:     "unlisted provider keeps daemon-wide budgets",
			provider: "claude",
			want:     daemonWide,
		},
		{
			name:     "opencode narrows silence to its streaming window",
			provider: "opencode",
			want: func() LivenessProfile {
				p := daemonWide
				p.Silent = opts.OpenCodeSilent
				p.NoProbeSilent = opts.OpenCodeSilent
				return p
			}(),
		},
		{
			name:     "codearts shares opencode's streaming window",
			provider: "codearts",
			want: func() LivenessProfile {
				p := daemonWide
				p.Silent = opts.OpenCodeSilent
				p.NoProbeSilent = opts.OpenCodeSilent
				return p
			}(),
		},
		{
			name:     "pi registers first event, short silence and short tool budget",
			provider: "pi",
			want: func() LivenessProfile {
				p := daemonWide
				p.Silent = opts.NoProgressSilent
				p.NoProbeSilent = opts.NoProgressSilent
				p.Tool = opts.ShortTool
				return p
			}(),
		},
		{
			name:     "dsh shares pi's watchdog policy",
			provider: "dsh",
			want: func() LivenessProfile {
				p := daemonWide
				p.Silent = opts.NoProgressSilent
				p.NoProbeSilent = opts.NoProgressSilent
				p.Tool = opts.ShortTool
				return p
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LivenessProfileFor(tt.provider, opts); got != tt.want {
				t.Fatalf("LivenessProfileFor(%q) = %+v, want %+v", tt.provider, got, tt.want)
			}
		})
	}
}

// TestLivenessProfileForZeroSilentDisablesSuite keeps MULTICA_AGENT_IDLE_WATCHDOG=0
// authoritative: no provider override may re-enable any budget.
func TestLivenessProfileForZeroSilentDisablesSuite(t *testing.T) {
	opts := LivenessOptions{
		FirstEvent:       time.Minute,
		Silent:           0,
		NoProgressSilent: time.Minute,
		OpenCodeSilent:   time.Minute,
		Tool:             time.Hour,
		ShortTool:        time.Minute,
		ProbeInterval:    time.Second,
		ProbeFailures:    1,
	}
	for _, provider := range []string{"", "pi", "dsh", "opencode", "codearts", "claude"} {
		if got := LivenessProfileFor(provider, opts); got != (LivenessProfile{}) {
			t.Fatalf("LivenessProfileFor(%q, silent=0) = %+v, want disabled profile", provider, got)
		}
	}
}

// TestLivenessProfileForNeverWidens checks the narrowing invariant in the other
// direction: an override larger than the daemon-wide budget must not extend it.
func TestLivenessProfileForNeverWidens(t *testing.T) {
	opts := LivenessOptions{
		Silent:           2 * time.Minute,
		NoProgressSilent: time.Hour,
		OpenCodeSilent:   time.Hour,
		Tool:             5 * time.Minute,
		ShortTool:        time.Hour,
	}
	pi := LivenessProfileFor("pi", opts)
	if pi.Silent != opts.Silent || pi.NoProbeSilent != opts.Silent {
		t.Fatalf("pi silence widened past the daemon budget: %+v", pi)
	}
	if pi.Tool != opts.Tool {
		t.Fatalf("pi tool budget widened past the daemon budget: %s", pi.Tool)
	}
	opencode := LivenessProfileFor("opencode", opts)
	if opencode.Silent != opts.Silent {
		t.Fatalf("opencode silence widened past the daemon budget: %s", opencode.Silent)
	}
	// A zero override must not zero a budget that the daemon-wide value set.
	zeroed := LivenessProfileFor("pi", LivenessOptions{Silent: time.Hour, Tool: time.Hour})
	if zeroed.Silent != time.Hour || zeroed.NoProbeSilent != time.Hour || zeroed.Tool != time.Hour {
		t.Fatalf("zero overrides changed daemon-wide budgets: %+v", zeroed)
	}
}

func TestEffectiveSilent(t *testing.T) {
	tests := []struct {
		name     string
		profile  LivenessProfile
		hasProbe bool
		want     time.Duration
	}{
		{
			name:     "probe capable session uses the progress budget",
			profile:  LivenessProfile{Silent: 2 * time.Hour, NoProbeSilent: 5 * time.Minute},
			hasProbe: true,
			want:     2 * time.Hour,
		},
		{
			name:     "session without a probe narrows to the no-probe budget",
			profile:  LivenessProfile{Silent: 2 * time.Hour, NoProbeSilent: 5 * time.Minute},
			hasProbe: false,
			want:     5 * time.Minute,
		},
		{
			name:     "no shortened budget keeps the daemon-wide budget",
			profile:  LivenessProfile{Silent: time.Hour},
			hasProbe: false,
			want:     time.Hour,
		},
		{
			name:     "disabled profile has no silence budget",
			profile:  LivenessProfile{},
			hasProbe: false,
			want:     0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.profile.EffectiveSilent(tt.hasProbe); got != tt.want {
				t.Fatalf("EffectiveSilent(%v) = %s, want %s", tt.hasProbe, got, tt.want)
			}
		})
	}
}
