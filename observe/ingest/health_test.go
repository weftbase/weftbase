package ingest

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"testing"

	"github.com/weftbase/weftbase/obsdb"
)

// TestIngestHealthCarriers: the ingest health hears
// weft.records.dropped from a heartbeat (a long run's, mid-run) and from
// a run's run_start and run_finish (every run's), keeping the largest
// per service; any other record's attribute is not its to read.
func TestIngestHealthCarriers(t *testing.T) {
	var h Health
	hub := h.Hub(obsdb.NewHub())
	publish := func(svc, record, typ string, n int64) {
		hub.Publish(context.Background(), obsdb.Frame{Kind: obsdb.FrameRecord,
			Record: &obsdb.Record{Service: svc, Attrs: map[string]any{"weft.records.dropped": n}},
			Weft:   obsdb.Weft{Record: record, EventType: typ}})
	}
	records := func(svc string) int64 {
		for _, d := range h.Snapshot().Dropped {
			if d.Service == svc {
				return d.Records
			}
		}
		return 0
	}
	publish("app", "heartbeat", "", 4)
	if got := records("app"); got != 4 {
		t.Errorf("after a heartbeat: %d, want 4", got)
	}
	publish("app", "event", "run_finish", 9)
	if got := records("app"); got != 9 {
		t.Errorf("after a run_finish: %d, want 9", got)
	}
	publish("app", "event", "run_start", 6) // an older count: the max stays
	publish("app", "event", "step_start", 99)
	publish("app", "delta", "", 99)
	if got := records("app"); got != 9 {
		t.Errorf("after run_start 6 and two non-carriers of 99: %d, want 9", got)
	}
	publish("other", "event", "run_start", 2)
	if got := records("other"); got != 2 {
		t.Errorf("another service's run_start: %d, want 2", got)
	}
}

// TestOlderFormatCounted: rows of an older weft.record.v are answered
// 200 (a retry would change nothing), stored nowhere, and named with
// their producer and count in the ingest health as "older format".
func TestOlderFormatCounted(t *testing.T) {
	db, h := openDB(t), &Health{}
	older := func(name string) []byte {
		in := fixture(t, name)
		out := bytes.ReplaceAll(in, []byte(`{ "key": "service.name"`), []byte(`{"key":"weft.record.v","value":{"intValue":"1"}}, { "key": "service.name"`))
		if bytes.Equal(in, out) {
			t.Fatalf("%s: no resource to mark", name)
		}
		return out
	}
	js := map[string]string{"Content-Type": "application/json"}
	if r := post(t, Logs(db, nil, h, always), older("logs.json"), js); r.StatusCode != http.StatusOK {
		t.Fatalf("logs: %d", r.StatusCode)
	}
	if r := postTraces(t, Traces(db, nil, h, always), older("traces.json"), js); r.StatusCode != http.StatusOK {
		t.Fatalf("traces: %d", r.StatusCode)
	}
	if p, err := db.Runs(context.Background(), obsdb.RunQuery{ParentRunID: "*"}); err != nil || p.Total != 0 {
		t.Errorf("runs = %d, %v; want none stored", p.Total, err)
	}
	got := h.Snapshot().Skipped
	if len(got) != 1 || got[0].Reason != "older format" || got[0].Service == "" || got[0].Rows < 2 || got[0].LastHeard.IsZero() {
		t.Errorf("skipped = %+v, want one producer, older format, with its rows", got)
	}
}

// TestOutOfBoundsCounted: a row whose id is longer than weft writes is
// answered 200, stored nowhere, and named with its producer in the
// ingest health; the server's lists read on.
func TestOutOfBoundsCounted(t *testing.T) {
	db, h := openDB(t), &Health{}
	in := fixture(t, "traces.json")
	run := regexp.MustCompile(`("key": *"weft\.run\.id", *"value": *\{ *"stringValue": *")[^"]*`)
	long := run.ReplaceAll(in, append([]byte("${1}"), bytes.Repeat([]byte("x"), 300<<10)...))
	if bytes.Equal(in, long) {
		t.Fatal("no run id to lengthen")
	}
	if r := postTraces(t, Traces(db, nil, h, always), long, map[string]string{"Content-Type": "application/json"}); r.StatusCode != http.StatusOK {
		t.Fatalf("traces: %d", r.StatusCode)
	}
	if p, err := db.Runs(context.Background(), obsdb.RunQuery{ParentRunID: "*"}); err != nil || p.Total != 0 {
		t.Errorf("runs = %d, %v; want none stored", p.Total, err)
	}
	if got := h.Snapshot().Skipped; len(got) != 1 || got[0].Reason != "out of bounds" || got[0].Service == "" || got[0].Rows == 0 {
		t.Errorf("skipped = %+v, want one producer, out of bounds, with its rows", got)
	}
}
