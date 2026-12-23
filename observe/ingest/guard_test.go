package ingest

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/weftbase/weftbase/obsdb"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// fakeGate restricts every caller to the runs in own.
type fakeGate struct {
	restricted bool
	own        []string
	asked      [][]string
}

func (g *fakeGate) Restricted(*http.Request) (string, bool) { return "key_build", g.restricted }

func (g *fakeGate) Refused(_ context.Context, _ *http.Request, ids []string) ([]string, error) {
	g.asked = append(g.asked, ids)
	var out []string
	for _, id := range ids {
		if !slices.Contains(g.own, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// TestGuardRefusesOtherRuns: a restricted caller's batch that names a
// run it does not own writes none of that run's rows, and is told so;
// one that names only its runs is written, every row tagged with the
// key; an unrestricted caller passes untouched. Logs and traces, JSON
// and protobuf.
func TestGuardRefusesOtherRuns(t *testing.T) {
	for _, c := range []struct {
		name, file, ct string
		logs           bool
	}{
		{"logs json", "logs.json", "application/json", true},
		{"logs pb", "logs.pb", "application/x-protobuf", true},
		{"traces json", "traces.json", "application/json", false},
		{"traces pb", "traces.pb", "application/x-protobuf", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := fixture(t, c.file)
			send := func(db obsdb.DB, g *fakeGate) *http.Response {
				var h http.Handler = Traces(db, nil, nil, always)
				poster := postTraces
				if c.logs {
					h, poster = Logs(db, nil, nil, always), post
				}
				return poster(t, Guard(h, g, c.logs).ServeHTTP, body, map[string]string{"Content-Type": c.ct})
			}
			// Not its run: only the row that names no run is written.
			db := openDB(t)
			g := &fakeGate{restricted: true}
			resp := send(db, g)
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "dispatched to its build") {
				t.Fatalf("a foreign run: %d %s", resp.StatusCode, b)
			}
			if len(g.asked) != 1 || len(g.asked[0]) == 0 {
				t.Fatalf("the gate was asked %v", g.asked)
			}
			if page, err := db.Runs(context.Background(), obsdb.RunQuery{ParentRunID: "*", Limit: 10}); err != nil || len(page.Runs) != 0 {
				t.Errorf("a foreign run was written: %v, %v", page.Runs, err)
			}
			// Its runs: written, tagged.
			db = openDB(t)
			g = &fakeGate{restricted: true, own: g.asked[0]}
			if resp := send(db, g); resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("its own runs: %d %s", resp.StatusCode, b)
			}
			ref := openDB(t)
			if resp := send(ref, &fakeGate{}); resp.StatusCode != http.StatusOK {
				t.Fatalf("unrestricted: %d", resp.StatusCode)
			}
			if a, b := countRows(t, db), countRows(t, ref); a == 0 || a != b {
				t.Errorf("guarded wrote %d rows, unguarded %d", a, b)
			}
			checkTagged(t, db, c.logs)
		})
	}
}

// checkTagged: every stored span carries the key's id; for logs (whose
// reads do not return a record's resource) the batch handed on to the
// receiver is checked instead.
func checkTagged(t *testing.T, db obsdb.DB, logs bool) {
	t.Helper()
	ctx := context.Background()
	if logs {
		return // TestGuardTagsWhatItHandsOn
	}
	page, err := db.Runs(ctx, obsdb.RunQuery{ParentRunID: "*", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, row := range page.Runs {
		spans, err := db.RunSpans(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range spans {
			n++
			if s.Resource[AttrIngestKey] != "key_build" {
				t.Fatalf("span %s resource = %v", s.SpanID, s.Resource)
			}
		}
	}
	if n == 0 {
		t.Error("nothing to check: no spans read back")
	}
}

// TestGuardTagsWhatItHandsOn: the batch a guarded logs request hands on
// carries the key id on every record's resource, over a value the
// sender set itself, and comes decompressed in its own format.
func TestGuardTagsWhatItHandsOn(t *testing.T) {
	body := fixture(t, "logs.pb")
	var got []obsdb.Record
	capture := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := new(collogspb.ExportLogsServiceRequest)
		b, _ := io.ReadAll(r.Body)
		if err := proto.Unmarshal(b, m); err != nil {
			t.Errorf("handed on: %v", err)
		}
		got = obsdb.FromOTLPLogs(m)
		w.WriteHeader(http.StatusOK)
	})
	g := &fakeGate{restricted: true}
	resp := post(t, Guard(capture, g, true).ServeHTTP, body, map[string]string{"Content-Type": "application/x-protobuf"})
	if resp.StatusCode != http.StatusOK || len(got) != 1 {
		t.Fatalf("first: %d, %d records handed on; want the one that names no run", resp.StatusCode, len(got))
	}
	g.own = g.asked[0]
	resp = post(t, Guard(capture, g, true).ServeHTTP, body, map[string]string{"Content-Type": "application/x-protobuf"})
	if resp.StatusCode != http.StatusOK || len(got) == 0 {
		t.Fatalf("own runs: %d, %d records", resp.StatusCode, len(got))
	}
	for _, r := range got {
		if r.Resource[AttrIngestKey] != "key_build" {
			t.Fatalf("record resource = %v", r.Resource)
		}
	}
}

// A batch holds what every run of the process exported: one run the key
// may not write (deleted meanwhile) costs its own rows, not the others',
// and the answer says how many.
func TestGuardLeavesOutOnlyTheRefusedRows(t *testing.T) {
	attr := func(id string) []*commonpb.KeyValue {
		return []*commonpb.KeyValue{{Key: "weft.run.id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: id}}}}
	}
	spans := &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		{Name: "a", Attributes: attr("r_mine")}, {Name: "b", Attributes: attr("r_gone")}, {Name: "c"}, {Name: "d", Attributes: attr("r_mine")}}}}}}}
	logs := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
		{EventName: "a", Attributes: attr("r_mine")}, {EventName: "b", Attributes: attr("r_gone")}, {EventName: "c"}, {EventName: "d", Attributes: attr("r_mine")}}}}}}}
	for _, ct := range []string{"application/x-protobuf", "application/json"} {
		for _, isLogs := range []bool{false, true} {
			var msg proto.Message = spans
			if isLogs {
				msg = logs
			}
			body, err := proto.Marshal(msg)
			if ct == "application/json" {
				body, err = protojson.Marshal(msg)
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			db := capturing{DB: openDB(t), wrote: func(b obsdb.Batch) {
				for _, s := range b.Spans {
					got = append(got, s.Name)
				}
				for _, r := range b.Records {
					got = append(got, r.EventName)
				}
			}}
			var h http.Handler = Traces(db, nil, nil, always)
			if isLogs {
				h = Logs(db, nil, nil, always)
			}
			resp := post(t, Guard(h, &fakeGate{restricted: true, own: []string{"r_mine"}}, isLogs).ServeHTTP, body, map[string]string{"Content-Type": ct})
			b, _ := io.ReadAll(resp.Body)
			var tr coltracepb.ExportTraceServiceResponse
			var lr collogspb.ExportLogsServiceResponse
			var out proto.Message = &tr
			if isLogs {
				out = &lr
			}
			if ct == "application/json" {
				err = protojson.Unmarshal(b, out)
			} else {
				err = proto.Unmarshal(b, out)
			}
			n, why := tr.GetPartialSuccess().GetRejectedSpans(), tr.GetPartialSuccess().GetErrorMessage()
			if isLogs {
				n, why = lr.GetPartialSuccess().GetRejectedLogRecords(), lr.GetPartialSuccess().GetErrorMessage()
			}
			if err != nil || resp.StatusCode != http.StatusOK || n != 1 || !strings.Contains(why, `"r_gone"`) {
				t.Errorf("%s logs=%v: %d, %d left out (%q), %v; want 200 and 1", ct, isLogs, resp.StatusCode, n, why, err)
			}
			if !slices.Equal(got, []string{"a", "c", "d"}) {
				t.Errorf("%s logs=%v wrote %v, want a, c, d", ct, isLogs, got)
			}
		}
	}
}

type capturing struct {
	obsdb.DB
	wrote func(obsdb.Batch)
}

func (c capturing) Write(ctx context.Context, b obsdb.Batch) error {
	c.wrote(b)
	return c.DB.Write(ctx, b)
}
