package clickhouse

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/weftbase/weftbase/obsdb"
)

// cutConn fails every statement after the first n.
type cutConn struct {
	ch.Conn
	n  int
	at string // the first it failed
}

var errCut = errors.New("connection cut")

func (c *cutConn) Exec(ctx context.Context, q string, args ...any) error {
	if c.n == 0 {
		if c.at == "" {
			c.at = q
		}
		return errCut
	}
	c.n--
	return c.Conn.Exec(ctx, q, args...)
}

// contractCase is a contract case's rows, with a span and a log line of
// the app's own under each tool call, moved to 20 days ago: inside the
// content TTL, past which a merge drops the records a rebuild reads.
func contractCase(t *testing.T, name string) (b obsdb.Batch) {
	t.Helper()
	read := func(file string, into func([]byte) error) {
		raw, err := os.ReadFile(filepath.Join("..", "testdata", "contract", name, file))
		if err == nil {
			err = into(raw)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	read("traces.json", func(raw []byte) error {
		var tr coltracepb.ExportTraceServiceRequest
		err := protojson.Unmarshal(raw, &tr)
		b.Spans = obsdb.FromOTLPTraces(&tr)
		return err
	})
	read("logs.json", func(raw []byte) error {
		var lg collogspb.ExportLogsServiceRequest
		err := protojson.Unmarshal(raw, &lg)
		b.Records = obsdb.FromOTLPLogs(&lg)
		return err
	})
	by := time.Now().Add(-20 * 24 * time.Hour).Truncate(time.Hour).Sub(b.Spans[0].Start)
	for i := range b.Spans {
		b.Spans[i].Start, b.Spans[i].End = b.Spans[i].Start.Add(by), b.Spans[i].End.Add(by)
	}
	for i := range b.Records {
		b.Records[i].Time = b.Records[i].Time.Add(by)
	}
	for _, s := range b.Spans {
		if s.Attrs["gen_ai.operation.name"] != "execute_tool" {
			continue
		}
		b.Spans = append(b.Spans, obsdb.Span{TraceID: s.TraceID, SpanID: "a" + s.SpanID[1:], ParentSpanID: s.SpanID, Name: "db query", Kind: 3,
			Start: s.Start, End: s.End, Service: s.Service, Attrs: map[string]any{"db.system": "postgresql"}, Resource: map[string]any{}})
		b.Records = append(b.Records, obsdb.Record{Time: s.Start, TraceID: s.TraceID, SpanID: s.SpanID, Severity: 9, Body: "app line",
			Service: s.Service, Attrs: map[string]any{}, Resource: map[string]any{}})
	}
	return b
}

// twin is b as a session forked from it holds it, later: another trace
// and session, runs of its own, and the calls' and Subagent children's
// ids kept (they hold a '.', the runs' do not).
func twin(b obsdb.Batch, later time.Duration) (out obsdb.Batch) {
	attrs := func(m map[string]any) map[string]any {
		c := map[string]any{}
		for k, v := range m {
			c[k] = v
		}
		if c["weft.session.id"] != nil {
			c["weft.session.id"] = "s_twin"
		}
		if id, _ := c["weft.run.id"].(string); id != "" && !strings.Contains(id, ".") {
			c["weft.run.id"] = "f" + id[1:]
		}
		return c
	}
	trace := func(id string) string { return "f" + id[1:] }
	for _, s := range b.Spans {
		s.TraceID, s.Attrs, s.Start, s.End = trace(s.TraceID), attrs(s.Attrs), s.Start.Add(later), s.End.Add(later)
		out.Spans = append(out.Spans, s)
	}
	for _, r := range b.Records {
		if r.TraceID != "" {
			r.TraceID = trace(r.TraceID)
		}
		r.Attrs, r.Time = attrs(r.Attrs), r.Time.Add(later)
		out.Records = append(out.Records, r)
	}
	return out
}

// allRows is every row of every table deletions touch.
func allRows(t *testing.T, conn ch.Conn) (out []string) {
	t.Helper()
	for _, table := range vacuumTables {
		final := " FINAL"
		if strings.HasPrefix(table, "otel_") {
			final = ""
		}
		rs, err := conn.Query(context.Background(), `SELECT DISTINCT concat('`+table+` ', toJSONString(tuple(* EXCEPT (InsertTime, MetaKV)))) FROM `+table+final)
		if err != nil {
			t.Fatal(err)
		}
		for rs.Next() {
			var row string
			if err := rs.Scan(&row); err != nil {
				t.Fatal(err)
			}
			// The driver writes a map's keys in no order, and Meta is a map
			// in a string.
			table, doc, _ := strings.Cut(row, " ")
			var v []any
			if err := json.Unmarshal([]byte(doc), &v); err != nil {
				t.Fatal(err)
			}
			for i, x := range v {
				var in map[string]any
				if s, _ := x.(string); strings.HasPrefix(s, "{") && json.Unmarshal([]byte(s), &in) == nil {
					v[i] = in
				}
			}
			b, _ := json.Marshal(v)
			out = append(out, table+" "+string(b))
		}
		if err := errors.Join(rs.Err(), rs.Close()); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(out)
	return out
}

// TestDeleteCutShort: a deletion cut off before any one of its
// statements, then done again, leaves what an uncut one leaves: the rows
// of nothing deleted, all of what stays.
func TestDeleteCutShort(t *testing.T) {
	nested := contractCase(t, "session_nested")
	const asked = "a1100000000000000000000000000001"
	bare := obsdb.Batch{Spans: slices.Clone(nested.Spans), Records: slices.Clone(nested.Records)}
	strip := func(m map[string]any) map[string]any { // a child that names no session
		if id, _ := m["weft.run.id"].(string); !strings.Contains(id, "/") {
			return m
		}
		c := map[string]any{}
		for k, v := range m {
			if k != "weft.session.id" {
				c[k] = v
			}
		}
		return c
	}
	for i := range bare.Spans {
		bare.Spans[i].Attrs = strip(bare.Spans[i].Attrs)
	}
	for i := range bare.Records {
		bare.Records[i].Attrs = strip(bare.Records[i].Attrs)
	}
	session := func(id string) func(*DB) error {
		return func(d *DB) error { return d.DeleteSession(context.Background(), obsdb.SessionKey{ID: id}) }
	}
	run := func(d *DB) error { return d.DeleteRun(context.Background(), asked) }
	const later = 240 * time.Hour
	middle := nested.Spans[0].Start.Add(later / 2)
	sweep := func(d *DB) error { _, err := d.Sweep(context.Background(), middle, nil); return err }
	with := func(b, more obsdb.Batch) obsdb.Batch {
		return obsdb.Batch{Spans: append(slices.Clone(b.Spans), more.Spans...), Records: append(slices.Clone(b.Records), more.Records...)}
	}
	for _, c := range []struct {
		name string
		b    obsdb.Batch
		del  func(*DB) error
		stay *obsdb.Batch // all that is left; nil: what an uncut deletion leaves
	}{
		{"session", nested, session("s_nested"), &obsdb.Batch{}},
		{"session, bare child", bare, session("s_nested"), &obsdb.Batch{}},
		{"session and its fork", with(nested, twin(nested, 0)), session("s_nested"), ptr(twin(nested, 0))},
		{"session and its fork, bare child", with(bare, twin(bare, 0)), session("s_nested"), ptr(twin(bare, 0))},
		{"subagent session", contractCase(t, "subagent_child"), session("s_lead"), nil},
		{"session with a compaction", contractCase(t, "thread_compaction"), session("s_compact"), nil},
		{"run", nested, run, nil},
		{"run, bare child", bare, run, nil},
		{"run of a forked session", with(nested, twin(nested, 0)), run, nil},
		{"sweep", nested, sweep, &obsdb.Batch{}},
		{"sweep beside a newer fork", with(nested, twin(nested, later)), sweep, ptr(twin(nested, later))},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			after := func(n int) (rows []string, at string) {
				d := freshDB(t)
				defer func() { _ = d.Close() }()
				if err := d.Write(context.Background(), c.b); err != nil {
					t.Fatal(err)
				}
				if n >= 0 {
					cut := &cutConn{Conn: d.conn, n: n}
					if err := c.del(&DB{conn: cut}); err == nil {
						return nil, ""
					} else if !errors.Is(err, errCut) {
						t.Fatal(err)
					}
					at = cut.at
				}
				if err := c.del(d); err != nil && (n < 0 || !errors.Is(err, obsdb.ErrNotFound)) {
					t.Fatal(err)
				}
				return allRows(t, d.conn), at
			}
			want, _ := after(-1)
			if c.stay != nil {
				d := freshDB(t)
				if err := d.Write(context.Background(), *c.stay); err != nil {
					t.Fatal(err)
				}
				sameRows(t, "uncut", want, allRows(t, d.conn))
			}
			for n := 0; ; n++ {
				got, at := after(n)
				if at == "" {
					if n < 5 {
						t.Errorf("%d statements, want more", n)
					}
					return
				}
				sameRows(t, "cut before: "+at, got, want)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func sameRows(t *testing.T, what string, got, want []string) {
	t.Helper()
	for _, r := range got {
		if !slices.Contains(want, r) {
			t.Errorf("%.160s\n  left %.400s", what, r)
		}
	}
	for _, r := range want {
		if !slices.Contains(got, r) {
			t.Errorf("%.160s\n  lost %.400s", what, r)
		}
	}
}

// TestViewsRefuseOutOfBounds: what a stock collector inserts beside
// Write is held to the same bounds by the views, or a count of 2^30
// would reach the readers all the same.
func TestViewsRefuseOutOfBounds(t *testing.T) {
	d := freshDB(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Hour)
	span := func(id string, attrs map[string]any) obsdb.Span {
		m := map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": id, "weft.session.id": "s", "weft.run.steps": "50000", "weft.step.index": "x"}
		for k, v := range attrs {
			m[k] = v
		}
		return obsdb.Span{TraceID: "t" + id[:1], SpanID: id[:1], Name: "invoke_agent", Start: at, End: at, Attrs: m, Resource: map[string]any{}}
	}
	record := func(id, kind, typ, body string) obsdb.Record {
		return obsdb.Record{Time: at, Body: body, Resource: map[string]any{}, Attrs: map[string]any{"weft.record": kind, "weft.event.type": typ,
			"weft.event.pos": "0", "weft.run.id": id, "weft.session.id": "s"}}
	}
	long := strings.Repeat("x", obsdb.MaxIDBytes+1)
	// insertSpans and insertRecords are Write past Readable.
	if err := d.insertSpans(ctx, []obsdb.Span{
		span("good", nil), span(long, nil), span("b", map[string]any{"weft.run.steps": "1073741824"}), span("c", map[string]any{"weft.step.index": 1e300}),
		span("d", map[string]any{"weft.session.id": long[:obsdb.MaxSessionIDBytes+1]}), span("e", map[string]any{"weft.turn": "4294967296"}), span("h", map[string]any{"weft.run.steps": "-1"}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.insertRecords(ctx, []obsdb.Record{
		record("good", "event", "run_finish", `{"steps":50000}`), record("f", "event", "run_finish", `{"steps":1073741824}`),
		record(long, "thread", "", "{}"), record(long, "event", "run_start", "{}"),
	}); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]string{"weft_runs": "good", "weft_records": "good", "weft_session_events": ""} {
		ids, err := d.queryIDs(ctx, `SELECT DISTINCT RunId FROM `+table)
		if got := strings.Join(ids, " "); err != nil || got != want {
			t.Errorf("%s holds the runs %.80q, %v; want %q", table, got, err, want)
		}
	}
	row, err := d.Run(ctx, "good")
	if err != nil || row.Steps != obsdb.MaxSteps {
		t.Errorf("the run at the bound = %d steps, %v", row.Steps, err)
	}
}
