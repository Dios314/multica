package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func readPiProbeCommand(t *testing.T, r *bufio.Reader) map[string]string {
	t.Helper()
	line, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read probe command: %v", err)
	}
	var cmd map[string]string
	if err := json.Unmarshal(line, &cmd); err != nil {
		t.Fatalf("decode probe command %q: %v", line, err)
	}
	return cmd
}

// TestPiSupplementProbeRoundTrip pins the wire contract: the probe is a
// get_state request on the RPC channel, correlated by id, answered by a
// response frame. It must be repeatable because the daemon re-probes on every
// interval while the run stays silent.
func TestPiSupplementProbeRoundTrip(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	s := newPiSupplementSession(w)
	s.observe([]byte(`{"type":"agent_start"}`))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	reader := bufio.NewReader(r)
	for i := 1; i <= 2; i++ {
		result := make(chan error, 1)
		go func() { result <- s.probe(ctx) }()

		cmd := readPiProbeCommand(t, reader)
		if cmd["type"] != "get_state" {
			t.Fatalf("probe command type = %q, want get_state", cmd["type"])
		}
		if want := fmt.Sprintf("probe-%d", i); cmd["id"] != want {
			t.Fatalf("probe id = %q, want %q", cmd["id"], want)
		}
		s.observe([]byte(`{"type":"response","id":"` + cmd["id"] + `","command":"get_state","success":true}`))
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("successful get_state reported as failed: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("probe did not resolve after its response")
		}
	}
}

func TestPiSupplementProbeRejectedResponseFails(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	s := newPiSupplementSession(w)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- s.probe(ctx) }()

	cmd := readPiProbeCommand(t, bufio.NewReader(r))
	s.observe([]byte(`{"type":"response","id":"` + cmd["id"] + `","command":"get_state","success":false,"error":"busy"}`))
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("probe error = %v, want the rejected get_state reason", err)
		}
	case <-ctx.Done():
		t.Fatal("probe did not resolve after its rejection")
	}
}

// TestPiSupplementProbeHonorsContext keeps a wedged RPC loop attributable: the
// daemon bounds the call, so the probe must return when its context expires
// instead of blocking the watchdog forever.
func TestPiSupplementProbeHonorsContext(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	s := newPiSupplementSession(w)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- s.probe(ctx) }()
	_ = readPiProbeCommand(t, bufio.NewReader(r))

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("probe without a response reported success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe ignored its context deadline")
	}
}

func TestPiSupplementProbeFailsAfterRunEnded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(*piSupplementSession)
	}{
		{name: "stopped", finish: func(s *piSupplementSession) { s.stop() }},
		{name: "settled", finish: func(s *piSupplementSession) {
			s.observe([]byte(`{"type":"agent_settled"}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			s := newPiSupplementSession(w)
			s.observe([]byte(`{"type":"agent_start"}`))
			tc.finish(s)

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := s.probe(ctx); err == nil {
				t.Fatal("probe succeeded after the run ended")
			}
		})
	}
}

// TestPiSupplementProbeLateResponseIsDiscarded makes sure a response that
// arrives after the daemon gave up cannot block the stdout reader.
func TestPiSupplementProbeLateResponseIsDiscarded(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	s := newPiSupplementSession(w)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- s.probe(ctx) }()
	cmd := readPiProbeCommand(t, bufio.NewReader(r))
	select {
	case <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("probe ignored its context deadline")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.observe([]byte(`{"type":"response","id":"` + cmd["id"] + `","command":"get_state","success":true}`))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("late probe response blocked the reader")
	}
}
