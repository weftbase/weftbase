package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// TestSessionNamespaces: one session id in the ledger and in two
// namespaces of the trace store is three sessions on every route:
// listed apart, read apart, and deleted one at a time. The ledger's
// words and rows are the empty namespace's.
func TestSessionNamespaces(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	seedRun(t, f.traces, "r_none", "", "s_same", "", nil)
	time.Sleep(2 * time.Millisecond) // a last_seen each: the cursor's order
	queued, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", SessionID: "s_same", Input: wire.Input{Prompt: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	seedRun(t, f.traces, "r_acme", "", "s_same", "", map[string]any{"weft.session.namespace": "acme"})
	time.Sleep(2 * time.Millisecond)
	seedRun(t, f.traces, "r_globex", "", "s_same", "", map[string]any{"weft.session.namespace": "globex"})

	do := func(method, path string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec.Code, rec.Body.String()
	}
	type page struct {
		Total    int `json:"total"`
		Sessions []struct {
			ID        string `json:"session_id"`
			Namespace string `json:"namespace"`
			Status    string `json:"status"`
		} `json:"sessions"`
		NextBefore          *time.Time `json:"next_before"`
		NextBeforeID        string     `json:"next_before_id"`
		NextBeforeNamespace string     `json:"next_before_namespace"`
	}
	list := func(q string) (p page) {
		t.Helper()
		code, body := do("GET", "/v1/sessions?"+q)
		if code != http.StatusOK || json.Unmarshal([]byte(body), &p) != nil {
			t.Fatalf("GET sessions?%s: %d %s", q, code, body)
		}
		return p
	}
	words := func(p page) string {
		var out []string
		for _, s := range p.Sessions {
			out = append(out, s.Namespace+"/"+s.ID+":"+s.Status)
		}
		return strings.Join(out, " ")
	}
	if got, want := words(list("")), "globex/s_same:succeeded acme/s_same:succeeded /s_same:queued"; got != want {
		t.Errorf("sessions = %q, want %q", got, want)
	}
	if got, want := words(list("namespace=acme")), "acme/s_same:succeeded"; got != want {
		t.Errorf("sessions of acme = %q, want %q", got, want)
	}
	if got, want := words(list("namespace=")), "/s_same:queued"; got != want {
		t.Errorf("sessions of no namespace = %q, want %q", got, want)
	}
	// The cursor names the namespace: a page of one never repeats or
	// skips a session of the same id.
	var paged []string
	q := "limit=1"
	for range 4 {
		p := list(q)
		if len(p.Sessions) == 0 {
			break
		}
		paged = append(paged, words(p))
		if p.NextBefore == nil {
			break
		}
		q = "limit=1&before=" + esc(p.NextBefore.Format(time.RFC3339Nano)) + "&before_id=" + p.NextBeforeID + "&before_namespace=" + p.NextBeforeNamespace
	}
	if got, want := strings.Join(paged, " "), words(list("")); got != want {
		t.Errorf("paged one by one = %q, want %q", got, want)
	}

	runs := func(ns string) string {
		t.Helper()
		code, body := do("GET", "/v1/sessions/s_same/turns?namespace="+ns)
		if code == http.StatusNotFound {
			return "404"
		}
		var doc struct {
			Namespace string
			Turns     []struct{ Runs []struct{ ID string } }
		}
		if code != http.StatusOK || json.Unmarshal([]byte(body), &doc) != nil {
			t.Fatalf("GET session in %q: %d %s", ns, code, body)
		}
		var ids []string
		for _, turn := range doc.Turns {
			for _, r := range turn.Runs {
				if r.ID != queued.ID {
					ids = append(ids, doc.Namespace+"/"+r.ID)
				}
			}
		}
		return strings.Join(ids, " ")
	}
	want := map[string]string{"": "/r_none", "acme": "acme/r_acme", "globex": "globex/r_globex", "initech": "404"}
	check := func(when string) {
		t.Helper()
		for ns, w := range want {
			if got := runs(ns); got != w {
				t.Errorf("%s: session of namespace %q = %q, want %q", when, ns, got, w)
			}
		}
	}
	check("before any delete")

	// The ledger holds a run of the empty namespace's session in hand:
	// that delete is refused, acme's is not, and takes acme's alone.
	if code, body := do("DELETE", "/v1/sessions/s_same"); code != http.StatusConflict {
		t.Errorf("DELETE of the ledger's session with a queued run: %d %s, want 409", code, body)
	}
	code, body := do("DELETE", "/v1/sessions/s_same?namespace=acme")
	var doc deleteDoc
	if err := json.Unmarshal([]byte(body), &doc); code != http.StatusOK || err != nil || doc.Namespace != "acme" || doc.LedgerRuns != 0 ||
		len(doc.RunIDs) != 1 || doc.RunIDs[0] != "r_acme" {
		t.Errorf("DELETE of acme's: %d %s", code, body)
	}
	want["acme"] = "404"
	check("after acme's delete")
	if _, err := f.ledger.Get(ctx, f.s, queued.ID); err != nil {
		t.Errorf("the ledger's run after acme's delete: %v", err)
	}
	if code, _ := do("DELETE", "/v1/sessions/s_same?namespace=acme"); code != http.StatusNotFound {
		t.Errorf("a second DELETE of acme's = %d, want 404", code)
	}
	evs, err := events.New(f.control).After(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	audited := 0
	for _, e := range evs {
		if e.Type == "session.deleted" {
			audited++
			if !strings.Contains(string(e.Data), "acme") {
				t.Errorf("session.deleted = %s, want its namespace", e.Data)
			}
		}
	}
	if audited != 1 {
		t.Errorf("%d session.deleted events, want 1", audited)
	}
}

// TestDeleteRunlessSession: rows of a session no run stands for (a late
// session record) name no owner the ledger can check, so a tenant's
// caller is told there is no such session; a project-level one deletes
// them.
func TestDeleteRunlessSession(t *testing.T) {
	f := newLedgerFixture(t)
	if err := f.traces.Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{{Time: f.at, EventName: "weft.thread",
		Body: `{"kind":"receipt","session":"s_late"}`, Attrs: map[string]any{"weft.record": "thread", "weft.session.id": "s_late", "weft.run.id": "t:1"}}}}); err != nil {
		t.Fatal(err)
	}
	other, err := f.s.Within("ten_other")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range New(DB(f.traces), Ledger(f.ledger)).Routes() {
		mux.Handle(r.Method+" "+r.Pattern, r.Handler)
	}
	del := func(ctx context.Context) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("DELETE", "/v1/sessions/s_late", nil).WithContext(ctx))
		return rec.Code
	}
	if code := del(authz.With(context.Background(), localPrincipal, other)); code != http.StatusNotFound {
		t.Errorf("a tenant's DELETE = %d, want 404", code)
	}
	if code := del(authz.With(context.Background(), localPrincipal, f.s)); code != http.StatusOK {
		t.Errorf("a project's DELETE = %d, want 200", code)
	}
}
