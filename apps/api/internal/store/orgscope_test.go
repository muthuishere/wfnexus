package store

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The store half of organization scoping (#189), on both stores: production
// runs on SQLite, development and shared deployments on Postgres, and the
// tenant filters are SQL the two dialects must read alike.

// Bindings are read in one query; a project not bound is the default
// tenant's, which ProjectTenant also says.
func TestProjectTenantsReadsEveryBinding(t *testing.T) {
	bothDialects(t, func(t *testing.T, st *Store) {
		ctx := context.Background()
		sfx := uuid.NewString()[:8]
		ta, pa, free := "pt-"+sfx, "pp-"+sfx, "pf-"+sfx
		if _, err := st.CreateTenant(ctx, ta, ta); err != nil {
			t.Fatal(err)
		}
		if err := st.BindProject(ctx, ta, pa); err != nil {
			t.Fatal(err)
		}
		m, err := st.ProjectTenants(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if m[pa] != ta {
			t.Errorf("ProjectTenants[%s] = %q, want %q", pa, m[pa], ta)
		}
		if _, ok := m[free]; ok {
			t.Errorf("an unbound project is in the bindings")
		}
		if got, err := st.ProjectTenant(ctx, free); err != nil || got != DefaultTenant {
			t.Errorf("ProjectTenant(unbound) = %q %v, want %q", got, err, DefaultTenant)
		}
	})
}

// A tenant's people's providers, once each; a tenant with no people has none.
func TestTenantPeopleProviders(t *testing.T) {
	bothDialects(t, func(t *testing.T, st *Store) {
		ctx := context.Background()
		sfx := uuid.NewString()[:8]
		ta, empty := "tp-"+sfx, "te-"+sfx
		for _, id := range []string{ta, empty} {
			if _, err := st.CreateTenant(ctx, id, id); err != nil {
				t.Fatal(err)
			}
		}
		for i, prov := range []string{"sso", "sso", "corp"} {
			u := &User{Name: "tp-" + sfx + "-" + string(rune('a'+i))}
			if err := st.CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			if ok, err := st.SetSubject(ctx, u.ID, prov, u.Name); err != nil || !ok {
				t.Fatalf("SetSubject: %v %v", ok, err)
			}
			if err := st.BindUserTenant(ctx, u.ID, ta, "member"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.TenantPeopleProviders(ctx, ta)
		sort.Strings(got)
		if err != nil || len(got) != 2 || got[0] != "corp" || got[1] != "sso" {
			t.Errorf("TenantPeopleProviders = %v %v, want [corp sso]", got, err)
		}
		if got, err := st.TenantPeopleProviders(ctx, empty); err != nil || len(got) != 0 {
			t.Errorf("a tenant with no people: %v %v", got, err)
		}
	})
}

// A run listing confined to a tenant shows only its runs — even to a caller
// whose grants name another tenant's workflow — and a tenant-wide one shows
// all of them; metrics count one tenant's runs and leave the runners out.
func TestTenantConfinedRunListingAndMetrics(t *testing.T) {
	bothDialects(t, func(t *testing.T, st *Store) {
		ctx := context.Background()
		sfx := uuid.NewString()[:8]
		ta, tb := "ra-"+sfx, "rb-"+sfx
		pa, pb := "rpa-"+sfx, "rpb-"+sfx
		for tn, p := range map[string]string{ta: pa, tb: pb} {
			if _, err := st.CreateTenant(ctx, tn, tn); err != nil {
				t.Fatal(err)
			}
			if err := st.BindProject(ctx, tn, p); err != nil {
				t.Fatal(err)
			}
		}
		mk := func(project, wf string) *Run {
			r, err := st.CreateRun(ctx, project, wf, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		ra := mk(pa, "wa-"+sfx)
		for i := 0; i < 3; i++ {
			mk(pb, "wb-"+sfx)
		}
		_ = st.UpdateRun(ctx, ra.ID, "queued", "", "")
		if err := st.RegisterWorker(ctx, &Worker{Name: "w-" + sfx}, "h-"+sfx); err != nil {
			t.Fatal(err)
		}

		// A grant on tenant b's workflow does not reach across.
		got, err := st.FindRuns(ctx, RunFilter{Visible: &Visibility{TriggeredBy: "x", Workflows: []string{"wb-" + sfx}, Tenant: ta}})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("a grant on another tenant's workflow listed %d runs", len(got))
		}
		got, err = st.FindRuns(ctx, RunFilter{Visible: &Visibility{Tenant: ta, TenantWide: true}})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != ra.ID {
			t.Errorf("tenant-wide listing of %s: %d runs", ta, len(got))
		}

		m, err := st.MetricsFor(ctx, "24h", time.Now().Add(time.Minute), ta)
		if err != nil {
			t.Fatal(err)
		}
		if m.Runs.Total != 1 || m.Queue.RunsQueued != 1 {
			t.Errorf("metrics for %s: total %d, queued %d; want 1, 1", ta, m.Runs.Total, m.Queue.RunsQueued)
		}
		if m.Workers.Total != 0 || len(m.Workers.Workers) != 0 || m.Queue.JobsQueued != 0 {
			t.Errorf("an organization's metrics show the server's runners: %+v", m.Workers)
		}
		all, err := st.MetricsFor(ctx, "24h", time.Now().Add(time.Minute), "")
		if err != nil {
			t.Fatal(err)
		}
		if all.Runs.Total < 4 || all.Workers.Total < 1 {
			t.Errorf("every tenant's metrics: total %d, workers %d", all.Runs.Total, all.Workers.Total)
		}
	})
}

// A step-state prefix is matched exactly and case-sensitively on both
// stores: % and _ are characters, not wildcards, and case matters (#189).
func TestListStateByPrefixIsExact(t *testing.T) {
	bothDialects(t, func(t *testing.T, st *Store) {
		ctx := context.Background()
		sfx := uuid.NewString()[:8]
		own := "pfx-" + sfx + "/wf"
		other := "PFX-" + sfx + "/wf"
		for _, n := range []string{own + "/a", own + "/b", other + "/a", "pfx_" + sfx + "/wf/a"} {
			if err := st.PutState(ctx, "step", n, "k", n); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.ListStateByPrefix(ctx, "step", own+"/")
		if err != nil || len(got) != 2 {
			t.Fatalf("exact prefix: %d rows %v, want 2", len(got), err)
		}
		for _, p := range []string{"%", "_", "pfx-" + sfx + "%", "pfx_" + sfx + "/", "PFX-" + sfx + "/wf/a", strings.ToUpper(own) + "/x"} {
			got, err := st.ListStateByPrefix(ctx, "step", p)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range got {
				if !strings.HasPrefix(v.ScopeName, p) {
					t.Errorf("prefix %q matched %q", p, v.ScopeName)
				}
			}
		}
		if got, _ := st.ListStateByPrefix(ctx, "step", "%"); len(got) != 0 {
			t.Errorf(`prefix "%%" matched %d rows`, len(got))
		}
		// The empty prefix is the whole scope (the engine lists a module
		// service scope that way).
		if got, _ := st.ListStateByPrefix(ctx, "step", ""); len(got) < 4 {
			t.Errorf("the empty prefix: %d rows, want the whole scope", len(got))
		}
		if got, _ := st.ListStateByPrefix(ctx, "step", "PFX-"+sfx+"/wf/"); len(got) != 1 {
			t.Errorf("the upper-case workflow's own prefix: %d rows, want 1", len(got))
		}
	})
}
