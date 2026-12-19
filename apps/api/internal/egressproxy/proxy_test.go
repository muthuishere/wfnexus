package egressproxy

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOnlyAllowListedHostsAreReached(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "model says hi") }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	p0 := New([]string{u.Host})
	p0.Dial = (&net.Dialer{}).DialContext // the fake upstream is on loopback, which SafeDial refuses
	px := httptest.NewServer(p0)
	defer px.Close()
	pu, _ := url.Parse(px.URL)

	// plain http through the proxy: allowed host works
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	resp, err := c.Get(up.URL)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("allowed host: %v %v", resp, err)
	}
	// a host that is not listed is refused with 403
	resp, err = c.Get("http://203.0.113.9:8080/")
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("denied host: %v %v", resp, err)
	}
	// CONNECT: refused for an unlisted host, tunnelled for a listed one
	for host, want := range map[string]string{"203.0.113.9:443": "403", u.Host: "200"} {
		conn, err := net.Dial("tcp", pu.Host)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
		line, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		if !strings.Contains(line, " "+want+" ") {
			t.Errorf("CONNECT %s: %q, want %s", host, line, want)
		}
	}
}

func TestAllowListedNamesThatResolveToPrivateAddressesAreRefused(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "internal") }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	_, port, _ := net.SplitHostPort(u.Host)
	for _, host := range []string{"localhost", "127.0.0.1", "169.254.169.254", "10.1.2.3", "[::1]"} {
		allow := host + ":" + port
		if host == "[::1]" {
			allow = "[::1]:" + port
		}
		var denied []string
		px := New([]string{allow})
		px.OnDeny = func(h string) { denied = append(denied, h) }
		srv := httptest.NewServer(px)
		pu, _ := url.Parse(srv.URL)
		conn, err := net.Dial("tcp", pu.Host)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", allow, allow)
		line, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		srv.Close()
		if !strings.Contains(line, " 403 ") {
			t.Errorf("%s is on the allow-list but is a non-public address: %q", host, line)
		}
	}
	for ip, want := range map[string]bool{"8.8.8.8": false, "1.1.1.1": false, "10.0.0.1": true, "172.16.5.4": true, "192.168.1.1": true,
		"100.64.0.1": true, "169.254.169.254": true, "127.0.0.1": true, "0.0.0.0": true, "::1": true, "fd00::1": true, "fe80::1": true, "::ffff:10.0.0.1": true, "2606:4700::1111": false} {
		if got := BlockedIP(net.ParseIP(ip)); got != want {
			t.Errorf("BlockedIP(%s) = %v, want %v", ip, got, want)
		}
	}
}
