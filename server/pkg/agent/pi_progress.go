package agent

import (
	"encoding/json"
	"hash/fnv"
	"strings"
)

// piToolProgress converts Pi's tool_execution_update stream into activity-only
// progress signals.
//
// Pi publishes an update whenever a tool produces output (its bash tool
// throttles to one per 100ms). Without this translation the daemon sees only
// tool_use and tool_result, so a legitimately working tool looks silent for its
// whole run and can be force-stopped by the in-flight tool budget.
//
// Pi's bash tool truncates the partial snapshot to the last 2000 lines / 51200
// bytes and marks the result with details.truncation, which carries the true
// cumulative totalLines and totalBytes. Once the window is full, output that
// repeats identical lines leaves the visible tail text unchanged, so the text
// digest alone would stop proving new work while the tool is still producing
// it. A strictly increasing cumulative counter is Pi's own evidence of new
// output and is accepted only in the truncated case; before truncation the
// growing text already proves it.
//
// Only a call that is currently in flight can produce progress, and only with
// new evidence: changed text or a truncation counter that exceeds its own
// historical maximum. The counters are tracked independently so a snapshot
// that trades one counter down while the other grows cannot lower the first
// counter's baseline and make its old value look new again. Snapshots whose
// cumulative fields are absent, negative or all zero carry no sourced evidence
// and are ignored. Re-sent snapshots, empty snapshots and updates that arrive
// after the tool ended carry no new work; treating them as progress would let
// a stuck tool renew its own silence budget. The tracker keeps only a digest
// and counters, never the text itself.
type piToolProgress struct {
	active map[string]struct{}
	last   map[string]piProgressMark
}

type piProgressMark struct {
	haveText   bool
	textDigest uint64
	haveTotals bool
	totalBytes int64
	totalLines int64
}

func newPiToolProgress() *piToolProgress {
	return &piToolProgress{
		active: make(map[string]struct{}),
		last:   make(map[string]piProgressMark),
	}
}

// reset discards all per-call state at a turn boundary so a call ID reused by
// a later turn cannot inherit the previous turn's digest or counters.
func (p *piToolProgress) reset() {
	p.active = make(map[string]struct{})
	p.last = make(map[string]piProgressMark)
}

func (p *piToolProgress) start(callID string) {
	if callID == "" {
		return
	}
	p.active[callID] = struct{}{}
	delete(p.last, callID)
}

func (p *piToolProgress) end(callID string) {
	delete(p.active, callID)
	delete(p.last, callID)
}

// observe reports whether evt proves new tool output for an in-flight call.
func (p *piToolProgress) observe(evt *piStreamEvent) bool {
	callID := evt.ToolCallID
	if callID == "" {
		return false
	}
	if _, ok := p.active[callID]; !ok {
		return false
	}
	mark := p.last[callID]
	changed := false

	if text := piPartialResultText(evt.PartialResult); text != "" {
		digest := piProgressDigest(text)
		if !mark.haveText || digest != mark.textDigest {
			mark.haveText = true
			mark.textDigest = digest
			changed = true
		}
	}

	if totals, ok := piTruncationTotals(evt.PartialResult); ok {
		if !mark.haveTotals {
			mark.haveTotals = true
			mark.totalBytes = totals.bytes
			mark.totalLines = totals.lines
			changed = true
		} else {
			// Each counter keeps its own maximum: a snapshot that regresses
			// one field while growing the other must not lower the regressed
			// field's baseline.
			if totals.bytes > mark.totalBytes {
				mark.totalBytes = totals.bytes
				changed = true
			}
			if totals.lines > mark.totalLines {
				mark.totalLines = totals.lines
				changed = true
			}
		}
	}

	if !changed {
		return false
	}
	p.last[callID] = mark
	return true
}

// piPartialResultText extracts the text a tool has accumulated so far. Pi's
// bash tool publishes {content:[{type:"text",text:"..."}],details:{...}};
// empty updates and non-text blocks contribute nothing.
func piPartialResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var partial struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &partial); err != nil {
		return ""
	}
	var b strings.Builder
	for _, block := range partial.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}

func piProgressDigest(text string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(text))
	return h.Sum64()
}

type piProgressTotals struct {
	bytes int64
	lines int64
}

// piTruncationTotals reads Pi's cumulative output counters, which are present
// only after the bash tool's snapshot window is exceeded. The windowed
// outputBytes/outputLines describe the retained tail and stay constant while
// identical output repeats, so only the total counters are progress evidence.
// A snapshot that claims truncation without usable counters — fields absent,
// negative, or both zero — returns false: it cannot establish or extend a
// baseline.
func piTruncationTotals(raw json.RawMessage) (piProgressTotals, bool) {
	if len(raw) == 0 {
		return piProgressTotals{}, false
	}
	var partial struct {
		Details struct {
			Truncation *struct {
				Truncated  *bool  `json:"truncated"`
				TotalBytes *int64 `json:"totalBytes"`
				TotalLines *int64 `json:"totalLines"`
			} `json:"truncation"`
		} `json:"details"`
	}
	if err := json.Unmarshal(raw, &partial); err != nil {
		return piProgressTotals{}, false
	}
	tr := partial.Details.Truncation
	if tr == nil || tr.Truncated == nil || !*tr.Truncated {
		return piProgressTotals{}, false
	}
	if tr.TotalBytes == nil || tr.TotalLines == nil {
		return piProgressTotals{}, false
	}
	if *tr.TotalBytes < 0 || *tr.TotalLines < 0 {
		return piProgressTotals{}, false
	}
	if *tr.TotalBytes == 0 && *tr.TotalLines == 0 {
		return piProgressTotals{}, false
	}
	return piProgressTotals{bytes: *tr.TotalBytes, lines: *tr.TotalLines}, true
}
