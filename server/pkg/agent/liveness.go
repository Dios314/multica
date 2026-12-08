package agent

import (
	"context"
	"time"
)

// ProbeFunc reports whether a running backend still answers its in-session
// control protocol. A nil error means the runtime responded; any other error
// is one failed probe. The daemon bounds each call with its probe interval, so
// an implementation that blocks past that deadline is treated as failed.
type ProbeFunc func(context.Context) error

// LivenessProfile is the daemon-side watchdog policy for one execution.
//
// The fields answer different questions and are deliberately not collapsed:
//
//   - FirstEvent bounds the wait for the run's first message. A runtime that
//     never starts producing is wedged no matter what its process table says.
//   - Silent is the no-progress budget: how long a turn may go without a new
//     message. It bounds event progress, so a responsive control protocol
//     cannot keep a deadlocked agent loop alive past it.
//   - NoProbeSilent is the silence signal for a session that offers no Probe.
//     Silence is then the only evidence available, so the budget cannot wait
//     for the daemon-wide window; EffectiveSilent picks the narrower of it and
//     Silent.
//   - Tool is the in-flight-tool budget; it stays larger than Silent because a
//     build or test suite is expected to be silent. A tool that never returns
//     is caught by this budget, which the probe and progress checks cannot see.
//   - ProbeInterval starts the probe loop after that much silence, and
//     ProbeFailures consecutive failures decide the runtime is wedged. This
//     gives a sharper verdict when the control protocol stops answering; it
//     never extends the no-progress budget.
type LivenessProfile struct {
	FirstEvent    time.Duration
	Silent        time.Duration
	NoProbeSilent time.Duration
	Tool          time.Duration
	ProbeInterval time.Duration
	ProbeFailures int
}

// LivenessOptions carries daemon-wide settings into LivenessProfileFor.
type LivenessOptions struct {
	FirstEvent     time.Duration
	Silent         time.Duration
	OpenCodeSilent time.Duration
	Tool           time.Duration
	// NoProgressSilent narrows the no-event budget for Pi and DSH. The
	// daemon-wide Silent defaults to the idle window (2h), which is tolerable
	// only while the turn demonstrably advances; these runtimes can sit on a
	// deadlocked agent loop that keeps answering its control protocol, and
	// print mode and the DSH bridge have no probe at all. The probe loop only
	// ends an unresponsive runtime earlier; it never extends this budget.
	NoProgressSilent time.Duration
	// ShortTool narrows the in-flight-tool budget for Pi and DSH. Their
	// protocol keeps answering get_state while an MCP or shell tool call never
	// returns, so neither the probe loop nor the progress budget sees that hang;
	// the tool budget is the only bound on it. The daemon-wide Tool defaults
	// to the idle window (2h) and would hide the failure for an entire run.
	ShortTool     time.Duration
	ProbeInterval time.Duration
	ProbeFailures int
}

// LivenessProfileFor resolves the watchdog policy for provider. A zero Silent
// means the operator disabled the whole watchdog suite, so every derived
// budget is disabled too, including per-provider overrides.
//
// Provider-specific budgets only ever narrow the daemon-wide value. Pi and DSH
// both speak an in-session protocol, but only Pi's RPC mode implements Probe:
// print mode and the DSH bridge have no protocol-level check, so silence is
// their only signal. Their no-progress budget therefore applies with or
// without a probe — a runtime that answers every probe while its turn never
// advances is exactly the false hang this budget exists to end. OpenCode and
// CodeArts stream model output incrementally, so their silence signal is
// stronger and keeps its historical shorter window.
func LivenessProfileFor(provider string, opts LivenessOptions) LivenessProfile {
	if opts.Silent <= 0 {
		return LivenessProfile{}
	}
	profile := LivenessProfile{
		FirstEvent:    opts.FirstEvent,
		Silent:        opts.Silent,
		NoProbeSilent: opts.Silent,
		Tool:          opts.Tool,
		ProbeInterval: opts.ProbeInterval,
		ProbeFailures: opts.ProbeFailures,
	}
	switch provider {
	case "opencode", "codearts":
		profile.Silent = narrowerBudget(profile.Silent, opts.OpenCodeSilent)
		profile.NoProbeSilent = profile.Silent
	case "pi", "dsh":
		// Silence alone is weak evidence for these runtimes (a model may think
		// for minutes), so the probe loop supplies an earlier verdict when Pi's
		// RPC control protocol is available. It never extends the budget: a
		// loop that answers every probe while waiting on a tool result that
		// will never arrive makes no progress, and only this budget ends it.
		profile.Silent = narrowerBudget(profile.Silent, opts.NoProgressSilent)
		profile.NoProbeSilent = profile.Silent
		// A tool in flight is silent by design, but a tool that never returns
		// while the control loop stays responsive is exactly the hang neither
		// probes nor silence can see; cap it at the provider tool budget.
		profile.Tool = narrowerBudget(profile.Tool, opts.ShortTool)
	}
	return profile
}

// EffectiveSilent picks the silence budget for a session that may or may not
// offer an active probe. A probe-capable session uses Silent: failed probes
// decide an earlier verdict, but a successful probe is no evidence that the
// turn is advancing. A session without a probe uses the narrower of Silent and
// NoProbeSilent because silence is then the only signal it has.
func (p LivenessProfile) EffectiveSilent(hasProbe bool) time.Duration {
	if hasProbe || p.NoProbeSilent <= 0 {
		return p.Silent
	}
	return narrowerBudget(p.Silent, p.NoProbeSilent)
}

func narrowerBudget(base, candidate time.Duration) time.Duration {
	if candidate <= 0 || candidate >= base {
		return base
	}
	return candidate
}
