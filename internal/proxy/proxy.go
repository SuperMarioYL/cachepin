// Package proxy is CachePin's transparent, OpenAI-compatible reverse proxy
// (milestone m1). It forwards every request — including streaming
// /v1/chat/completions responses delivered over Server-Sent Events — to the
// upstream model server unchanged, so a coding-agent harness pointed at
// CachePin behaves exactly as if it were talking to the upstream directly.
//
// Later milestones observe traffic (m2 tracking) and rewrite mutated requests
// (m3 --pin reconciliation) by installing an Interceptor; when none is set the
// proxy is fully transparent and never buffers a request or response body.
package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

// Interceptor observes, and may rewrite, a buffered chat-completions request
// body before it is forwarded upstream. It receives the request path and the
// raw body bytes and returns the body to forward. Returning the input unchanged
// keeps the proxy transparent.
//
// Milestone m2 installs an interceptor that only reads the body (returning it
// untouched) to track the canonical session history; milestone m3 installs one
// that rewrites mutated requests back to append-only form. Milestone m1 leaves
// it nil, so request bodies stream straight through without being buffered.
type Interceptor func(path string, body []byte) ([]byte, error)

// Proxy is a single-upstream reverse proxy for an OpenAI-compatible server.
type Proxy struct {
	upstream *url.URL
	rp       *httputil.ReverseProxy

	// Intercept, when non-nil, is invoked with the buffered body of POSTs to
	// the chat-completions endpoint. It is the integration seam for the
	// tracking (m2) and pin (m3) milestones; leave nil for transparent
	// pass-through.
	Intercept Interceptor
}

// New builds a Proxy that forwards to upstream, which must be an absolute URL
// such as http://localhost:8080.
func New(upstream string) (*Proxy, error) {
	u, err := url.Parse(upstream)
	if err != nil {
		// url.Error embeds the raw URL, and --upstream can carry a credential
		// (userinfo or ?api_key=...), so report the underlying parse cause —
		// which has no URL — alongside the redacted display form (v0.13.0,
		// fix-upstream-error-credential-leak: both this message and the
		// not-absolute message below used to echo the raw string verbatim).
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, fmt.Errorf("proxy: parse upstream %q: %v", RedactedUpstream(upstream), err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("proxy: upstream must be an absolute URL like http://localhost:8080, got %q", RedactedUpstream(upstream))
	}

	rp := httputil.NewSingleHostReverseProxy(u)
	// FlushInterval -1 flushes every write to the client immediately, so SSE
	// token streams are relayed chunk-by-chunk instead of being buffered until
	// the upstream response completes.
	rp.FlushInterval = -1

	// Preserve the default director (which joins the upstream and request
	// paths and sets scheme/host) but also rewrite the outbound Host header to
	// the upstream so servers that vhost on Host route correctly.
	director := rp.Director
	rp.Director = func(req *http.Request) {
		director(req)
		req.Host = u.Host
	}

	p := &Proxy{upstream: u, rp: rp}
	rp.ErrorHandler = p.errorHandler
	return p, nil
}

// ServeHTTP implements http.Handler. When an Interceptor is set and the request
// is a POST to the chat-completions endpoint, the body is buffered, passed
// through the interceptor, and the (possibly rewritten) body is forwarded; all
// other traffic streams through untouched.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.Intercept != nil && r.Method == http.MethodPost && isChatCompletionsPath(r.URL.Path) {
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			p.errorHandler(w, r, fmt.Errorf("read request body: %w", err))
			return
		}

		out, err := p.Intercept(r.URL.Path, body)
		if err != nil {
			http.Error(w, "cachepin: intercept request: "+err.Error(), http.StatusInternalServerError)
			return
		}

		r.Body = io.NopCloser(bytes.NewReader(out))
		r.ContentLength = int64(len(out))
		r.Header.Set("Content-Length", strconv.Itoa(len(out)))
	}

	p.rp.ServeHTTP(w, r)
}

// errorHandler reports an unreachable or failing upstream as a 502 rather than
// letting the proxy hang or emit an empty response. The upstream is rendered
// via RedactedUpstream so any embedded userinfo never lands in the 502 body.
func (p *Proxy) errorHandler(w http.ResponseWriter, _ *http.Request, err error) {
	http.Error(w, fmt.Sprintf("cachepin: upstream %s error: %v", RedactedUpstream(p.upstream.String()), err), http.StatusBadGateway)
}

// RedactedUpstream parses raw as a URL and returns it rendered without any
// embedded credential, so an authenticated upstream (e.g.
// http://user:pass@remote or http://sk-key@remote, where the API key rides in
// the username) never leaks its credential into a 502 error body or the
// startup log. url.URL.Redacted is not enough — it masks only the password,
// leaving a username-only API key exposed — so User is dropped entirely. The
// query string is dropped too (v0.12.0,
// fix-redacted-upstream-query-credential): an OpenAI-compatible gateway key
// commonly rides there as ?api_key=... and the reverse proxy forwards it on
// every request, so it is a live credential — the v0.6.0 fix closed the
// userinfo channel and left this one open. Nothing functional is lost because
// this string is display-only (the forwarded upstream keeps its query).
//
// v0.13.0 (fix-upstream-error-credential-leak): when raw does not parse, it is
// no longer returned verbatim — a setup error (a stray %-escape, a bare
// user:pass@host string) must not print the credential either, so the fallback
// strips the query and userinfo textually. A credential can only survive if it
// sits somewhere this display helper does not model, which is not a URL
// credential channel.
func RedactedUpstream(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		// Two shapes land here: input url.Parse rejects (a stray %-escape) and
		// rootless input it parses as scheme+opaque (user:secret@host:8080, where
		// the userinfo-looking part sits in Opaque, not User). Neither has an
		// authority url.URL can redact, so strip textually.
		return redactUnparsableUpstream(raw)
	}
	c := *u
	c.User = nil
	c.RawQuery = ""
	return c.String()
}

// redactUnparsableUpstream strips the two credential channels (query string and
// userinfo) from a string url.Parse rejects, so the display path never echoes a
// credential even for an input it cannot parse. It is deliberately textual:
// without a successful parse there is no authority boundary to trust, only the
// conventional "scheme://userinfo@host/path?query" shape.
func redactUnparsableUpstream(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	schemeEnd := strings.Index(raw, "://")
	prefix := ""
	rest := raw
	if schemeEnd >= 0 {
		prefix = raw[:schemeEnd+3]
		rest = raw[schemeEnd+3:]
	}
	// The authority ends at the first '/'; an '@' after it is a path character,
	// not userinfo.
	authority, tail := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		authority, tail = rest[:i], rest[i:]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	return prefix + authority + tail
}

// isChatCompletionsPath reports whether path is the OpenAI chat-completions
// endpoint (e.g. /v1/chat/completions, or a vendor-prefixed variant).
func isChatCompletionsPath(path string) bool {
	return strings.HasSuffix(path, "/chat/completions")
}
