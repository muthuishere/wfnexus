package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A signed-out deep link goes through the identity provider and lands back on
// exactly that page, same-origin only (signinreturn.go).

// oauthFlowReturn is oauthFlow with ?return= on the start, the callback's own
// query extended by extra.
func oauthFlowReturn(t *testing.T, h http.Handler, ret, extra string, edit func([]*http.Cookie) []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	start := httptest.NewRecorder()
	h.ServeHTTP(start, httptest.NewRequest("GET", "/api/auth/oauth/sso/start?return="+url.QueryEscape(ret), nil))
	if start.Code != 302 {
		t.Fatalf("start: %d %s", start.Code, start.Body)
	}
	loc, _ := url.Parse(start.Header().Get("Location"))
	res, err := http.Get(loc.String())
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("authorize: %v %v", res, err)
	}
	res.Body.Close()
	cookies := start.Result().Cookies()
	if edit != nil {
		cookies = edit(cookies)
	}
	cb := httptest.NewRequest("GET", "/api/auth/oauth/sso/callback?code=good&state="+url.QueryEscape(loc.Query().Get("state"))+extra, nil)
	for _, c := range cookies {
		cb.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, cb)
	return w
}

func TestSignInReturnsToTheDeepLink(t *testing.T) {
	for i, ret := range []string{
		"/",
		"/projects",
		"/#/projects/acme/workflows/demo%2Fchecks?tab=runs",
		"/runs/1f2e?x=1&y=two",
		"/login?breakglass=1",
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			h := oidcServer(t, newMockOP(t, "s3cret-value"))
			w := oauthFlowReturn(t, h, ret, "", nil)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != ret {
				t.Fatalf("callback: %d Location %q, want %q", w.Code, w.Header().Get("Location"), ret)
			}
			if oauthSession(w) == "" {
				t.Fatal("no session")
			}
		})
	}
	t.Run("no return", func(t *testing.T) {
		h := oidcServer(t, newMockOP(t, "s3cret-value"))
		if w, _ := oauthFlow(t, h, "sso", nil); w.Header().Get("Location") != "/" {
			t.Fatalf("Location %q", w.Header().Get("Location"))
		}
	})
	t.Run("normalised", func(t *testing.T) {
		// safeReturn itself, since its value is what the ticket stores
		// (http.Redirect would clean a Location again on the way out).
		for in, want := range map[string]string{"/a/./b/../c?q=1": "/a/c?q=1", "/a/../../x": "/x", "/p//q#/r": "/p/q#/r"} {
			if got := safeReturn(in); got != want {
				t.Errorf("safeReturn(%q) = %q, want %q", in, got, want)
			}
		}
		h := oidcServer(t, newMockOP(t, "s3cret-value"))
		if w := oauthFlowReturn(t, h, "/a/./b/../c?q=1", "", nil); w.Header().Get("Location") != "/a/c?q=1" {
			t.Fatalf("Location %q", w.Header().Get("Location"))
		}
	})
}

// Every open-redirect shape signs the person in and lands on "/".
func TestSignInReturnRefusesOtherOrigins(t *testing.T) {
	attempts := []string{
		"//evil.example", "///evil.example", "https://evil.example", "http:evil.example", "HTTPS://evil.example/x",
		`/\evil.example`, `\\evil.example`, "%2F%2Fevil.example", "/%2F%2Fevil.example", "%2f%2fevil.example",
		"/%5Cevil.example", "/%5cevil.example", "%5C%5Cevil.example", "/%252F%252Fevil.example", "/%25255Cevil",
		"javascript:alert(1)", "JaVaScRiPt:alert(1)", "data:text/html,x", " /projects", "/projects\r\nLocation: //evil",
		"/a\x00b", "/a\tb", "/%0d%0aSet-Cookie:x=1", "evil.example", "../etc", "/" + strings.Repeat("a", maxReturnLen),
		"/x?" + strings.Repeat("q", maxReturnLen), "/%zz",
	}
	h := oidcServer(t, newMockOP(t, "s3cret-value"))
	for _, ret := range attempts {
		if got := safeReturn(ret); got != "/" {
			t.Errorf("safeReturn(%q) = %q, want /", ret, got)
		}
	}
	for _, ret := range attempts {
		w := oauthFlowReturn(t, h, ret, "", nil)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
			t.Errorf("return %q: %d Location %q, want /", ret, w.Code, w.Header().Get("Location"))
		}
	}
}

// The return is inside the signed ticket: re-signing a changed one with
// another key fails the sign-in, and nothing on the callback (a ?return=, a
// cookie of that name) changes where it lands.
func TestSignInReturnCannotBeChangedBetweenStartAndCallback(t *testing.T) {
	h := oidcServer(t, newMockOP(t, "s3cret-value"))
	forged := reseal([]byte("not-this-servers-key-0123456789ab"), func(tk *oauthTicket) { tk.Return = "/elsewhere" })
	if w := oauthFlowReturn(t, h, "/projects", "", forged); w.Code != 400 || w.Header().Get("Location") != "" {
		t.Fatalf("a re-signed ticket: %d Location %q", w.Code, w.Header().Get("Location"))
	}
	edited := func(cs []*http.Cookie) []*http.Cookie {
		for _, c := range cs {
			if c.Name == oauthCookieName {
				payload, sig, _ := strings.Cut(c.Value, ".")
				c.Value = payload + "x." + sig
			}
		}
		return cs
	}
	if w := oauthFlowReturn(t, h, "/projects", "", edited); w.Code != 400 {
		t.Fatalf("an edited ticket: %d", w.Code)
	}
	extra := func(cs []*http.Cookie) []*http.Cookie {
		return append(cs, &http.Cookie{Name: "return", Value: "//evil.example"}, &http.Cookie{Name: "wfx_return", Value: "//evil.example"})
	}
	w := oauthFlowReturn(t, h, "/projects", "&return=%2F%2Fevil.example&r=%2Fother", extra)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/projects" {
		t.Fatalf("the callback's own query or cookies moved the return: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// The callback checks the return again: even a ticket this server signed that
// carries another origin (an older build, a key leak) lands on "/".
func TestSignInReturnIsCheckedAgainAtTheCallback(t *testing.T) {
	h := oidcServer(t, newMockOP(t, "s3cret-value"))
	for _, ret := range []string{"//evil.example", "https://evil.example", `/\evil.example`} {
		w := oauthFlowReturn(t, h, "/projects", "", reseal(fixedJWTKey, func(tk *oauthTicket) { tk.Return = ret }))
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
			t.Fatalf("a signed ticket returning to %q: %d Location %q", ret, w.Code, w.Header().Get("Location"))
		}
	}
}
