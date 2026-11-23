package api

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
)

// A 5xx answer is never the error's own text. Those errors come from the
// store, the driver or a provider, and their text (constraint and relation
// names, SQL, quoted input) is not for a client, least of all one tenant's
// person on a server that holds others. The client gets "internal error" and a
// request id; the log gets the id and the real error, so the two can be
// matched. 4xx messages are written for the caller and are sent as they are.

// requestIDHeader carries the id on every response.
const requestIDHeader = "X-Request-Id"

// errInternal is the whole body of every 5xx.
const errInternal = "internal error"

// withRequestID gives every request an id of its own, on the response header
// from the start, so a 5xx written anywhere below can name it. It is random,
// never the router's id (which carries the host name).
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(requestIDHeader, newRequestID())
		next.ServeHTTP(w, r)
	})
}

func newRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// writeInternal answers a 5xx: generic to the client, the detail to the log.
func writeInternal(w http.ResponseWriter, code int, err error) {
	writeFixed(w, code, errInternal, err)
}

// writeFixed answers with a message written for the caller, never the error's
// own text, and logs that text with the request id. For a 4xx whose cause is
// the store (not found, a conflict) or anything else the caller must not read.
func writeFixed(w http.ResponseWriter, code int, msg string, err error) {
	id := requestIDOf(w)
	log.Printf("api: %d request %s: %v", code, id, err)
	writeJSON(w, code, map[string]any{"error": msg, "requestId": id})
}

func requestIDOf(w http.ResponseWriter) string {
	id := w.Header().Get(requestIDHeader)
	if id == "" {
		id = newRequestID()
		w.Header().Set(requestIDHeader, id)
	}
	return id
}
