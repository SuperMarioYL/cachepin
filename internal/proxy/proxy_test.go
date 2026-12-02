package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewRejectsRelativeUpstream(t *testing.T) {
	for _, bad := range []string{"", "localhost:8080", "/v1"} {
		if _, err := New(bad); err == nil {
			t.Errorf("New(%q) = nil error, want error for non-absolute upstream", bad)
		}
	}
	if _, err := New("http://localhost:8080"); err != nil {
		t.Fatalf("New(valid upstream) returned error: %v", err)
	}
}

// TestTransparentPassthrough checks that method, path, query, headers, and body
// are forwarded unchanged and the upstream status and response body/headers come
// back intact.
func TestTransparentPassthrough(t *testing.T) {
	var (
		gotMethod, gotPath, gotQuery, gotHeader, gotBody string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
		gotHeader = r.Header.Get("X-Harness")
		gotBody = string(body)
		w.Header().Set("X-Upstream", "ok")
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, "pong")
	}))
	defer upstream.Close()

	p, err := New(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/v1/chat/completions?stream=true", strings.NewReader(`{"model":"x"}`))
	req.Header.Set("X-Harness", "claude-code")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if gotMethod != http.MethodPost {
		t.Errorf("upstream method = %q, want POST", gotMethod)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("upstream path = %q, want /v1/chat/completions", gotPath)
	}
	if gotQuery != "stream=true" {
		t.Errorf("upstream query = %q, want stream=true", gotQuery)
	}
	if gotHeader != "claude-code" {
		t.Errorf("upstream X-Harness = %q, want claude-code", gotHeader)
	}
	if gotBody != `{"model":"x"}` {
		t.Errorf("upstream body = %q, want forwarded verbatim", gotBody)
	}
	if resp.StatusCode != http.StatusTeapot {
		t.Errorf("client status = %d, want %d", resp.StatusCode, http.StatusTeapot)
	}
	if resp.Header.Get("X-Upstream") != "ok" {
		t.Errorf("client missing upstream response header X-Upstream")
	}
	if string(respBody) != "pong" {
		t.Errorf("client body = %q, want pong", respBody)
	}
}

// TestSSEStreamingFlushesIncrementally proves the proxy relays SSE chunks as
// they are produced rather than buffering the whole response. The upstream
// sends one chunk, then blocks until the client confirms it has received that
// chunk before sending the second; if the proxy buffered, this would deadlock.
func TestSSEStreamingFlushesIncrementally(t *testing.T) {
	firstSent := make(chan struct{})
	clientGotFirst := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream ResponseWriter is not an http.Flusher")
			return
		}
		io.WriteString(w, "data: one\n\n")
		flusher.Flush()
		close(firstSent)

		<-clientGotFirst // only send the rest after the client has the first chunk
		io.WriteString(w, "data: two\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	p, err := New(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, err := http.Get(front.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}

	done := make(chan error, 1)
	var assembled strings.Builder
	go func() {
		first := make([]byte, len("data: one\n\n"))
		if _, err := io.ReadFull(resp.Body, first); err != nil {
			done <- err
			return
		}
		assembled.Write(first)
		close(clientGotFirst) // unblock the upstream's second write
		rest, err := io.ReadAll(resp.Body)
		assembled.Write(rest)
		done <- err
	}()

	select {
	case <-firstSent:
		// upstream flushed the first chunk; the streaming relay is working
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first SSE chunk — proxy is buffering the stream")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reading streamed response: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out reading full stream")
	}

	if got := assembled.String(); got != "data: one\n\ndata: two\n\n" {
		t.Errorf("assembled stream = %q, want both SSE chunks intact", got)
	}
}

// TestInterceptorRewritesBody verifies the m2/m3 integration seam: a non-nil
// Interceptor receives the chat-completions body and its rewritten output is
// what reaches the upstream (with a corrected Content-Length).
func TestInterceptorRewritesBody(t *testing.T) {
	var gotBody string
	var gotLen int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		gotLen = r.ContentLength
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, err := New(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	var seenPath, seenBody string
	p.Intercept = func(path string, body []byte) ([]byte, error) {
		seenPath, seenBody = path, string(body)
		return []byte(`{"model":"rewritten"}`), nil
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"orig"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if seenPath != "/v1/chat/completions" {
		t.Errorf("interceptor path = %q", seenPath)
	}
	if seenBody != `{"model":"orig"}` {
		t.Errorf("interceptor saw body = %q, want original", seenBody)
	}
	if gotBody != `{"model":"rewritten"}` {
		t.Errorf("upstream body = %q, want rewritten", gotBody)
	}
	if want := int64(len(`{"model":"rewritten"}`)); gotLen != want {
		t.Errorf("upstream Content-Length = %d, want %d", gotLen, want)
	}
}

// TestInterceptorSkippedForNonChatPaths ensures the body buffering only kicks in
// for the chat-completions endpoint; other paths stream through untouched even
// when an interceptor is installed.
func TestInterceptorSkippedForNonChatPaths(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, err := New(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	p.Intercept = func(path string, body []byte) ([]byte, error) {
		called = true
		return body, nil
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, err := http.Get(front.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if called {
		t.Error("interceptor was invoked for /v1/models, want only chat-completions")
	}
}

func TestErrorHandlerReturnsBadGatewayOnUnreachableUpstream(t *testing.T) {
	// Port 1 has no listener, so the upstream connection fails.
	p, err := New("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, err := http.Get(front.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d for unreachable upstream", resp.StatusCode, http.StatusBadGateway)
	}
}

func TestIsChatCompletionsPath(t *testing.T) {
	cases := map[string]bool{
		"/v1/chat/completions":        true,
		"/openai/v1/chat/completions": true,
		"/v1/models":                  false,
		"/v1/completions":             false,
		"/":                           false,
	}
	for path, want := range cases {
		if got := isChatCompletionsPath(path); got != want {
			t.Errorf("isChatCompletionsPath(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestRedactedUpstreamStripsUserinfo is the unit test for the redaction helper
// used by both the error handler (proxy.go) and the startup log (main.go).
// It covers the two leak shapes from fix-upstream-credentials-leaked-in-error-and-log:
// a user:password upstream and a username-only API key (the case url.Redacted
// leaves exposed).
func TestRedactedUpstreamStripsUserinfo(t *testing.T) {
	cases := map[string]string{
		"http://user:secret@remote:8080": "http://remote:8080",
		"http://sk-xxx@host":             "http://host",           // username-only API key
		"http://localhost:8080":          "http://localhost:8080", // no userinfo, unchanged
	}
	for raw, want := range cases {
		got := RedactedUpstream(raw)
		if got != want {
			t.Errorf("RedactedUpstream(%q) = %q, want %q", raw, got, want)
		}
		if strings.Contains(got, "secret") {
			t.Errorf("RedactedUpstream(%q) leaked password: %q", raw, got)
		}
		if strings.Contains(got, "sk-xxx") {
			t.Errorf("RedactedUpstream(%q) leaked API key: %q", raw, got)
		}
	}
}

// TestRedactedUpstreamStripsQueryCredential is the regression test for
// fix-redacted-upstream-query-credential (v0.12.0). The v0.6.0 redaction closed
// the userinfo channel but left the query string, which is where an
// OpenAI-compatible gateway key commonly rides (?api_key=...) and which the
// reverse proxy forwards on every request. On the v0.11.0 tag
// RedactedUpstream("http://localhost:8080?api_key=sk-SECRET123") returned the
// input unchanged, so the startup log and every 502 body carried the key.
func TestRedactedUpstreamStripsQueryCredential(t *testing.T) {
	cases := map[string]string{
		"http://localhost:8080?api_key=sk-SECRET123":    "http://localhost:8080",
		"http://localhost:8080/v1?api_key=sk-SECRET123": "http://localhost:8080/v1",
		"http://user:pw@host:8080/v1?api_key=sk-SECRET": "http://host:8080/v1",
		"http://localhost:8080/v1?timeout=5":            "http://localhost:8080/v1", // any query, not just key-looking params
		"http://localhost:8080":                         "http://localhost:8080",    // no query, unchanged
	}
	for raw, want := range cases {
		got := RedactedUpstream(raw)
		if got != want {
			t.Errorf("RedactedUpstream(%q) = %q, want %q", raw, got, want)
		}
		if strings.Contains(got, "SECRET") || strings.Contains(got, "api_key") {
			t.Errorf("RedactedUpstream(%q) leaked a query credential: %q", raw, got)
		}
	}
}

// TestErrorHandlerRedactsQueryCredential is the end-to-end companion to
// TestErrorHandlerRedactsUpstreamCredentials for the query-string channel: a
// 502 body must not carry an upstream's ?api_key=... either.
func TestErrorHandlerRedactsQueryCredential(t *testing.T) {
	p, err := New("http://127.0.0.1:1?api_key=sk-SECRET123")
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, err := http.Get(front.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d for unreachable upstream", resp.StatusCode, http.StatusBadGateway)
	}
	if strings.Contains(string(body), "SECRET") {
		t.Errorf("502 body leaked upstream query credential: %q", string(body))
	}
	if !strings.Contains(string(body), "127.0.0.1:1") {
		t.Errorf("502 body should still name the upstream host; got %q", string(body))
	}
}

// TestErrorHandlerRedactsUpstreamCredentials is the end-to-end regression test
// for fix-upstream-credentials-leaked-in-error-and-log at proxy.go:107. An
// upstream configured with userinfo (http://user:secret@remote) must not leak
// the credential into the 502 error body when the upstream is unreachable.
// Before the fix, errorHandler formatted p.upstream verbatim with %s, and
// url.URL.String() embeds User — so every 502 body carried the password.
func TestErrorHandlerRedactsUpstreamCredentials(t *testing.T) {
	// Port 1 has no listener, so the upstream connection fails and the 502
	// error-handler body is what the client receives.
	p, err := New("http://user:secret@127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	defer front.Close()

	resp, err := http.Get(front.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d for unreachable upstream", resp.StatusCode, http.StatusBadGateway)
	}
	if strings.Contains(string(body), "secret") {
		t.Errorf("502 body leaked upstream password: %q", string(body))
	}
	if strings.Contains(string(body), "user:secret") {
		t.Errorf("502 body leaked upstream userinfo: %q", string(body))
	}
	// The redacted host must still be present so the error message stays useful.
	if !strings.Contains(string(body), "127.0.0.1:1") {
		t.Errorf("502 body should still name the upstream host; got %q", string(body))
	}
}

// TestNewErrorMessagesRedactUpstreamCredentials is the regression test for
// fix-upstream-error-credential-leak (v0.13.0). proxy.New echoed the raw
// --upstream in both of its configuration errors, and the parse-error path also
// wrapped url.Error, whose message embeds that URL — so an operator whose
// upstream carried a credential (userinfo or a query key) and who hit a setup
// error saw the credential printed on stderr, undoing the startup-log and
// 502-body redaction. On the v0.12.0 tag both cases below print the literal
// password "secret".
func TestNewErrorMessagesRedactUpstreamCredentials(t *testing.T) {
	cases := []struct {
		upstream string
		wantHost string
		wantWhy  string
	}{
		// url.Parse fails (bad %-escape): the wrapped url.Error embeds the URL.
		{"http://user:secret@host/%zz", "host", "invalid URL escape"},
		// url.Parse succeeds as scheme "user" + hostless opaque; New rejects it.
		{"user:secret@localhost:8080", "localhost:8080", "absolute URL"},
	}
	for _, c := range cases {
		_, err := New(c.upstream)
		if err == nil {
			t.Fatalf("New(%q) = nil error, want a configuration error", c.upstream)
		}
		msg := err.Error()
		if strings.Contains(msg, "secret") {
			t.Errorf("New(%q) error leaked the credential: %q", c.upstream, msg)
		}
		if !strings.Contains(msg, c.wantHost) {
			t.Errorf("New(%q) error should still name %q; got %q", c.upstream, c.wantHost, msg)
		}
		if !strings.Contains(msg, c.wantWhy) {
			t.Errorf("New(%q) error should keep the parse cause %q; got %q", c.upstream, c.wantWhy, msg)
		}
	}
}

// TestRedactedUpstreamStripsUnparseableCredential covers the helper gap the
// fix above exposed: RedactedUpstream returned its input verbatim when
// url.Parse failed, so it could not sanitize exactly the inputs New's error
// path needs to report. The textual fallback now drops the query and the
// userinfo before the authority, and leaves an '@' that belongs to a path
// alone.
func TestRedactedUpstreamStripsUnparseableCredential(t *testing.T) {
	cases := map[string]string{
		"http://user:secret@host/%zz":             "http://host/%zz",
		"http://user:secret@host/%zz?api_key=sk":  "http://host/%zz",
		"user:secret@localhost:8080":              "localhost:8080",
		"user:sk-SECRET@localhost:8080?api_key=x": "localhost:8080",
		"http://host/a@b/%zz":                     "http://host/a@b/%zz", // '@' after the authority is a path char
	}
	for raw, want := range cases {
		got := RedactedUpstream(raw)
		if got != want {
			t.Errorf("RedactedUpstream(%q) = %q, want %q", raw, got, want)
		}
		for _, leak := range []string{"secret", "SECRET", "sk-", "api_key"} {
			if strings.Contains(strings.ToLower(got), strings.ToLower(leak)) {
				t.Errorf("RedactedUpstream(%q) leaked %q: %q", raw, leak, got)
			}
		}
	}
}
