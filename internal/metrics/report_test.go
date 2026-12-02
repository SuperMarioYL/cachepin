package metrics

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SuperMarioYL/cachepin/internal/openai"
	"github.com/SuperMarioYL/cachepin/internal/session"
)

func mj(role, content string) openai.Message {
	b, _ := json.Marshal(content)
	return openai.Message{Role: role, Content: b}
}

// ndjsonFor reports turn through a Reporter with a fixed clock and returns the
// raw NDJSON line plus its decoded field map. The clock is pinned so two turns
// differ only by their per-turn fields, not by timestamp.
func ndjsonFor(t *testing.T, turn session.Turn) (string, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	r := NewReporter(nil, &buf)
	r.now = func() time.Time { return time.Unix(1750000000, 0).UTC() }
	if err := r.Report(turn); err != nil {
		t.Fatalf("Report: %v", err)
	}
	line := strings.TrimSpace(buf.String())
	var rec map[string]any
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("parse ndjson %q: %v", line, err)
	}
	return line, rec
}

// keySet returns the set of top-level keys in a decoded NDJSON record.
func keySet(m map[string]any) map[string]struct{} {
	out := make(map[string]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

// TestNDJSONLayoutCoordinatesAtZero covers m4 at the serialization layer: a
// divergence whose coordinates land at 0 (byte 0 / msg[0]) must emit
// layout_byte_offset:0 and layout_msg_index:0, not drop them via omitempty.
func TestNDJSONLayoutCoordinatesAtZero(t *testing.T) {
	turn := session.Turn{
		TurnNum: 2,
		Layout: openai.LayoutDiff{
			Diverged:     true,
			ByteOffset:   0,
			MessageIndex: 0,
			Field:        "content",
		},
	}
	_, rec := ndjsonFor(t, turn)

	if v, ok := rec["layout_byte_offset"]; !ok {
		t.Error("layout_byte_offset omitted at offset 0 (omitempty regressed)")
	} else if v.(float64) != 0 {
		t.Errorf("layout_byte_offset = %v, want 0", v)
	}
	if v, ok := rec["layout_msg_index"]; !ok {
		t.Error("layout_msg_index omitted at msg[0] (omitempty regressed)")
	} else if v.(float64) != 0 {
		t.Errorf("layout_msg_index = %v, want 0", v)
	}
	if v, ok := rec["layout_diverged"]; !ok || v != true {
		t.Errorf("layout_diverged = %v, want true", v)
	}
}

// TestNDJSONRealDivergenceEmitsCoordinates drives the real tracker through a
// within-session mutation (the system + first-user anchors stay put so the
// session id is stable; the rewrite lands at msg[2]) and asserts the NDJSON
// carries the linter's coordinate fields — they must always be present for a
// real divergence, never dropped by omitempty.
func TestNDJSONRealDivergenceEmitsCoordinates(t *testing.T) {
	tr := session.NewTracker()
	canonical := []openai.Message{mj("system", "s"), mj("user", "anchor"), mj("assistant", "original tool output")}
	tr.Observe(canonical)

	// Rewrite msg[2] (a non-anchor message) — a stable-session divergence.
	turn := tr.Observe([]openai.Message{
		mj("system", "s"), mj("user", "anchor"), mj("assistant", "RE-RENDERED tool output"),
	})
	if !turn.Layout.Diverged {
		t.Fatalf("expected a divergence at msg[2], got %+v", turn.Layout)
	}
	if turn.Layout.MessageIndex != 2 {
		t.Fatalf("MessageIndex = %d, want 2", turn.Layout.MessageIndex)
	}

	_, rec := ndjsonFor(t, turn)
	if v, ok := rec["layout_msg_index"]; !ok {
		t.Error("layout_msg_index omitted for a real divergence")
	} else if v.(float64) != 2 {
		t.Errorf("layout_msg_index = %v, want 2", v)
	}
	if _, ok := rec["layout_byte_offset"]; !ok {
		t.Error("layout_byte_offset omitted; the coordinate field must always be present")
	}
	if v, ok := rec["layout_diverged"]; !ok || v != true {
		t.Errorf("layout_diverged = %v, want true", v)
	}
	if v, ok := rec["layout_field"]; !ok || v == "" {
		t.Errorf("layout_field = %v, want the breaking field name", v)
	}
}

// TestNDJSONNoDivergenceConsistentShape covers m4's consistency goal: the first
// turn (no prior canonical) and a clean turn 2+ must emit identical field
// shapes with the coordinate sentinel at -1. Before the fix the first turn
// omitted layout_msg_index while clean turn 2+ emitted -1.
func TestNDJSONNoDivergenceConsistentShape(t *testing.T) {
	tr := session.NewTracker()
	hist := []openai.Message{mj("system", "s"), mj("user", "u1")}

	first := tr.Observe(hist) // first turn: no prior canonical
	hist = append(hist, mj("assistant", "a1"), mj("user", "u2"))
	clean := tr.Observe(hist) // clean turn 2+: append-only, no divergence

	for _, turn := range []session.Turn{first, clean} {
		if turn.Layout.Diverged {
			t.Errorf("turn %d flagged diverged, want clean", turn.TurnNum)
		}
		if turn.Layout.ByteOffset != -1 || turn.Layout.MessageIndex != -1 {
			t.Errorf("turn %d coords = (%d,%d), want (-1,-1) sentinel",
				turn.TurnNum, turn.Layout.ByteOffset, turn.Layout.MessageIndex)
		}
	}

	j1, r1 := ndjsonFor(t, first)
	j2, r2 := ndjsonFor(t, clean)

	for _, want := range []string{`"layout_diverged":false`, `"layout_byte_offset":-1`, `"layout_msg_index":-1`} {
		if !strings.Contains(j1, want) {
			t.Errorf("first-turn NDJSON missing %s; got %s", want, j1)
		}
		if !strings.Contains(j2, want) {
			t.Errorf("clean-turn NDJSON missing %s; got %s", want, j2)
		}
	}

	// Identical field SET: every key present in one must be present in the other.
	// Values legitimately differ (turn, prev_len, incoming_len, lcp, total_tokens).
	k1, k2 := keySet(r1), keySet(r2)
	if len(k1) != len(k2) {
		t.Errorf("field count differs: first=%d clean=%d\nfirst=%s\nclean=%s", len(k1), len(k2), j1, j2)
	}
	for k := range k1 {
		if _, ok := k2[k]; !ok {
			t.Errorf("first-turn has field %q but clean-turn does not\nfirst=%s\nclean=%s", k, j1, j2)
		}
	}
}

// TestReporterConcurrentWholeLines covers fix-ndjson-truncates-and-races at the
// serialization layer: concurrent per-request goroutines call Report on a shared
// Reporter. Without the v0.4.0 mutex, each Fprintln is one syscall (so lines are
// whole, not mid-line-corrupted) but the kernel serves concurrent writes in
// non-deterministic lock-grab order — here we assert the stronger invariant the
// mutex restores: every emitted line parses as standalone valid JSON (no two
// turns' bytes interleave) and the line count equals the turn count.
func TestReporterConcurrentWholeLines(t *testing.T) {
	var buf bytes.Buffer
	r := NewReporter(nil, &buf)
	r.now = func() time.Time { return time.Unix(1750000000, 0).UTC() }

	const n = 256
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			turn := session.Turn{
				SessionID: fmt.Sprintf("s%d", i),
				TurnNum:   i + 1,
			}
			if err := r.Report(turn); err != nil {
				t.Errorf("Report(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	out := strings.TrimSpace(buf.String())
	if out == "" {
		t.Fatal("no NDJSON emitted")
	}
	lines := strings.Split(out, "\n")
	if len(lines) != n {
		t.Fatalf("got %d lines, want %d (interleaving or lost writes)", len(lines), n)
	}
	for idx, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d not standalone-valid JSON (concurrent writes interleaved): %q\nerr: %v", idx, line, err)
		}
	}
}

// TestNDJSONPinCoverageLostField covers the v0.4.0 pin-coverage surface: a turn
// whose canonical was lost to eviction carries pin_coverage_lost:true, and a
// normal turn omits the field (omitempty) so clean NDJSON stays compact.
func TestNDJSONPinCoverageLostField(t *testing.T) {
	turn := session.Turn{TurnNum: 1}
	_, rec := ndjsonFor(t, turn)
	if _, ok := rec["pin_coverage_lost"]; ok {
		t.Error("pin_coverage_lost should be omitted (omitempty) on a normal turn")
	}

	turn.PinCoverageLost = true
	line, rec := ndjsonFor(t, turn)
	if v, ok := rec["pin_coverage_lost"]; !ok || v != true {
		t.Errorf("pin_coverage_lost = %v ok=%v, want true; line=%s", v, ok, line)
	}
	if !strings.Contains(HumanLine(turn), "WARN: canonical evicted") {
		t.Errorf("human line missing the eviction warning: %q", HumanLine(turn))
	}
}

// TestReportNDJSONSurvivesHumanWriteFailure covers
// fix-ndjson-dropped-on-stdout-failure: Report used to return early on a human
// (stdout) write error before reaching the NDJSON block, so a broken stdout
// pipe (EPIPE — cachepin piped to a process that exits, or a log collector that
// closes the fd) silently dropped every subsequent machine-readable record even
// though the NDJSON sink itself was healthy. With the v0.8.0 decoupling, the
// NDJSON write is attempted regardless of the human sink's outcome.
func TestReportNDJSONSurvivesHumanWriteFailure(t *testing.T) {
	var nd bytes.Buffer
	human := &failingWriter{err: errors.New("broken pipe")}
	r := NewReporter(human, &nd)
	r.now = func() time.Time { return time.Unix(1750000000, 0).UTC() }

	turn := session.Turn{SessionID: "s1", TurnNum: 1}
	if err := r.Report(turn); err == nil {
		t.Fatal("Report: expected an error from the failing human sink, got nil")
	} else if !strings.Contains(err.Error(), "human") {
		t.Errorf("error %q does not mention the human sink", err.Error())
	}

	out := strings.TrimSpace(nd.String())
	if out == "" {
		t.Fatal("NDJSON record dropped when the human sink failed")
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("NDJSON line not valid JSON after a human-write failure: %q (err %v)", out, err)
	}
	if rec["session_id"] != "s1" {
		t.Errorf("NDJSON session_id = %v, want s1", rec["session_id"])
	}
	if rec["turn"] != float64(1) {
		t.Errorf("NDJSON turn = %v, want 1", rec["turn"])
	}
}

// TestReportBothSinkErrorsSurface confirms that when BOTH sinks fail, Report
// still attempted the NDJSON write (did not short-circuit) and returns an error
// covering both sinks.
func TestReportBothSinkErrorsSurface(t *testing.T) {
	human := &failingWriter{err: errors.New("human broken")}
	nd := &failingWriter{err: errors.New("nd broken")}
	r := NewReporter(human, nd)
	r.now = func() time.Time { return time.Unix(1750000000, 0).UTC() }

	err := r.Report(session.Turn{SessionID: "s1", TurnNum: 1})
	if err == nil {
		t.Fatal("Report: expected an error when both sinks fail, got nil")
	}
	if !strings.Contains(err.Error(), "human") || !strings.Contains(err.Error(), "nd") {
		t.Errorf("error %q should mention both sinks", err.Error())
	}
}

// failingWriter is an io.Writer that always errors, simulating a closed stdout
// pipe (EPIPE) when cachepin is piped to a process that exits.
type failingWriter struct{ err error }

func (w *failingWriter) Write(p []byte) (int, error) { return 0, w.err }

// TestHumanLineNeverClaimsFullPrefixOnMutation is the regression test for
// fix-human-line-reports-100-percent-on-mutation (v0.13.0). A mutated turn has
// LCP < PrevLen so its share is strictly below 100%, but HumanLine's "%.0f"
// rounds 99.5-99.99 up to 100% — printing "prefix preserved 100% | ~12k tokens
// reprocessed | MUTATION at msg[199]" on one line. The 199/200 case reproduces
// it exactly; the format must stay whole-percent everywhere else.
func TestHumanLineNeverClaimsFullPrefixOnMutation(t *testing.T) {
	mutated := session.Turn{
		TurnNum: 2, PrevLen: 200, IncomingLen: 200, LCP: 199,
		Mutated: true, MutationIndex: 199, PreservedPrefixPct: 99.5,
		ReprocessedTokens: 12345,
		Layout:            openai.LayoutDiff{Diverged: true, ByteOffset: 10, MessageIndex: 199, Field: "content"},
	}
	line := HumanLine(mutated)
	if strings.Contains(line, "100%") {
		t.Errorf("mutated turn claims a fully preserved prefix: %q", line)
	}
	if !strings.Contains(line, "prefix preserved 99.5%") {
		t.Errorf("mutated 99.5%% turn should print its real share; got %q", line)
	}
	if !strings.Contains(line, "MUTATION at msg[199]") {
		t.Errorf("mutated turn lost its mutation marker: %q", line)
	}

	// A clean first turn legitimately preserves everything.
	if line := HumanLine(session.Turn{TurnNum: 1, PreservedPrefixPct: 100}); !strings.Contains(line, "prefix preserved 100%") {
		t.Errorf("clean turn should still print 100%%: %q", line)
	}
	// A wider mutation keeps the established whole-percent rendering.
	wider := session.Turn{
		TurnNum: 3, PrevLen: 3, IncomingLen: 4, LCP: 2,
		Mutated: true, MutationIndex: 2, PreservedPrefixPct: 66.66666666666667,
		ReprocessedTokens: 10,
		Layout:            openai.LayoutDiff{Diverged: true, ByteOffset: 10, MessageIndex: 2, Field: "content"},
	}
	if line := HumanLine(wider); !strings.Contains(line, "prefix preserved 67%") {
		t.Errorf("wider mutation should keep whole-percent output; got %q", line)
	}
}

// TestHumanLineReportsDroppedMessageCount is the regression test for
// fix-human-line-dropped-message-index (v0.13.0). When the harness drops a tail
// message the tracker sets MutationIndex = LCP = len(incoming), so HumanLine
// printed "MUTATION at msg[2]" for a request that only has msg[0] and msg[1],
// and suppressed the linter's message-count explanation. It must report the
// drop instead; a within-array mutation keeps the msg[k] form.
func TestHumanLineReportsDroppedMessageCount(t *testing.T) {
	tr := session.NewTracker()
	tr.Observe([]openai.Message{mj("system", "s"), mj("user", "anchor"), mj("assistant", "a1")})
	turn := tr.Observe([]openai.Message{mj("system", "s"), mj("user", "anchor")})
	if !turn.Mutated || turn.Layout.Field != "message-count" {
		t.Fatalf("precondition: want a message-count mutation, got mutated=%v field=%q", turn.Mutated, turn.Layout.Field)
	}
	line := HumanLine(turn)
	if !strings.Contains(line, "messages dropped (count 3 -> 2)") {
		t.Errorf("dropped-message line should report the count change; got %q", line)
	}
	if strings.Contains(line, "MUTATION at msg[2]") {
		t.Errorf("dropped-message line points at a message index the 2-message request does not have: %q", line)
	}

	// A rewritten message within the request still gets its real index.
	tr2 := session.NewTracker()
	tr2.Observe([]openai.Message{mj("system", "s"), mj("user", "anchor"), mj("assistant", "a1")})
	rewritten := tr2.Observe([]openai.Message{mj("system", "s"), mj("user", "anchor"), mj("assistant", "a1X")})
	if line := HumanLine(rewritten); !strings.Contains(line, "MUTATION at msg[2]") {
		t.Errorf("within-array mutation should keep the msg[2] marker; got %q", line)
	}
}
