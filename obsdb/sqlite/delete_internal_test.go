package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
)

// delFixture writes one finished run with a searchable prompt, a tool
// name, its invoke span, a non-weft span below it and an app log line
// under each — every obsdb table a deletion must clear.
func delFixture(t *testing.T, db obsdb.DB, id, session, parent string, t0 time.Time) {
	t.Helper()
	trace := strings.Repeat("ab", 16)
	inv, app := spanHex(id+"/invoke"), spanHex(id+"/app")
	rec := func(kind string, pos int64, body string, extra map[string]any) obsdb.Record {
		a := map[string]any{"weft.record": kind, "weft.run.id": id, "weft.session.id": session}
		switch kind {
		case "event":
			a["weft.event.pos"] = pos
		case "messages":
			a["weft.messages.index"] = pos
		}
		for k, v := range extra {
			a[k] = v
		}
		return obsdb.Record{Time: t0.Add(time.Duration(pos) * time.Millisecond), TraceID: trace, SpanID: inv, Body: body, Attrs: a}
	}
	start := map[string]any{"weft.event.type": "run_start"}
	if parent != "" {
		start["weft.parent.run.id"] = parent
	}
	b := obsdb.Batch{
		Records: []obsdb.Record{
			rec("event", 0, `{"type":"run_start","id":"`+id+`"}`, start),
			rec("messages", 0, `[{"role":"user","content":[{"type":"text","text":"needle `+id+`"}]}]`,
				map[string]any{"weft.messages.input": true, "weft.step.index": int64(0)}),
			rec("event", 1, `{"type":"tool_start","name":"t_`+id+`"}`, map[string]any{"weft.event.type": "tool_start"}),
			rec("event", 2, `{"type":"run_finish"}`, map[string]any{"weft.event.type": "run_finish"}),
			{Time: t0, TraceID: trace, SpanID: inv, Body: "app line"},
			{Time: t0, TraceID: trace, SpanID: app, Body: "db line"},
		},
		Spans: []obsdb.Span{
			{TraceID: trace, SpanID: inv, Name: "invoke_agent", Start: t0, End: t0.Add(time.Second), StatusCode: 1,
				Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": id}},
			{TraceID: trace, SpanID: app, ParentSpanID: inv, Name: "db", Start: t0, End: t0.Add(time.Millisecond),
				Attrs: map[string]any{"db.system": "sqlite"}},
		},
	}
	if err := db.Write(context.Background(), b); err != nil {
		t.Fatal(err)
	}
}

func spanHex(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return fmt.Sprintf("%016x", h.Sum64())
}

// obsdbRows counts every obsdb table's rows.
func obsdbRows(t *testing.T, h *sql.DB) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, tbl := range []string{"runs", "records", "spans", "other_logs", "run_search", "run_tools", "runs_fts"} {
		var n int
		if err := h.QueryRow(`SELECT count(*) FROM ` + tbl).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[tbl] = n
	}
	return out
}

// Deleting a run and its subagent child clears every obsdb table of
// them — runs_fts by run_search's ids, before run_search goes — and
// leaves the other run's rows as they were.
func TestDeleteRunClearsEveryTable(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	d := db.(*DB)
	t0 := time.Now().UTC().Add(-time.Hour)
	delFixture(t, db, "keep", "s_keep", "", t0)
	before := obsdbRows(t, d.reads)
	delFixture(t, db, "p", "s1", "", t0.Add(time.Millisecond))
	delFixture(t, db, "p/0/c", "s1", "p", t0.Add(2*time.Millisecond))
	if err := db.DeleteRun(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	after := obsdbRows(t, d.reads)
	if fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("rows after deleting p and its child = %v, want the kept run's alone %v", after, before)
	}
	var orphan int
	if err := d.reads.QueryRow(`SELECT count(*) FROM runs_fts WHERE rowid NOT IN (SELECT id FROM run_search)`).Scan(&orphan); err != nil || orphan != 0 {
		t.Errorf("runs_fts rows without a run_search row = %d, %v", orphan, err)
	}
}

// TestSweepYieldsBetweenPasses (M1): a sweep of more roots than one pass
// takes frees the single writer between passes — a Write issued after
// the first pass lands before the sweep returns (it would block until
// the end were the sweep one transaction), and the run it wrote, being
// new, is kept.
func TestSweepYieldsBetweenPasses(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	t0 := time.Now().UTC().Add(-time.Hour)
	// A lowered pass (internal/caps): ten roots, so three more take two.
	defer caps.Lower(&caps.SweepBatch, 10)()
	roots := caps.SweepBatch + 3
	for i := range roots {
		delFixture(t, db, fmt.Sprintf("old_%04d", i), "", "", t0)
	}
	passes, landed := 0, false
	cutoff := time.Now().Add(-time.Minute)
	sweepPassHook = func() {
		passes++
		// Broken off here, it has deleted some.
		if at, err := db.KeptSince(context.Background()); err != nil || !at.Equal(cutoff) {
			t.Errorf("KeptSince between two passes = %v, %v; want %v", at, err, cutoff)
		}
		if landed {
			return
		}
		done := make(chan error, 1)
		mid := obsdb.Batch{Records: []obsdb.Record{{Time: time.Now().UTC(), Body: `{"type":"run_start","id":"mid_sweep"}`,
			Attrs: map[string]any{"weft.record": "event", "weft.run.id": "mid_sweep", "weft.event.pos": int64(0), "weft.event.type": "run_start"}}}}
		go func() { done <- db.Write(context.Background(), mid) }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the mid-sweep write: %v", err)
			}
			landed = true
		case <-time.After(10 * time.Second):
			t.Error("a write issued between sweep passes did not land: the writer is held across passes")
		}
	}
	defer func() { sweepPassHook = nil }()
	n, err := db.Sweep(context.Background(), cutoff, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != roots || passes != 1 || !landed {
		t.Errorf("Sweep = %d runs over %d hook calls, write landed %v; want %d, 1, true", n, passes, landed, roots)
	}
	if _, err := db.Run(context.Background(), "mid_sweep"); err != nil {
		t.Errorf("the run written mid-sweep = %v, want kept", err)
	}
}

// TestVacuumCheckpointNeverStalls: Vacuum's WAL
// checkpoint waits a short busy timeout of its own, never the writer's
// 30 s — a live reader holding a snapshot (a running server's) costs the
// vacuum at most that wait, the WAL folded later — and the writer's own
// busy timeout is put back after. With no reader the WAL ends at 0.
func TestVacuumCheckpointNeverStalls(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "vac.db")
	o, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db := o.(*DB)
	defer func() { _ = db.Close() }()
	delFixture(t, o, "run_a", "", "", time.Now().UTC())
	reader, err := sql.Open("sqlite", fileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM runs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := db.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum with a live reader = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("Vacuum with a live reader took %v: the checkpoint waited the writer's busy timeout", took)
	}
	_ = tx.Rollback()
	var was int64
	if err := db.writer.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&was); err != nil || was < 1000 {
		t.Errorf("the writer's busy timeout after Vacuum = %d, %v; want its own put back", was, err)
	}
	if err := db.Vacuum(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.checkpoint(ctx, vacuumCheckpointWait); err != nil {
		t.Fatal(err)
	}
}
