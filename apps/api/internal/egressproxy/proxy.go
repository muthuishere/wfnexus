// Package egressproxy is the one way out for an isolated run uid.
//
// The container's firewall (entrypoint, owner-match on the run uid range)
// rejects every connection a step process makes except to this proxy on
// loopback. The proxy runs as the server's uid, so the firewall does not
// apply to it, and it lets through only host:port pairs on its allow-list:
// the model endpoints, and whatever the operator added (WFX_EGRESS_ALLOW).
// It resolves names itself, so a run uid needs no DNS. (wfnexus-hosted #72)
package egressproxy

import (
	"context"
	"errors"
	"github.com/muthuishere/wfnexus/apps/api/internal/safefetch"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Proxy is an allow-list HTTP/HTTPS (CONNECT) forward proxy.
type Proxy struct {
	mu    sync.RWMutex
	allow map[string]bool // "host:port", lower case
	// Dial opens the upstream connection; net.Dialer by default (a test
	// swaps it).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// OnDeny, when set, is told every host:port that was refused, so an
	// operator (or a test) can see what an agent asked for.
	OnDeny func(hostport string)
}

// New returns a proxy allowing the given host:port entries. An entry without
// a port allows 443 and 80.
func New(allow []string) *Proxy {
	p := &Proxy{Dial: SafeDial}
	p.SetAllow(allow)
	return p
}

// SetAllow replaces the allow-list.
func (p *Proxy) SetAllow(entries []string) {
	m := map[string]bool{}
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(e); err != nil {
			m[e+":443"], m[e+":80"] = true, true
			continue
		}
		m[e] = true
	}
	p.mu.Lock()
	p.allow = m
	p.mu.Unlock()
}

// Allowed says whether host:port may be reached.
func (p *Proxy) Allowed(hostport string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.allow[strings.ToLower(hostport)]
}

// ServeHTTP implements the proxy.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	p.forward(w, r)
}

// dialFailed answers a failed upstream dial: 403 when the destination is an
// address a run uid must never reach, 502 for anything else.
func (p *Proxy) dialFailed(w http.ResponseWriter, hostport string, err error) {
	if errors.Is(err, ErrBlockedAddress) {
		p.denied(hostport + " (" + err.Error() + ")")
		http.Error(w, "egress denied: "+err.Error(), http.StatusForbidden)
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func (p *Proxy) denied(hp string) {
	if p.OnDeny != nil {
		p.OnDeny(hp)
	}
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	if !p.Allowed(r.Host) {
		p.denied(r.Host)
		http.Error(w, "egress denied: "+r.Host+" is not on the allow-list", http.StatusForbidden)
		return
	}
	up, err := p.Dial(r.Context(), "tcp", r.Host)
	if err != nil {
		p.dialFailed(w, r.Host, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	c, _, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go func() { _, _ = io.Copy(up, c); up.Close() }()
	go func() { _, _ = io.Copy(c, up); c.Close() }()
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() {
		http.Error(w, "a proxy request needs an absolute URL", http.StatusBadRequest)
		return
	}
	host := r.URL.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host += ":80"
	}
	if !p.Allowed(host) {
		p.denied(host)
		http.Error(w, "egress denied: "+host+" is not on the allow-list", http.StatusForbidden)
		return
	}
	tr := &http.Transport{DialContext: p.Dial, Proxy: nil}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Connection")
	resp, err := tr.RoundTrip(out)
	if err != nil {
		p.dialFailed(w, host, err)
		return
	}
	defer resp.Body.Close()
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// ErrBlockedAddress is the refusal for a destination that resolves to a
// private, loopback, link-local, metadata or otherwise non-public address.
var ErrBlockedAddress = errors.New("destination resolves to a non-public address")

// BlockedIP says whether a run uid's traffic may never go to ip, whatever name
// the allow-list matched: loopback (the server's own services), RFC 1918 and
// unique-local ranges (internal hosts), link-local (the cloud metadata
// endpoint 169.254.169.254), multicast, unspecified, CGNAT and reserved ranges.
func BlockedIP(ip net.IP) bool { return safefetch.BlockedIP(ip) }

// SafeDial resolves the host itself, refuses the whole destination if ANY
// address it resolves to is blocked, and dials the checked address directly
// (pinned: the name is never resolved a second time, so it cannot rebind
// between the check and the connection).
func SafeDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		as, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, a := range as {
			ips = append(ips, a.IP)
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("no address for " + host)
	}
	for _, ip := range ips {
		if BlockedIP(ip) {
			return nil, ErrBlockedAddress
		}
	}
	d := &net.Dialer{Timeout: 15 * time.Second}
	var last error
	for _, ip := range ips {
		c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}
