package api

import (
	"net/url"
	"path"
	"strings"
)

// Where a sign-in returns to (GET /api/auth/oauth/{provider}/start?return=).
//
// A deep link opened signed out goes through the identity provider and lands
// back on exactly that page. The address is the caller's, so it is the
// classic open redirect unless it is held to this server: safeReturn accepts
// only a same-origin path, and turns anything else into "/" (never an error,
// so a bad link still signs the person in). The accepted value travels inside
// the signed sign-in ticket (providers.go), so nothing between start and
// callback can change it.

// maxReturnLen caps the return address, before and after normalising.
const maxReturnLen = 2048

// safeReturn is raw as a same-origin path (with its query and fragment), or
// "/" when it is not one.
func safeReturn(raw string) string {
	if raw == "" || len(raw) > maxReturnLen {
		return "/"
	}
	// Every decoding of it must still be a plain local path: "%2F%2Fevil"
	// and "/%5Cevil" are "//evil" and "/\evil" to someone.
	s := raw
	for i := 0; ; i++ {
		if !localPath(s) {
			return "/"
		}
		d, err := url.PathUnescape(s)
		if err != nil {
			return "/"
		}
		if d == s {
			break
		}
		if i == 3 { // still decoding: nothing a person links to
			return "/"
		}
		s = d
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "/"
	}
	p := path.Clean(u.EscapedPath()) // "/a/../b" is "/b"; encoded slashes stay encoded
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "/"
	}
	out := p
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if f := u.EscapedFragment(); f != "" {
		out += "#" + f
	}
	if len(out) > maxReturnLen || !localPath(out) {
		return "/"
	}
	return out
}

// localPath: starts with exactly one "/", and has no backslash and no control
// character anywhere.
func localPath(s string) bool {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	return true
}
