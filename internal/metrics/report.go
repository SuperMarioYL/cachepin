// Package metrics turns a session.Turn into output: a one-line human-readable
// summary for the proxy's terminal and an optional machine-readable NDJSON
// record (one JSON object per line) that the benchmark and dashboards consume.
package metrics

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/SuperMarioYL/cachepin/internal/session"
)

// Reporter writes per-turn metrics. The human writer receives the terminal
// line; the optional nd writer receives NDJSON. Either may be nil.
//
// A sync.Mutex serializes writes to both sinks (v0.4.0) because the proxy's
// per-request goroutines call Report concurrently under multi-session traffic;
// without it each Fprintln is one syscall (whole lines, no mid-line corruption)
// but the kernel serves concurrent writes in non-deterministic lock-grab order,
// so turn N+1's line could land ahead of turn N's in the NDJSON file — a
// misleading sequence for a benchmark/dashboard consumer.
type Reporter struct {
	human io.Writer
	nd    io.Writer
	now   func() time.Time
	mu    sync.Mutex
}

// NewReporter builds a Reporter. Pass nil for nd to skip NDJSON output, or nil
// for human to skip the terminal line.
func NewReporter(human, nd io.Writer) *Reporter {
	return &Reporter{human: human, nd: nd, now: time.Now}
}

// record is the NDJSON shape emitted per turn.
type record struct {
	TS                 string  `json:"ts"`
	SessionID          string  `json:"session_id"`
	Turn               int     `json:"turn"`
	PreservedPrefixPct float64 `json:"preserved_prefix_pct"`
	ReprocessedTokens  int     `json:"reprocessed_tokens"`
	TotalTokens        int     `json:"total_tokens"`
	Mutated            bool    `json:"mutated"`
	MutationIndex      int     `json:"mutation_index"`
	PrevLen            int     `json:"prev_len"`
	IncomingLen        int     `json:"incoming_len"`
	LCP                int     `json:"lcp"`
	// Layout fields are the m4 context-layout linter output: the exact byte
	// offset and message field where the cache prefix first diverged. The
	// coordinate fields are always emitted (a clean turn carries the -1
	// sentinel) so a divergence at offset 0 / msg[0] keeps its coordinates
	// instead of being dropped by omitempty; only layout_field is omitted when
	// there is no divergence.
	LayoutDiverged   bool   `json:"layout_diverged"`
	LayoutByteOffset int    `json:"layout_byte_offset"`
	LayoutMsgIndex   int    `json:"layout_msg_index"`
	LayoutField      string `json:"layout_field,omitempty"`
	// PinCoverageLost is true on a --pin turn whose canonical was lost to LRU/idle
	// eviction, so the request was forwarded unreconciled despite --pin (v0.4.0).
	// It surfaces in NDJSON what the human line also warns, so a dashboard can
	// detect the silent-green-while-reprocessing case.
	PinCoverageLost bool `json:"pin_coverage_lost,omitempty"`
}

// Report writes the turn to both configured sinks. Concurrent calls are safe:
// the mutex serializes them so lines land in call order, and the NDJSON file is
// expected to be opened in append mode (see cmd/cachepin/main.go) so restarts
// accumulate rather than truncate.
func (r *Reporter) Report(t session.Turn) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Decouple the sinks (v0.8.0, fix-ndjson-dropped-on-stdout-failure): a
	// broken stdout pipe (EPIPE — cachepin piped to a process that exits, or a
	// log collector that closes the fd) used to make Report return early after
	// the human write failed, before reaching the NDJSON block, silently
	// dropping every subsequent machine-readable record even though the NDJSON
	// sink itself was healthy. Attempt the NDJSON write regardless of the human
	// sink's outcome, then surface any errors once both sinks have been tried.
	var errs []error
	if r.human != nil {
		if _, err := fmt.Fprintln(r.human, HumanLine(t)); err != nil {
			errs = append(errs, fmt.Errorf("write human line: %w", err))
		}
	}
	if r.nd != nil {
		rec := record{
			TS:                 r.now().UTC().Format(time.RFC3339),
			SessionID:          t.SessionID,
			Turn:               t.TurnNum,
			PreservedPrefixPct: round1(t.PreservedPrefixPct),
			ReprocessedTokens:  t.ReprocessedTokens,
			TotalTokens:        t.TotalTokens,
			Mutated:            t.Mutated,
			MutationIndex:      t.MutationIndex,
			PrevLen:            t.PrevLen,
			IncomingLen:        t.IncomingLen,
			LCP:                t.LCP,
			LayoutDiverged:     t.Layout.Diverged,
			LayoutByteOffset:   t.Layout.ByteOffset,
			LayoutMsgIndex:     t.Layout.MessageIndex,
			LayoutField:        t.Layout.Field,
			PinCoverageLost:    t.PinCoverageLost,
		}
		b, err := json.Marshal(rec)
		if err != nil {
			errs = append(errs, fmt.Errorf("marshal ndjson: %w", err))
		} else if _, err := fmt.Fprintln(r.nd, string(b)); err != nil {
			errs = append(errs, fmt.Errorf("write ndjson: %w", err))
		}
	}
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("metrics: %w", errs[0])
	default:
		return fmt.Errorf("metrics: %w", errors.Join(errs...))
	}
}

// HumanLine renders the terminal summary, e.g.
//
//	turn 12 | prefix preserved 100% | 0 tokens reprocessed
//	turn 13 | prefix preserved 41% | ~31k tokens reprocessed | MUTATION at msg[3]
//
// Under --pin, when the canonical for this session was lost to eviction so the
// turn was forwarded unreconciled, a trailing warning is appended so the user
// knows the green "0 reprocessed" line does not mean pin is working.
func HumanLine(t session.Turn) string {
	// A mutated turn has LCP < PrevLen, so its true share is strictly below 100%,
	// but "%.0f" rounds e.g. 99.5 up to "100%" — which then contradicts the
	// MUTATION / reprocessed-token note printed on the same line (v0.13.0,
	// fix-human-line-reports-100-percent-on-mutation). Keep the integer form
	// everywhere else and use the truncated one-decimal value only when the
	// integer form would claim a fully preserved prefix on a mutation.
	pct := fmt.Sprintf("%.0f", t.PreservedPrefixPct)
	if t.Mutated && pct == "100" {
		pct = fmt.Sprintf("%.1f", math.Trunc(t.PreservedPrefixPct*10)/10)
	}
	line := fmt.Sprintf("turn %d | prefix preserved %s%% | %s tokens reprocessed",
		t.TurnNum, pct, humanizeTokens(t.ReprocessedTokens))
	if t.Mutated {
		if t.Layout.Diverged && t.Layout.Field == "message-count" {
			// A dropped tail message sets MutationIndex = len(incoming), an index
			// that does not exist in the request; report the drop itself instead
			// (v0.13.0, fix-human-line-dropped-message-index).
			line += fmt.Sprintf(" | messages dropped (count %d -> %d)", t.PrevLen, t.IncomingLen)
		} else {
			line += fmt.Sprintf(" | MUTATION at msg[%d]", t.MutationIndex)
		}
	}
	// m4 linter: when the layout diff pinpoints a within-message break, name the
	// exact byte offset and the field that broke prefix-stability. A
	// message-count divergence was already reported above as a drop.
	if t.Layout.Diverged && t.Layout.Field != "" && t.Layout.Field != "message-count" {
		line += fmt.Sprintf(" | %s broke prefix at byte %d", t.Layout.Field, t.Layout.ByteOffset)
	}
	if t.PinCoverageLost {
		line += " | WARN: canonical evicted, --pin not applied this turn (raise --max-sessions)"
	}
	return line
}

// humanizeTokens formats a token count compactly: exact below 1000, "~1.2k"
// between 1k and 10k, "~31k" above.
func humanizeTokens(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 10000:
		return fmt.Sprintf("~%.1fk", float64(n)/1000)
	default:
		return fmt.Sprintf("~%dk", n/1000)
	}
}

func round1(f float64) float64 {
	return float64(int(f*10+0.5)) / 10
}
