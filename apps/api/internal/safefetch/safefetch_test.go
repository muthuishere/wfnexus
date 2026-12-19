package safefetch_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muthuishere/wfnexus/apps/api/internal/egressproxy"
	"github.com/muthuishere/wfnexus/apps/api/internal/safefetch"
)

func TestEveryAddressClass(t *testing.T) {
	for _, c := range []struct {
		ip      string
		blocked bool
	}{
		// public
		{"8.8.8.8", false}, {"1.1.1.1", false}, {"93.184.216.34", false}, {"2606:4700:4700::1111", false},
		// loopback
		{"127.0.0.1", true}, {"127.255.255.254", true}, {"::1", true},
		// private
		{"10.0.0.1", true}, {"172.16.0.1", true}, {"172.31.255.255", true}, {"192.168.1.1", true}, {"fc00::1", true}, {"fd12:3456::1", true},
		// CGNAT
		{"100.64.0.1", true}, {"100.127.255.254", true},
		// link-local and the cloud metadata services
		{"169.254.169.254", true}, {"169.254.0.1", true}, {"fe80::1", true}, {"168.63.129.16", true}, {"fd00:ec2::254", true},
		// unspecified, broadcast, multicast, reserved
		{"0.0.0.0", true}, {"0.1.2.3", true}, {"::", true}, {"255.255.255.255", true}, {"224.0.0.1", true}, {"ff02::1", true},
		{"240.0.0.1", true}, {"192.0.0.8", true}, {"192.0.2.1", true}, {"198.51.100.1", true}, {"203.0.113.1", true}, {"198.18.0.1", true},
		// translation and tunnel prefixes: NAT64, 6to4, Teredo, doc, discard
		{"64:ff9b::7f00:1", true}, {"64:ff9b::808:808", true}, {"2002:7f00:1::1", true}, {"2002:808:808::1", true}, {"2001::1", true},
		{"2001:db8::1", true}, {"100::1", true},
		// IPv4-compatible, SIIT-translated, site-local, 6to4 relay
		{"::127.0.0.1", true}, {"::7f00:1", true}, {"::ffff:0:7f00:1", true}, {"::ffff:0:a00:1", true}, {"fec0::1", true}, {"feff::1", true}, {"192.88.99.1", true},
		// IPv4-mapped IPv6 is judged as the v4 it wraps
		{"::ffff:127.0.0.1", true}, {"::ffff:10.0.0.1", true}, {"::ffff:169.254.169.254", true},
	} {
		a := netip.MustParseAddr(c.ip)
		if got := safefetch.BlockedAddr(a); got != c.blocked {
			t.Errorf("BlockedAddr(%s) = %v, want %v", c.ip, got, c.blocked)
		}
		if got := safefetch.BlockedIP(net.ParseIP(c.ip)); got != c.blocked {
			t.Errorf("BlockedIP(%s) = %v, want %v", c.ip, got, c.blocked)
		}
	}
}

func TestURLEncodingsAndSchemes(t *testing.T) {
	for _, bad := range []string{
		// odd IPv4 encodings of 127.0.0.1 and 169.254.169.254
		"http://2130706433/", "http://0x7f000001/", "http://0x7f.0.0.1/", "http://0177.0.0.1/", "http://017700000001/",
		"http://127.1/", "http://127.0.1/", "http://0/", "http://0.0.0.0x1/", "http://2852039166/", "http://0xa9fea9fe/",
		"http://0251.0376.0251.0376/", "http://127.0.0.1.:80/", "http://[::ffff:127.0.0.1]/", "http://[::ffff:7f00:1]/",
		"http://[fe80::1%25eth0]/", "http://127.0.0.1%2f@evil/", "http://１２７.０.０.１/", "http://127。0。0。1/",
		// scheme, credentials, no host
		"ftp://example.com/", "file:///etc/passwd", "gopher://example.com/", "javascript:alert(1)", "data:text/plain,hi", "//example.com/", "example.com/",
		"http://user:pw@example.com/", "http://user@example.com/", "http:///path", "http://",
		"http://exa mple.com/", "http://example.com\\@127.0.0.1/",
	} {
		if _, err := safefetch.CheckURL(bad); err == nil {
			t.Errorf("CheckURL(%q) accepted it", bad)
		}
	}
	for _, ok := range []string{"http://example.com/", "https://example.com:8443/a?b=c#d", "HTTP://EXAMPLE.COM/", "http://93.184.216.34/", "http://[2606:4700:4700::1111]/", "http://example.com./"} {
		if _, err := safefetch.CheckURL(ok); err != nil {
			t.Errorf("CheckURL(%q): %v", ok, err)
		}
	}
}

// fake is a fetcher whose names all "resolve" per table, and whose dials all
// land on one local server, recording the address it was asked to dial.
type fake struct {
	srv    *httptest.Server
	mu     sync.Mutex
	dialed []string
	calls  map[string]int
	dns    func(host string, call int) []net.IP
}

func newFake(t *testing.T, h http.HandlerFunc) (*fake, *safefetch.Fetcher) {
	f := &fake{srv: httptest.NewServer(h), calls: map[string]int{}}
	t.Cleanup(f.srv.Close)
	fe := &safefetch.Fetcher{
		Resolve: func(ctx context.Context, host string) ([]net.IP, error) {
			f.mu.Lock()
			f.calls[host]++
			n := f.calls[host]
			f.mu.Unlock()
			return f.dns(host, n), nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			f.mu.Lock()
			f.dialed = append(f.dialed, addr)
			f.mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, f.srv.Listener.Addr().String())
		},
	}
	f.dns = func(host string, call int) []net.IP {
		switch host {
		case "private.test":
			return []net.IP{net.ParseIP("10.0.0.5")}
		case "metadata.test":
			return []net.IP{net.ParseIP("169.254.169.254")}
		case "mixed.test":
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("127.0.0.1")}
		case "mapped.test":
			return []net.IP{net.ParseIP("::ffff:10.0.0.1")}
		case "nat64.test":
			return []net.IP{net.ParseIP("64:ff9b::7f00:1")}
		}
		return []net.IP{net.ParseIP("93.184.216.34")}
	}
	return f, fe
}

func TestPublicNamePinsTheCheckedAddress(t *testing.T) {
	f, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello") })
	res, err := fe.Get(context.Background(), "http://public.test/")
	if err != nil || res.Status != 200 || string(res.Body) != "hello" {
		t.Fatalf("%v %+v", err, res)
	}
	if len(f.dialed) != 1 || f.dialed[0] != "93.184.216.34:80" {
		t.Errorf("the dial was not to the checked address: %v", f.dialed)
	}
}

func TestInternalDestinationsAreRefused(t *testing.T) {
	f, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "SECRET") })
	loop := strings.TrimPrefix(f.srv.URL, "http://")
	for _, u := range []string{
		"http://" + loop + "/", "http://127.0.0.1/", "http://localhost.test/", "http://169.254.169.254/latest/meta-data/", "http://168.63.129.16/",
		"http://10.1.2.3/", "http://[::1]/", "http://[fd00::1]/", "http://[64:ff9b::7f00:1]/", "http://[2002:7f00:1::1]/",
		"http://private.test/", "http://metadata.test/", "http://mixed.test/", "http://mapped.test/", "http://nat64.test/",
	} {
		if strings.Contains(u, "localhost.test") {
			f.dns = func(host string, call int) []net.IP { return []net.IP{net.ParseIP("127.0.0.1")} }
		}
		res, err := fe.Get(context.Background(), u)
		if err == nil || strings.Contains(string(res.Body), "SECRET") {
			t.Errorf("%s was fetched: %v %+v", u, err, res)
		}
	}
	if len(f.dialed) != 0 {
		t.Errorf("a refused destination was dialled: %v", f.dialed)
	}
}

func TestRedirectsAreCheckedAtEveryHop(t *testing.T) {
	var target string
	f, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-internal":
			http.Redirect(w, r, target, http.StatusFound)
		case "/ok":
			fmt.Fprint(w, "fine")
		case "/two":
			http.Redirect(w, r, "/to-internal", http.StatusFound)
		default:
			fmt.Fprint(w, "x")
		}
	})
	for _, tgt := range []string{"http://127.0.0.1:1/", "http://169.254.169.254/latest/", "http://10.0.0.1/", "http://private.test/", "http://[::1]/", "http://2130706433/", "file:///etc/passwd", "ftp://example.com/", "http://u:p@public.test/"} {
		target = tgt
		for _, start := range []string{"/to-internal", "/two"} {
			if res, err := fe.Get(context.Background(), "http://public.test"+start); err == nil {
				t.Errorf("redirect to %s (via %s) was followed: %+v", tgt, start, res)
			}
		}
	}
	// a redirect to another public place is fine, and each hop re-resolves
	target = "http://other-public.test/ok"
	res, err := fe.Get(context.Background(), "http://public.test/to-internal")
	if err != nil || string(res.Body) != "fine" {
		t.Errorf("a public redirect failed: %v %+v", err, res)
	}
	if f.calls["other-public.test"] == 0 {
		t.Errorf("the redirect target was not resolved and checked")
	}
	// a loop is cut off
	f2, fe2 := newFake(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/again", http.StatusFound) })
	_ = f2
	if _, err := fe2.Get(context.Background(), "http://public.test/"); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Errorf("a redirect loop was not stopped: %v", err)
	}
}

// DNS rebinding: a name that answers public to the first lookup and private to
// the next. The address that is checked is the address that is dialled, and a
// second resolution is checked again.
func TestDNSRebinding(t *testing.T) {
	f, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "SECRET") })
	f.dns = func(host string, call int) []net.IP {
		if call == 1 {
			return []net.IP{net.ParseIP("93.184.216.34")}
		}
		return []net.IP{net.ParseIP("127.0.0.1")}
	}
	res, err := fe.Get(context.Background(), "http://rebind.test/")
	if err == nil || strings.Contains(string(res.Body), "SECRET") {
		t.Fatalf("a rebinding name reached the internal server: %v %+v", err, res)
	}
	for _, d := range f.dialed {
		if strings.HasPrefix(d, "127.") {
			t.Errorf("dialled the rebound address %s", d)
		}
	}
	// and when the second lookup is the same public address, the dial is that address, once
	f3, fe3 := newFake(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	f3.dns = func(host string, call int) []net.IP {
		return []net.IP{net.ParseIP(fmt.Sprintf("93.184.216.%d", 30+call))}
	}
	if _, err := fe3.Get(context.Background(), "http://moving.test/"); err != nil {
		t.Fatal(err)
	}
	if len(f3.dialed) != 1 {
		t.Errorf("dialled %v", f3.dialed)
	}
}

func TestSizeTimeAndRedirectCaps(t *testing.T) {
	_, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			w.Write(make([]byte, 3<<20))
		case "/exact":
			w.Write(make([]byte, 2<<20))
		case "/slow":
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
			fmt.Fprint(w, "late")
		}
	})
	if _, err := fe.Get(context.Background(), "http://public.test/big"); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("a 3 MiB body was accepted: %v", err)
	}
	if res, err := fe.Get(context.Background(), "http://public.test/exact"); err != nil || len(res.Body) != 2<<20 {
		t.Errorf("a body of exactly the cap was refused: %v", err)
	}
	fe.Timeout = 300 * time.Millisecond
	start := time.Now()
	if _, err := fe.Get(context.Background(), "http://public.test/slow"); err == nil {
		t.Errorf("a slow server was waited for")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("the time cap did not hold: %v", time.Since(start))
	}
	// a caller cannot ask for longer than the cap
	defer safefetch.SetMaxTimeout(300 * time.Millisecond)()
	fe.Timeout = time.Hour
	start = time.Now()
	if _, err := fe.Get(context.Background(), "http://public.test/slow"); err == nil {
		t.Errorf("a slow server was waited for when an hour was asked")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("the cap on the timeout did not hold: %v", time.Since(start))
	}
}

// Through the proxy the redirect hop is checked here: the proxy is not the
// only layer.
func TestRedirectToInternalNameThroughTheProxyIsRefused(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/r" {
			http.Redirect(w, r, "http://private.test/", http.StatusFound)
			return
		}
		fmt.Fprint(w, "INTERNAL")
	}))
	defer up.Close()
	// private.test is on the allow-list and the proxy's dial is mapped to a local
	// server, so the only thing standing between the redirect and it is the check here
	px := egressproxy.New([]string{"allowed.test:80", "private.test:80"})
	px.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
	}
	ps := httptest.NewServer(px)
	defer ps.Close()
	pu, _ := url.Parse(ps.URL)
	fe := &safefetch.Fetcher{Proxy: pu, Resolve: func(ctx context.Context, host string) ([]net.IP, error) {
		if host == "private.test" {
			return []net.IP{net.ParseIP("10.0.0.5")}, nil
		}
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}}
	res, err := fe.Get(context.Background(), "http://allowed.test/r")
	if err == nil || strings.Contains(string(res.Body), "INTERNAL") {
		t.Errorf("the redirect to an internal name was followed: %v %+v", err, res)
	}
	if hits != 1 {
		t.Errorf("the upstream was hit %d times, want 1 (the redirect only)", hits)
	}
}

func TestPerRunRateLimit(t *testing.T) {
	l := safefetch.NewLimiter(3, 5)
	for i := 0; i < 3; i++ {
		if err := l.Allow("r1"); err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
	}
	if err := l.Allow("r1"); err == nil {
		t.Errorf("a fourth fetch in a minute was allowed")
	}
	if err := l.Allow("r2"); err != nil {
		t.Errorf("another run is limited by r1's fetches: %v", err)
	}
	l2 := safefetch.NewLimiter(100, 2)
	_ = l2.Allow("r")
	_ = l2.Allow("r")
	if err := l2.Allow("r"); err == nil {
		t.Errorf("the per-run total was not enforced")
	}
}

// Through the allow-list proxy: the same list applies, and the destination is
// still checked here first.
func TestThroughTheEgressProxy(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "via-proxy") }))
	defer up.Close()
	px := egressproxy.New([]string{"allowed.test:80"})
	px.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
	}
	var denied []string
	px.OnDeny = func(h string) { denied = append(denied, h) }
	ps := httptest.NewServer(px)
	defer ps.Close()
	pu, _ := url.Parse(ps.URL)
	fe := &safefetch.Fetcher{Proxy: pu, Resolve: func(ctx context.Context, host string) ([]net.IP, error) {
		if host == "private.test" {
			return []net.IP{net.ParseIP("10.0.0.5")}, nil
		}
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}}
	res, err := fe.Get(context.Background(), "http://allowed.test/")
	if err != nil || string(res.Body) != "via-proxy" {
		t.Fatalf("allow-listed: %v %+v", err, res)
	}
	res, err = fe.Get(context.Background(), "http://unlisted.test/")
	if err != nil || res.Status != http.StatusForbidden {
		t.Errorf("a public host that is not on the allow-list: %v %+v", err, res)
	}
	if len(denied) == 0 {
		t.Errorf("the proxy did not refuse it")
	}
	if _, err := fe.Get(context.Background(), "http://private.test/"); err == nil {
		t.Errorf("a private name went to the proxy")
	}
}

// Client and Transport are for callers that do not write the HTTP code: every
// dial is the pinned, checked one and every redirect hop is checked.
func TestClientAndTransportRefuseInternalAndRedirects(t *testing.T) {
	var dialed []string
	f, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/r" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		fmt.Fprint(w, "ok")
	})
	_ = dialed
	cl := fe.Client(5 * time.Second)
	if resp, err := cl.Get("http://public.test/"); err != nil {
		t.Fatalf("public: %v", err)
	} else {
		resp.Body.Close()
	}
	n := len(f.dialed)
	for _, u := range []string{"http://127.0.0.1:1/", "http://private.test/", "http://metadata.test/", "http://[::1]/", "http://2130706433/", "ftp://public.test/"} {
		if resp, err := cl.Get(u); err == nil {
			resp.Body.Close()
			t.Errorf("the client reached %s", u)
		}
	}
	if len(f.dialed) != n {
		t.Errorf("a refused URL was dialled: %v", f.dialed[n:])
	}
	n = len(f.dialed)
	if resp, err := cl.Get("http://public.test/r"); err == nil {
		resp.Body.Close()
		t.Errorf("the redirect to the metadata host was followed")
	}
	for _, d := range f.dialed[n:] {
		if strings.HasPrefix(d, "169.254.") {
			t.Errorf("the redirect target was dialled: %v", f.dialed[n:])
		}
	}
	// the bare Transport (a client with its own redirect policy) refuses at the dial
	tr := fe.Transport()
	if resp, err := (&http.Client{Transport: tr}).Get("http://metadata.test/"); err == nil {
		resp.Body.Close()
		t.Errorf("the transport reached the metadata host")
	}
}

func TestCheckEndpointAtSaveTime(t *testing.T) {
	_, fe := newFake(t, func(w http.ResponseWriter, r *http.Request) {})
	ctx := context.Background()
	for _, bad := range []string{"https://private.test/", "https://metadata.test/x", "https://127.0.0.1/", "https://2130706433/", "http://public.test/", "https://public.test/#f", "https://u:p@public.test/", "ftp://public.test/"} {
		if err := fe.CheckEndpoint(ctx, bad, false); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	if err := fe.CheckEndpoint(ctx, "https://public.test/mcp", false); err != nil {
		t.Errorf("public https: %v", err)
	}
	if err := fe.CheckEndpoint(ctx, "http://public.test/mcp", true); err != nil {
		t.Errorf("http allowed on request: %v", err)
	}
}
