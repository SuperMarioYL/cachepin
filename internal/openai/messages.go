// Package openai models the subset of the OpenAI-compatible chat completions
// protocol that CachePin needs: the message array, content-hashing of each
// message, and faithful re-serialization of a request body (preserving every
// top-level field the proxy does not understand, so forwarding stays
// byte-faithful except for fields CachePin deliberately rewrites).
package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
)

// Message is one entry in a chat completion's `messages` array.
//
// Content is kept as json.RawMessage because the OpenAI schema allows it to be
// either a plain string or an array of typed content parts (multimodal). The
// remaining fields are carried so that re-serialized messages stay faithful to
// what the harness sent.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`

	// raw carries every per-message field the struct does not model (e.g.
	// cache_control, legacy function_call, provider-specific extensions) so a
	// round-trip through ParseChatRequest -> Marshal is faithful and the --pin
	// reconcile re-marshal no longer strips them from the body forwarded
	// upstream (v0.8.0, fix-pin-remarshal-strips-message-fields). Mirrors how
	// ChatRequest preserves unknown TOP-LEVEL fields. It IS folded into Hash
	// (v0.9.0, fix-hash-ignores-raw-message-fields) because the upstream prefix
	// cache keys on the wire bytes, which include raw; folding it in makes
	// LongestCommonPrefix detect a cache_control change on an early message as a
	// real break instead of reporting silent-green metrics.
	raw map[string]json.RawMessage
	// order is the per-message key order the harness sent, captured on parse so
	// MarshalJSON can re-emit the object in that same order and in the same shape
	// (v0.13.0, fix-pin-remarshal-rewrites-message-bytes). Without it every
	// re-marshal rebuilt the message in declaration order — moving an interleaved
	// cache_control after content and dropping an explicitly empty name /
	// tool_call_id — so the --pin body diverged from what the harness sent.
	order []string
}

// knownMessageFields are the per-message fields the Message struct models; the
// remainder of a parsed message object is carried verbatim in Message.raw.
var knownMessageFields = []string{"role", "content", "name", "tool_calls", "tool_call_id"}

// MarshalJSON re-serializes a Message preserving every field it was parsed
// from and — since v0.13.0 (fix-pin-remarshal-rewrites-message-bytes) — the
// exact per-message key order and wire shape the harness sent: modeled fields
// in their source position, unmodeled fields where they appeared, and
// Content/ToolCalls as the verbatim raw bytes rather than through
// encoding/json, which HTML-escapes <, > and & and would rewrite an unchanged
// message. A Message built in Go (no source order) falls back to declaration
// order with the same omitempty semantics as before.
func (m Message) MarshalJSON() ([]byte, error) {
	// Modeled values in wire form. The string fields go through json.Marshal
	// (the escaping the pre-v0.13.0 struct marshal used); Content and ToolCalls
	// are emitted as the raw bytes the harness sent.
	role, err := json.Marshal(m.Role)
	if err != nil {
		return nil, fmt.Errorf("openai: marshal message role: %w", err)
	}
	name, err := json.Marshal(m.Name)
	if err != nil {
		return nil, fmt.Errorf("openai: marshal message name: %w", err)
	}
	toolCallID, err := json.Marshal(m.ToolCallID)
	if err != nil {
		return nil, fmt.Errorf("openai: marshal message tool_call_id: %w", err)
	}

	// present reports the wire form of a modeled field. A field recorded in
	// m.order was explicitly sent, so an empty string value (name: "",
	// tool_call_id: "") is re-emitted rather than dropped; for a Message built in
	// Go (no order) the pre-v0.13.0 omitempty semantics apply.
	present := func(key string) (json.RawMessage, bool) {
		switch key {
		case "role":
			return role, true
		case "content":
			if len(m.Content) > 0 {
				return m.Content, true
			}
		case "name":
			if m.Name != "" || m.sourced(key) {
				return name, true
			}
		case "tool_calls":
			if len(m.ToolCalls) > 0 {
				return m.ToolCalls, true
			}
		case "tool_call_id":
			if m.ToolCallID != "" || m.sourced(key) {
				return toolCallID, true
			}
		}
		return nil, false
	}

	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	emit := func(key string, value json.RawMessage) {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		kb, _ := json.Marshal(key)
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(value)
	}

	emitted := make(map[string]bool, len(knownMessageFields)+len(m.raw))
	// Source order first, so interleaved unmodeled fields (cache_control before
	// content) stay exactly where the harness put them.
	for _, k := range m.order {
		if isKnownMessageField(k) {
			if v, ok := present(k); ok {
				emit(k, v)
				emitted[k] = true
			}
			continue
		}
		if v, ok := m.raw[k]; ok {
			emit(k, v)
			emitted[k] = true
		}
	}
	// Modeled fields the source did not carry (or a Go-built Message) in
	// declaration order, omitting empty values.
	for _, k := range knownMessageFields {
		if emitted[k] {
			continue
		}
		if v, ok := present(k); ok {
			emit(k, v)
			emitted[k] = true
		}
	}
	// Unmodeled fields with no recorded source position, in sorted key order (the
	// v0.8.0 deterministic order).
	var extra []string
	for k := range m.raw {
		if !emitted[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		emit(k, m.raw[k])
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// sourced reports whether key was present in the message object the harness
// sent, which is what distinguishes an explicit empty value from an omitted one.
func (m Message) sourced(key string) bool {
	for _, k := range m.order {
		if k == key {
			return true
		}
	}
	return false
}

func isKnownMessageField(key string) bool {
	for _, k := range knownMessageFields {
		if k == key {
			return true
		}
	}
	return false
}

// UnmarshalJSON decodes a message object into the modeled fields, records the
// key order it was sent in (so MarshalJSON can re-emit the same shape), and
// preserves every remaining per-message field verbatim in raw, so a subsequent
// MarshalJSON re-emits it. This is what keeps cache_control (and other
// provider-specific fields) from being stripped, reordered, or re-escaped on the
// --pin reconcile re-marshal (cmd/cachepin/main.go calls req.SetMessages(reconciled)
// then req.Marshal(), re-serializing from the parsed structs).
func (m *Message) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("openai: parse message: %w", err)
	}
	if tok == nil {
		// A JSON null message decodes to an empty message, matching the prior
		// json.Unmarshal-into-a-map behavior.
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("openai: parse message: not a JSON object")
	}
	raw := make(map[string]json.RawMessage)
	var order []string
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("openai: parse message key: %w", err)
		}
		key, ok := ktok.(string)
		if !ok {
			return fmt.Errorf("openai: parse message: unexpected key token %v", ktok)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return fmt.Errorf("openai: parse message field %q: %w", key, err)
		}
		// Record the first position of each key; a repeated key is last-wins in
		// raw and must not be re-emitted twice.
		if _, seen := raw[key]; !seen {
			order = append(order, key)
		}
		raw[key] = v
	}
	if _, err := dec.Token(); err != nil { // consume the closing brace
		return fmt.Errorf("openai: parse message close: %w", err)
	}

	if v, ok := raw["role"]; ok {
		if err := json.Unmarshal(v, &m.Role); err != nil {
			return fmt.Errorf("openai: parse message role: %w", err)
		}
	}
	if v, ok := raw["content"]; ok {
		m.Content = append([]byte(nil), v...)
	}
	if v, ok := raw["name"]; ok {
		if err := json.Unmarshal(v, &m.Name); err != nil {
			return fmt.Errorf("openai: parse message name: %w", err)
		}
	}
	if v, ok := raw["tool_calls"]; ok {
		m.ToolCalls = append([]byte(nil), v...)
	}
	if v, ok := raw["tool_call_id"]; ok {
		if err := json.Unmarshal(v, &m.ToolCallID); err != nil {
			return fmt.Errorf("openai: parse message tool_call_id: %w", err)
		}
	}
	for _, k := range knownMessageFields {
		delete(raw, k)
	}
	if len(raw) > 0 {
		m.raw = make(map[string]json.RawMessage, len(raw))
		for k, v := range raw {
			m.raw[k] = append([]byte(nil), v...)
		}
	}
	m.order = order
	return nil
}

// Hash is the content-identity of a message: a stable sha256 over the role and
// the raw content/tool bytes, plus the unmodeled per-message passthrough (raw)
// folded in sorted-key order. Two messages with the same hash are treated as
// the same logical turn, which is what makes prefix-diffing the server's KV
// Cache boundary possible.
//
// raw is folded in (v0.9.0, fix-hash-ignores-raw-message-fields) because the
// upstream prefix cache keys on the full wire bytes, which include raw via
// MarshalJSON. Excluding it made LongestCommonPrefix treat a cache_control
// toggle/change on an early message (same role/content) as matching, so the
// Turn reported Mutated=false / ReprocessedTokens=0 / PreservedPrefixPct=100
// while the cache actually broke and reprocessed the whole prefix — the exact
// silent-green-while-reprocessing failure v0.4.0/v0.6.0/v0.7.0 targeted. Sorted
// keys + \x00 separators mirror MarshalJSON's deterministic ordering.
func (m Message) Hash() string {
	h := sha256.New()
	h.Write([]byte(m.Role))
	h.Write([]byte{0})
	h.Write(m.Content)
	h.Write([]byte{0})
	h.Write([]byte(m.Name))
	h.Write([]byte{0})
	h.Write(m.ToolCalls)
	h.Write([]byte{0})
	h.Write([]byte(m.ToolCallID))
	h.Write([]byte{0})
	if len(m.raw) > 0 {
		keys := make([]string, 0, len(m.raw))
		for k := range m.raw {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte{0})
			h.Write(m.raw[k])
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// HashAll returns the per-message content hashes in order. The session tracker
// uses these to compute the longest common prefix between the canonical history
// and an incoming request.
func HashAll(msgs []Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Hash()
	}
	return out
}

// ChatRequest is a parsed chat completion request. It exposes the fields
// CachePin reasons about (model, messages, stream) while retaining every other
// top-level field verbatim in raw, so Marshal reproduces the original body with
// only the intended fields changed.
type ChatRequest struct {
	Model    string
	Messages []Message
	Stream   bool

	raw map[string]json.RawMessage
	// order is the top-level key order the harness sent, captured in
	// ParseChatRequest so Marshal can re-emit in that same order. Without it
	// Marshal built a map[string]json.RawMessage and json.Marshal alphabetized
	// the keys, so a --pin reconcile re-marshal reordered the body and broke the
	// upstream prefix cache at byte 0 (v0.9.0,
	// fix-pin-remarshal-reorders-top-level-fields).
	order []string
}

// ParseChatRequest decodes a request body into a ChatRequest. Unknown top-level
// fields are preserved for faithful re-serialization, and their original key
// order is captured in ChatRequest.order so Marshal re-emits the body in the
// harness's field order (the upstream prefix cache keys on request body bytes,
// so a re-ordered re-marshal breaks it at byte 0 — v0.9.0,
// fix-pin-remarshal-reorders-top-level-fields).
func ParseChatRequest(body []byte) (*ChatRequest, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("openai: parse request body: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("openai: parse request body: not a JSON object")
	}

	raw := make(map[string]json.RawMessage)
	var order []string
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("openai: parse request body key: %w", err)
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, fmt.Errorf("openai: parse request body: unexpected key token %v", ktok)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("openai: parse request body field %q: %w", key, err)
		}
		raw[key] = v
		order = append(order, key)
	}
	// Consume the closing brace, then require end-of-input: a body with data after
	// the object is malformed and must not be silently accepted. Consuming only the
	// brace (the pre-v0.12.0 behavior) let `{"messages":[]} trailing` parse clean —
	// and in --pin mode the interceptor re-marshals the parsed struct, so the
	// accepted trailing bytes were silently deleted from the forwarded request
	// (v0.12.0, fix-parse-accepts-trailing-garbage). The decoder skips trailing
	// whitespace, so a well-formed body still ends at io.EOF.
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("openai: parse request body close: %w", err)
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("openai: parse request body: trailing data after JSON object: %w", err)
		}
		return nil, fmt.Errorf("openai: parse request body: trailing data after JSON object (%v)", tok)
	}

	req := &ChatRequest{raw: raw, order: order}

	if v, ok := raw["model"]; ok {
		if err := json.Unmarshal(v, &req.Model); err != nil {
			return nil, fmt.Errorf("openai: parse model: %w", err)
		}
	}
	if v, ok := raw["messages"]; ok {
		if err := json.Unmarshal(v, &req.Messages); err != nil {
			return nil, fmt.Errorf("openai: parse messages: %w", err)
		}
	}
	if v, ok := raw["stream"]; ok {
		if err := json.Unmarshal(v, &req.Stream); err != nil {
			return nil, fmt.Errorf("openai: parse stream: %w", err)
		}
	}

	return req, nil
}

// SetMessages replaces the message array (used by pin-mode reconciliation).
func (r *ChatRequest) SetMessages(msgs []Message) {
	r.Messages = msgs
}

// Marshal re-serializes the request, preserving all originally-present top-level
// fields in their ORIGINAL KEY ORDER and writing back the current Model,
// Messages, and Stream values. Emitting in the harness's order (rather than via
// a map[string]json.RawMessage, which json.Marshal alphabetizes) keeps the
// re-marshaled body byte-faithful to the verbatim turn-1 body: the upstream
// prefix cache keys on request body bytes, so a --pin reconcile that re-orders
// the top-level keys breaks the cache at byte 0 even when the content is
// unchanged (v0.9.0, fix-pin-remarshal-reorders-top-level-fields).
func (r *ChatRequest) Marshal() ([]byte, error) {
	msgs, err := marshalMessages(r.Messages)
	if err != nil {
		return nil, fmt.Errorf("openai: marshal messages: %w", err)
	}
	// Precompute the re-marshaled modeled values: messages is always written back,
	// model when it was present or was set, stream when it was present (preserves
	// the pre-v0.9.0 write-back semantics).
	modeled := map[string]json.RawMessage{"messages": msgs}
	_, hasModel := r.raw["model"]
	if hasModel || r.Model != "" {
		model, err := json.Marshal(r.Model)
		if err != nil {
			return nil, fmt.Errorf("openai: marshal model: %w", err)
		}
		modeled["model"] = model
	}
	_, hasStream := r.raw["stream"]
	if hasStream {
		stream, err := json.Marshal(r.Stream)
		if err != nil {
			return nil, fmt.Errorf("openai: marshal stream: %w", err)
		}
		modeled["stream"] = stream
	}

	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	emit := func(key string, value json.RawMessage) {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		kb, _ := json.Marshal(key)
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(value)
	}
	// Walk keys in the harness's original order, substituting the re-marshaled
	// modeled values for messages/model/stream and the verbatim raw bytes for
	// everything else.
	emitted := make(map[string]bool, len(r.order))
	for _, k := range r.order {
		if v, ok := modeled[k]; ok {
			emit(k, v)
		} else {
			emit(k, r.raw[k])
		}
		emitted[k] = true
	}
	// Append modeled fields absent from the original body so Marshal still
	// round-trips the struct state (messages is always written; model when it was
	// set without a raw original). Stream only exists in modeled when present in
	// raw, so it is never appended here.
	for _, k := range []string{"messages", "model", "stream"} {
		if !emitted[k] {
			if v, ok := modeled[k]; ok {
				emit(k, v)
			}
		}
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// marshalMessages serializes the message array by calling each Message's
// MarshalJSON directly. Going through json.Marshal would hand the already
// faithful per-message bytes back to encoding/json, whose compaction
// HTML-escapes <, > and & and rewrites structural whitespace — silently
// changing bytes the harness sent and breaking the upstream prefix cache at the
// first such message while the metrics stay green (v0.13.0,
// fix-pin-remarshal-rewrites-message-bytes).
func marshalMessages(msgs []Message) (json.RawMessage, error) {
	if msgs == nil {
		// A parsed "messages": null keeps its wire form.
		return json.RawMessage("null"), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, m := range msgs {
		if i > 0 {
			buf.WriteByte(',')
		}
		b, err := m.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("openai: marshal message: %w", err)
		}
		buf.Write(b)
	}
	buf.WriteByte(']')
	return buf.Bytes(), nil
}
