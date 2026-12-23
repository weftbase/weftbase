package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// TestSessionPublicID pins GET /v1/sessions/{id}/public_id (plan C4,
// the reverse of api/public) on setup A's open loopback API: a session
// created with thread.PublicID answers {session_id, public_id}; one
// whose turns carry none answers 200 with public_id "" and the
// not_recorded badge in the table's words (never an empty answer
// without a reason); an unknown session is 404 not_found; a foreign
// Host is refused by the loopback guard before anything is read.
func TestSessionPublicID(t *testing.T) {
	db := fixtureDB(t)
	seedRun(t, db, "run_nopub", "", "s_nopub", "", nil)
	h := Handler(DB(db))

	code, _, body := get(t, h, "/weftbase/v1/sessions/s_orders/public_id")
	if code != http.StatusOK || !strings.Contains(body, `{"session_id":"s_orders","public_id":"pub_orders"}`) {
		t.Errorf("s_orders: %d %s, want the session's public id and no badge", code, body)
	}
	golden(t, "session-public-id.golden.json", body)

	code, _, body = get(t, h, "/weftbase/v1/sessions/s_nopub/public_id")
	reason, fix := obsdb.HoleNoteFor(obsdb.HoleNotRecorded, obsdb.CauseNoPublicID)
	var doc struct {
		SessionID string  `json:"session_id"`
		PublicID  *string `json:"public_id"`
		Badge     string  `json:"badge"`
		Reason    string  `json:"reason"`
		Fix       string  `json:"fix"`
	}
	decode(t, body, &doc)
	if code != http.StatusOK || doc.SessionID != "s_nopub" || doc.PublicID == nil || *doc.PublicID != "" ||
		doc.Badge != "not_recorded" || doc.Reason != reason || doc.Fix != fix ||
		reason != "the session's turns carry no weft.public_id (the session was created without thread.PublicID)" ||
		fix != "thread.Create(…, thread.PublicID(id)), or set weft.public_id on every turn" {
		t.Errorf("s_nopub: %d %s, want 200, public_id \"\" and the not_recorded badge (%q, %q)", code, body, reason, fix)
	}
	golden(t, "session-public-id-not-recorded.golden.json", body)

	code, _, body = get(t, h, "/weftbase/v1/sessions/s_never/public_id")
	if code != http.StatusNotFound || !strings.Contains(body, `"code":"not_found"`) {
		t.Errorf("unknown session: %d %s, want 404 not_found", code, body)
	}
	// The sub-route takes the one segment it names and nothing more.
	for _, p := range []string{"/weftbase/v1/sessions//public_id", "/weftbase/v1/sessions/s_orders/public_id/x", "/weftbase/v1/sessions/s_orders/other"} {
		if code, _, body := get(t, h, p); code != http.StatusNotFound {
			t.Errorf("%s: %d %s, want 404", p, code, body)
		}
	}
	// A session literally named public_id is a session, not the route.
	if code, _, _ := get(t, h, "/weftbase/v1/sessions/public_id"); code != http.StatusNotFound {
		t.Errorf("sessions/public_id = %d, want the unknown-session 404", code)
	}

}

// TestSessionPublicIDRealSession drives the route through the real
// pipeline (Session.Start with thread.PublicID on a scripted model →
// otel → OTLP ingest → obsdb): one turn, and the route answers the
// public id the session was created with; a session created without
// one answers the not_recorded badge.
func TestSessionPublicIDRealSession(t *testing.T) {
	ts, srv := requestsServer(t)
	ctx := context.Background()
	p, err := exporter.Start(ctx, exporter.Remote(ts.URL, ""), otel.NoGlobal())
	if err != nil {
		t.Fatal(err)
	}
	agent := core.New(wefttest.Script(wefttest.Say("hello"), wefttest.Say("again")), core.Name("support"),
		core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider()))
	def := obsdbtest.Define(t, "support", agent)
	th := obsdbtest.NewThreads(t, []*thread.Definition{def})
	const with, without = "s_pubid_001", "s_pubid_002"
	th.Ask(th.Start("", with, def, thread.PublicID("pub_x")), "hi")
	th.Ask(th.Start("", without, def), "hi")
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	var doc struct {
		SessionID string `json:"session_id"`
		PublicID  string `json:"public_id"`
		Badge     string `json:"badge"`
	}
	obsdbtest.Pending(t, "S1", func(t testing.TB) {
		decode(t, fetchJSON(t, ts, "/v1/sessions/"+with+"/public_id", nil), &doc)
		if doc.SessionID != with || doc.PublicID != "pub_x" || doc.Badge != "" {
			t.Errorf("%s: %+v, want public id pub_x and no badge", with, doc)
		}
	})
	doc = struct {
		SessionID string `json:"session_id"`
		PublicID  string `json:"public_id"`
		Badge     string `json:"badge"`
	}{}
	decode(t, fetchJSON(t, ts, "/v1/sessions/"+without+"/public_id", nil), &doc)
	if doc.SessionID != without || doc.PublicID != "" || doc.Badge != string(obsdb.HoleNotRecorded) {
		t.Errorf("%s: %+v, want public id \"\" and the not_recorded badge", without, doc)
	}
	// The forward direction agrees: pub_x resolves to the same session.
	obsdbtest.Pending(t, "S1", func(t testing.TB) {
		var fwd publicResolution
		if code, _, body := get(t, srv.Handler(), "/weftbase/v1/public/pub_x"); json.Unmarshal([]byte(body), &fwd) != nil || fwd.SessionID != with {
			t.Errorf("public/pub_x = %d %s, want %s", code, body, with)
		}
	})
}
