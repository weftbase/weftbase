package v1

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// TestLiveSessionFrames: what changes a session and is no run of it — a
// call that ends after its run, a record of the state log — is one
// `event: session` frame naming the turn, whoever publishes: the
// database, or ingest for one that has no hub. A subagent session's
// record is its parent's too: the parent's turn waits for the subagent's
// call (TestHeldCallOfAChildSession), and nothing of the parent moves.
func TestLiveSessionFrames(t *testing.T) {
	key := obsdb.SessionKey{Namespace: "acme", ID: "s_live"}
	trace := obsdb.TurnTrace(key, "t:0001")
	// A call, its step's id its run, and the receipt of a message that
	// was dropped (a turn of its own); beside them a record of another
	// session.
	const attr = `{"key":"%k","value":{"stringValue":"%v"}}`
	attrs := func(kv ...string) string {
		var out []string
		for i := 0; i < len(kv); i += 2 {
			out = append(out, strings.NewReplacer("%k", kv[i], "%v", kv[i+1]).Replace(attr))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	call := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + trace + `","spanId":"a1a1a1a1a1a1a1a1","name":"execute_tool refund","kind":1,
	  "startTimeUnixNano":"1792227600000000000","endTimeUnixNano":"1792227600040000000","attributes":` +
		attrs("weft.run.id", "step_1", "weft.session.id", "s_live", "weft.session.namespace", "acme", "weft.turn", "1", "gen_ai.operation.name", "execute_tool") + `}]}]}]}`
	record := func(session string, more ...string) string {
		return `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"timeUnixNano":"1792227600000000000","severityNumber":9,"eventName":"weft.thread.receipt",
		  "body":{"stringValue":"{\"kind\":\"receipt\",\"state\":\"dropped\"}"},"attributes":` +
			attrs(append(more, "weft.record", "thread", "weft.run.id", "t:0002", "weft.session.id", session, "weft.session.namespace", "acme")...) + `}]}]}]}`
	}
	want := []string{
		`{"session_id":"s_live","namespace":"acme","turn_key":"` + trace + `"}`,
		`{"session_id":"s_live","namespace":"acme","turn_key":"` + obsdb.TurnTrace(key, "t:0002") + `"}`,
		`{"session_id":"s_live","namespace":"acme"}`,
	}
	for name, hidden := range map[string]bool{"the database publishes": false, "ingest publishes": true} {
		t.Run(name, func(t *testing.T) {
			db, err := sqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			opts := []Option{DB(db)}
			if hidden {
				opts = []Option{DB(noHubDB{db}), Live(obsdb.NewHub())}
			}
			h := Handler(opts...)
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/sessions/s_live/stream?namespace=acme", nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = resp.Body.Close() })
			for _, b := range [][2]string{{"traces", call}, {"logs", record("s_other")}, {"logs", record("s_live")},
				{"logs", record("s_subagent", "weft.session.parent", "s_live")}} {
				post, err := http.Post(srv.URL+"/otlp/v1/"+b[0], "application/json", bytes.NewReader([]byte(b[1])))
				if err != nil {
					t.Fatal(err)
				}
				_ = post.Body.Close()
				if post.StatusCode != http.StatusOK {
					t.Fatalf("ingest %s: %d", b[0], post.StatusCode)
				}
			}
			var got []string
			for _, f := range readSSE(t, resp, 3, 3*time.Second) {
				if f.event != "session" || f.id == "" {
					t.Errorf("an %q frame: %+v", f.event, f)
				}
				got = append(got, f.data)
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("frames =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
