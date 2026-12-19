// Package safefetch is the HTTP GET behind wfx's own webfetch tool in an
// isolated run (wfnexus-hosted, after #76).
//
// The tool runs inside the SERVER process, so the run-uid firewall does not
// bind it: left alone, a step could make the server fetch 127.0.0.1, the cloud
// metadata endpoint, an internal host or the egress proxy. This package is the
// SSRF guard: only global unicast addresses are reachable, the checked address
// is the one dialled (pinned, no second resolution), every redirect hop is
// checked again, and the scheme, the URL, the size and the time are bounded.
package safefetch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Defaults of a Fetcher.
const (
	DefaultMaxRedirects = 5
	DefaultMaxBytes     = 2 << 20
	DefaultTimeout      = 20 * time.Second
)

// maxTimeout caps any requested timeout (a var only so a test can shorten it).
var maxTimeout = DefaultTimeout

// ErrBlocked is the refusal for an address that is not a public one.
var ErrBlocked = errors.New("address is not a public global unicast address")

var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, c := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
		"168.63.129.16/32",                 // Azure's wire server: a public address that is the metadata service
		"::/96",                            // IPv4-compatible (::127.0.0.1)
		"::ffff:0:0/96", "::ffff:0:0:0/96", // IPv4-mapped, and SIIT-translated (::ffff:0:7f00:1)
		"fec0::/10",      // deprecated site-local
		"192.88.99.0/24", // 6to4 relay anycast
		"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/32", "2001:db8::/32", "2002::/16",
	} {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}()

// BlockedAddr says whether a run's traffic may never go to a. Only global
// unicast addresses outside the reserved, translation and documentation
// ranges pass: loopback, private (RFC 1918, unique-local), CGNAT, link-local
// (169.254.169.254 included), multicast, unspecified, 240/4, NAT64, 6to4,
// Teredo and the metadata addresses are all refused. An IPv4-mapped IPv6
// address is judged as the IPv4 address it wraps.
func BlockedAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() || a.Zone() != "" {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// BlockedIP is BlockedAddr for a net.IP.
func BlockedIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return BlockedAddr(a)
}

// CheckURL accepts only http and https URLs with a host, no credentials, and a
// host written plainly: a dotted-quad or bracketed IPv6 literal, or a DNS
// name. Hex, octal, decimal-integer and short-form IPv4 (0x7f.1, 017700000001,
// 2130706433, 127.1), IPv4-mapped IPv6 literals, zones and non-ASCII hosts are
// refused outright rather than normalised, because a resolver and a parser can
// disagree about what they mean.
func CheckURL(raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, errors.New("webfetch: the URL has whitespace or a backslash")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("webfetch: %v", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("webfetch: only http and https URLs are fetched, not %q", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("webfetch: credentials in the URL are not allowed")
	}
	host := u.Hostname()
	if err := CheckHost(host); err != nil {
		return nil, err
	}
	return u, nil
}

// CheckHost refuses a host that is written in an unusual form (see CheckURL).
func CheckHost(host string) error {
	if host == "" {
		return errors.New("webfetch: the URL has no host")
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] < 0x21 || host[i] == '%' {
			return errors.New("webfetch: the host has a character that is not allowed")
		}
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Is4In6() {
			return errors.New("webfetch: IPv4-mapped IPv6 addresses are not fetched")
		}
		return nil
	}
	// not a strict IP literal: a name, unless it is an IP written some other way
	last := host[strings.LastIndexByte(strings.TrimSuffix(host, "."), '.')+1:]
	last = strings.TrimSuffix(last, ".")
	numeric := last != ""
	for _, c := range last {
		if c < '0' || c > '9' {
			numeric = false
		}
	}
	if numeric || strings.HasPrefix(strings.ToLower(last), "0x") || strings.Contains(host, ":") {
		return errors.New("webfetch: the host is an IP address in an unusual form; write it as a plain dotted quad or use its name")
	}
	return nil
}

// Fetcher does guarded GETs.
type Fetcher struct {
	// Resolve returns the addresses of a name; net.DefaultResolver by default.
	Resolve func(ctx context.Context, host string) ([]net.IP, error)
	// Dial opens a connection to an address already checked; net.Dialer by default.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// NoProxyAddr is set when a proxy is REQUIRED but its address is missing or
	// unusable: Get then refuses instead of fetching directly.
	NoProxyAddr bool
	// Proxy, when set, is the allow-list proxy (egressproxy) every request goes
	// through. The destination is still resolved and checked here first.
	Proxy *url.URL

	MaxRedirects int
	MaxBytes     int64
	Timeout      time.Duration
}

func (f *Fetcher) resolve(ctx context.Context, host string) ([]net.IP, error) {
	if f.Resolve != nil {
		return f.Resolve(ctx, host)
	}
	as, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var out []net.IP
	for _, a := range as {
		out = append(out, a.IP)
	}
	return out, nil
}

// resolveChecked resolves host and refuses it if ANY address is blocked.
func (f *Fetcher) resolveChecked(ctx context.Context, host string) ([]net.IP, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		if BlockedAddr(a) {
			return nil, fmt.Errorf("webfetch: %s: %w", host, ErrBlocked)
		}
		return []net.IP{net.IP(a.AsSlice())}, nil
	}
	ips, err := f.resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("webfetch: %v", err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("webfetch: no address for %s", host)
	}
	for _, ip := range ips {
		if BlockedIP(ip) {
			return nil, fmt.Errorf("webfetch: %s resolves to a non-public address: %w", host, ErrBlocked)
		}
	}
	return ips, nil
}

// dialPinned resolves, checks and dials the checked address itself.
func (f *Fetcher) dialPinned(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if err := CheckHost(host); err != nil {
		return nil, err
	}
	ips, err := f.resolveChecked(ctx, host)
	if err != nil {
		return nil, err
	}
	dial := f.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	var last error
	for _, ip := range ips {
		c, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// Result is a finished fetch.
type Result struct {
	Status int
	Body   []byte
}

// Get fetches rawURL: GET only, at most MaxRedirects redirects each checked
// like the first request, at most MaxBytes of body, within Timeout.
func (f *Fetcher) Get(ctx context.Context, rawURL string) (Result, error) {
	maxRedirects, maxBytes, timeout := f.MaxRedirects, f.MaxBytes, f.Timeout
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if timeout <= 0 || timeout > maxTimeout {
		timeout = maxTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if f.NoProxyAddr {
		return Result{}, errors.New("webfetch: step egress is denied and no egress proxy is configured (WFX_EGRESS_PROXY), so nothing can be fetched")
	}
	u, err := CheckURL(rawURL)
	if err != nil {
		return Result{}, err
	}
	// the destination is checked here whether or not a proxy follows
	if _, err := f.resolveChecked(ctx, u.Hostname()); err != nil {
		return Result{}, err
	}
	tr := &http.Transport{
		DialContext:            f.dialPinned,
		DisableKeepAlives:      true,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: 64 << 10,
	}
	if f.Proxy != nil {
		tr.Proxy = http.ProxyURL(f.Proxy)
		// the connection to the proxy is the server's own, to a loopback address
		tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return fmt.Errorf("webfetch: more than %d redirects", maxRedirects)
		}
		if _, err := CheckURL(req.URL.String()); err != nil {
			return err
		}
		if _, err := f.resolveChecked(req.Context(), req.URL.Hostname()); err != nil {
			return err
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Result{}, fmt.Errorf("webfetch: %v", err)
	}
	req.Header.Set("User-Agent", "wfx-webfetch")
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("webfetch: %w", unwrapURLErr(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("webfetch: %w", err)
	}
	if int64(len(body)) > maxBytes {
		return Result{}, fmt.Errorf("webfetch: the response is over %d bytes", maxBytes)
	}
	return Result{Status: resp.StatusCode, Body: body}, nil
}

func unwrapURLErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// Limiter bounds how often one run may fetch: at most PerMinute in any
// minute and Total over its life.
type Limiter struct {
	PerMinute int
	Total     int
	mu        sync.Mutex
	runs      map[string]*runCount
	now       func() time.Time
}

type runCount struct {
	times []time.Time
	total int
}

// NewLimiter returns a limiter with the given bounds.
func NewLimiter(perMinute, total int) *Limiter {
	return &Limiter{PerMinute: perMinute, Total: total, runs: map[string]*runCount{}, now: time.Now}
}

// Allow records one fetch for run, or says why it may not happen.
func (l *Limiter) Allow(run string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	rc := l.runs[run]
	if rc == nil {
		if len(l.runs) > 2000 { // a long-running server: forget the oldest-finished runs
			for k := range l.runs {
				delete(l.runs, k)
				break
			}
		}
		rc = &runCount{}
		l.runs[run] = rc
	}
	if rc.total >= l.Total {
		return fmt.Errorf("webfetch: this run has used its %d fetches", l.Total)
	}
	cut := now.Add(-time.Minute)
	keep := rc.times[:0]
	for _, t := range rc.times {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	rc.times = keep
	if len(rc.times) >= l.PerMinute {
		return fmt.Errorf("webfetch: more than %d fetches a minute in this run; slow down", l.PerMinute)
	}
	rc.times = append(rc.times, now)
	rc.total++
	return nil
}

// Transport is an http.RoundTripper whose every connection is made by the
// pinned, checked dial: a client built on it cannot reach a non-public
// address by any URL, redirect or rebinding, because the check is at the dial,
// where the address is chosen. For a client wfx does not write (a model SDK, an
// events delivery), where a CheckRedirect is not under its control.
func (f *Fetcher) Transport() *http.Transport {
	return &http.Transport{
		DialContext:            f.dialPinned,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConns:           10,
		IdleConnTimeout:        30 * time.Second,
	}
}

// Client is a client on Transport that checks every redirect hop's URL as
// well, and follows at most DefaultMaxRedirects of them.
func (f *Fetcher) Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: f.Transport(), Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > DefaultMaxRedirects {
			return fmt.Errorf("more than %d redirects", DefaultMaxRedirects)
		}
		_, err := CheckURL(req.URL.String())
		return err
	}}
}

// CheckEndpoint is what a person's URL must pass when it is stored: CheckURL,
// https (unless allowHTTP), and a host that resolves to public addresses now.
// It cannot make the address stay public; the dial does that every time.
func (f *Fetcher) CheckEndpoint(ctx context.Context, raw string, allowHTTP bool) error {
	u, err := CheckURL(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" && !allowHTTP {
		return errors.New("the URL must be https")
	}
	if u.Fragment != "" {
		return errors.New("the URL must not have a fragment")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = f.resolveChecked(ctx, u.Hostname())
	return err
}

// RootMarker is the path segment under a front's token that means "the
// upstream's own root", not "under the registered endpoint's path": a legacy SSE
// server's `endpoint` event names a path on its origin (/messages?...), and the
// front rewrites it to <prefix>/~root/messages?... so the client keeps the token.
const RootMarker = "~root"

// ReverseProxy is a local front for ONE remote endpoint, for a client wfx does
// not write and cannot give a dialer (toolnexus's MCP client). The client is
// pointed at the proxy's loopback address; the proxy forwards to target over
// the pinned, checked transport and never follows or passes on a redirect
// (a 3xx is a 502, so the client cannot be sent to an internal host).
//
// prefix is the path the client was given (e.g. "/<token>"); it is only used to
// rewrite the `endpoint` event of a text/event-stream reply so a relative or
// same-host endpoint keeps the token. "" turns that off.
func (f *Fetcher) ReverseProxy(target *url.URL, prefix string) http.Handler {
	tr := f.Transport()
	rp := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1, // streamed (SSE) replies pass as they come
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.Host = target.Host
			in := pr.In.URL.Path
			if rest, ok := strings.CutPrefix(in, "/"+RootMarker+"/"); ok {
				// the upstream's own root (an SSE endpoint it named)
				pr.Out.URL.Path = "/" + rest
				pr.Out.URL.RawPath = ""
				pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			} else {
				// the registered path, then whatever the client added to it
				pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + in
				pr.Out.URL.RawPath = ""
				if target.RawQuery != "" && pr.In.URL.RawQuery != "" {
					pr.Out.URL.RawQuery = target.RawQuery + "&" + pr.In.URL.RawQuery
				} else if target.RawQuery != "" {
					pr.Out.URL.RawQuery = target.RawQuery
				}
			}
			pr.Out.Header.Del("X-Forwarded-For")
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return errors.New("the endpoint answered with a redirect")
			}
			// Headers that name a URL the CLIENT would go and fetch. toolnexus's MCP
			// client runs an OAuth discovery on a 401: a WWW-Authenticate
			// resource_metadata (or an authorization server named in what it returns)
			// is fetched by an unpinned client in the server process. The front is
			// the only thing that speaks to the tenant's server, so none of these
			// reach the client, as headers or as trailers.
			for _, h := range []string{"WWW-Authenticate", "Location", "Content-Location", "Link", "Refresh", "Set-Cookie", "Alt-Svc"} {
				resp.Header.Del(h)
			}
			// Trailers (declared or not) are dropped whole: a Link or
			// WWW-Authenticate sent after the body would otherwise be passed on.
			// (the transport fills resp.Trailer in again when the body ends, so the
			// body is wrapped to clear it again at EOF, before the proxy reads it)
			resp.Trailer = nil
			resp.Header.Del("Trailer")
			resp.Body = &trailerStripper{ReadCloser: resp.Body, resp: resp}
			if prefix != "" && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
				resp.Body = newSSEEndpointRewriter(resp.Body, prefix, target)
				resp.Header.Del("Content-Length")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// generic to the tenant: nothing of the destination's answer, address
			// or error text; the cause is logged on the server, with no query
			// (a URL's query can carry a credential)
			log.Printf("mcp front: %s: %s", target.Host, redactErr(err))
			http.Error(w, "the endpoint could not be reached", http.StatusBadGateway)
		},
	}
	return rp
}

// trailerStripper clears the response's trailers once the body has been read to
// its end, which is when the HTTP transport stores them on the Response.
type trailerStripper struct {
	io.ReadCloser
	resp *http.Response
}

func (t *trailerStripper) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if err != nil {
		t.resp.Trailer = nil
	}
	return n, err
}

// redactErr is err's text with every URL's query removed.
func redactErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		u := ue.URL
		if i := strings.IndexAny(u, "?#"); i >= 0 {
			u = u[:i] + "?<redacted>"
		}
		return ue.Op + " " + u + ": " + redactQuery(ue.Err.Error())
	}
	return redactQuery(err.Error())
}

var queryRe = regexp.MustCompile(`\?[^\s"'<>]*`)

func redactQuery(s string) string { return queryRe.ReplaceAllString(s, "?<redacted>") }

// sseEndpointRewriter rewrites the data line of an `event: endpoint` in an SSE
// stream so the URL it names stays on the front (with the token). A relative
// path becomes <prefix>/~root<path>; an absolute URL on the target's own host
// likewise; one on any other host is left alone (the client refuses a foreign
// endpoint host).
type sseEndpointRewriter struct {
	src    io.ReadCloser
	br     *bufio.Reader
	prefix string
	target *url.URL
	buf    []byte
	isEP   bool
}

func newSSEEndpointRewriter(src io.ReadCloser, prefix string, target *url.URL) io.ReadCloser {
	return &sseEndpointRewriter{src: src, br: bufio.NewReader(src), prefix: prefix, target: target}
}

func (s *sseEndpointRewriter) Close() error { return s.src.Close() }

func (s *sseEndpointRewriter) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		line, err := s.br.ReadString('\n')
		if line != "" {
			s.buf = []byte(s.rewrite(line))
		}
		if err != nil {
			if len(s.buf) == 0 {
				return 0, err
			}
			break
		}
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *sseEndpointRewriter) rewrite(line string) string {
	trim := strings.TrimRight(line, "\r\n")
	eol := line[len(trim):]
	switch {
	case trim == "":
		s.isEP = false
	case strings.HasPrefix(trim, "event:"):
		s.isEP = strings.TrimSpace(strings.TrimPrefix(trim, "event:")) == "endpoint"
	case s.isEP && strings.HasPrefix(trim, "data:"):
		data := strings.TrimSpace(strings.TrimPrefix(trim, "data:"))
		return "data: " + s.endpoint(data) + eol
	}
	return line
}

func (s *sseEndpointRewriter) endpoint(data string) string {
	u, err := url.Parse(data)
	if err != nil {
		return data
	}
	if u.IsAbs() || u.Host != "" {
		if !strings.EqualFold(u.Host, s.target.Host) {
			return data // another host: left for the client to refuse
		}
		u.Scheme, u.Host = "", ""
	}
	p := u.EscapedPath()
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	out := s.prefix + "/" + RootMarker + p
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}
