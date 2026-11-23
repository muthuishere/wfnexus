package api

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
)

// A 5xx body is "internal error" and a request id, never the driver's text;
// the log has the id and the real error. Forced here with real store errors:
// the tables these routes read are dropped, so SQLite answers with relation
// names, exactly the text that must not reach a client.
func TestA5xxBodyIsGenericAndTheLogHasTheDetail(t *testing.T) {
	h, st := testServer(t, remoteAddr)
	boss := user(t, st, "boss", RoleSuperadmin, "")
	for _, table := range []string{"workflow_runs", "model_prices", "state_vars"} {
		execSQL(t, st, "DROP TABLE IF EXISTS "+table)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	routes := []string{"/api/runs", "/api/metrics", "/api/prices", "/api/state"}
	for _, path := range routes {
		res := do(h, "GET", path, boss, nil)
		if res.Code < 500 {
			t.Errorf("%s: want a forced 5xx, got %d %s", path, res.Code, res.Body)
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v %s", path, err, res.Body)
		}
		id, _ := body["requestId"].(string)
		if body["error"] != "internal error" || len(body) != 2 || len(id) != 16 {
			t.Fatalf("%s: body %s", path, res.Body)
		}
		if res.Header().Get("X-Request-Id") != id {
			t.Fatalf("%s: header id %q, body id %q", path, res.Header().Get("X-Request-Id"), id)
		}
		for _, leak := range []string{"no such table", "sql", "SELECT", "runs", "prices"} {
			if strings.Contains(res.Body.String(), leak) {
				t.Fatalf("%s: the body leaks %q: %s", path, leak, res.Body)
			}
		}
		line := ""
		for _, l := range strings.Split(logged.String(), "\n") {
			if strings.Contains(l, "request "+id+":") {
				line = l
			}
		}
		if !strings.Contains(line, "no such table") {
			t.Fatalf("%s: the log has no detail for request %s:\n%s", path, id, logged.String())
		}
	}
}

// A 4xx message is written for the caller and is sent as it is.
func TestA4xxMessageIsKept(t *testing.T) {
	h, st := testServer(t, remoteAddr)
	boss := user(t, st, "boss", RoleSuperadmin, "")
	res := do(h, "GET", "/api/metrics?window=1y", boss, nil)
	if res.Code != 400 || !strings.Contains(res.Body.String(), "window must be one of") {
		t.Fatalf("a 4xx message changed: %d %s", res.Code, res.Body)
	}
	if res.Header().Get("X-Request-Id") == "" {
		t.Fatal("no request id on a response")
	}
}
