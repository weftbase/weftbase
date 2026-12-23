package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
)

// TestSweepTakesRunlessSpans (P9-pre-go-fix3): a call's span landing
// after DeleteRun is stored under the gone run id — Write cannot tell a
// deleted run from one whose records are still on their way, and it
// creates no row — and Sweep takes it once it is older than the cutoff.
// A younger one waits for its own cutoff; a kept run's stays with its
// run.
func TestSweepTakesRunlessSpans(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	d := db.(*DB)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-3 * time.Hour)
	delFixture(t, db, "gone", "s_gone", "", old)
	delFixture(t, db, "kept", "s_kept", "", now.Add(-time.Minute))
	if err := db.DeleteRun(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	call := func(runID, spanID string, start time.Time) obsdb.Span {
		return obsdb.Span{TraceID: strings.Repeat("cd", 16), SpanID: spanID, Name: "execute_tool lookup", Kind: 1,
			Start: start, End: start.Add(time.Second),
			Attrs: map[string]any{"gen_ai.operation.name": "execute_tool", "weft.run.id": runID}}
	}
	if err := db.Write(ctx, obsdb.Batch{Spans: []obsdb.Span{
		call("gone", "5ba0000000000101", old.Add(time.Minute)), // late, filed under the deleted run
		call("young_gone", "5ba0000000000102", now),            // one inside the window
		call("kept", "5ba0000000000103", old),                  // a kept run's
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Run(ctx, "gone"); !errors.Is(err, obsdb.ErrNotFound) {
		t.Fatalf("Run(gone) after a late call span = %v, want not found", err)
	}
	spans := func(runID string) int {
		t.Helper()
		var n int
		if err := d.reads.QueryRow(`SELECT count(*) FROM spans WHERE run_id = ?`, runID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if spans("gone") != 1 {
		t.Fatalf("the late call span is not stored (%d)", spans("gone"))
	}
	if _, err := db.Sweep(ctx, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := spans("gone"); n != 0 {
		t.Errorf("after Sweep the deleted run's late call span is still stored (%d)", n)
	}
	if n := spans("young_gone"); n != 1 {
		t.Errorf("a runless span younger than the cutoff was swept (%d left): it may be a run whose records are on their way", n)
	}
	if n := spans("kept"); n < 2 {
		t.Errorf("the kept run's spans = %d, want its own and its call span", n)
	}
}

// TestSweepRunlessSpansInBatches (P9-pre-go-fix4): the runless spans go
// in transactions of at most caps.SweepBatch run ids (lowered to 3
// here), looping until a short batch — ten in batches of 3, 3, 3, 1 —
// so a write waits on one batch, never on every one at once. A kept
// run's spans stay.
func TestSweepRunlessSpansInBatches(t *testing.T) {
	restore := caps.Lower(&caps.SweepBatch, 3)
	defer restore()
	var batches []int
	sweepBatchHook = func(n int) { batches = append(batches, n) }
	defer func() { sweepBatchHook = nil }()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	d := db.(*DB)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-3 * time.Hour)
	delFixture(t, db, "kept", "s_kept", "", now.Add(-time.Minute))
	var runless []obsdb.Span
	for i := range 10 {
		runless = append(runless, obsdb.Span{TraceID: strings.Repeat("ce", 16), SpanID: fmt.Sprintf("5bb00000000001%02d", i),
			Name: "execute_tool lookup", Kind: 1, Start: old, End: old.Add(time.Second),
			Attrs: map[string]any{"gen_ai.operation.name": "execute_tool", "weft.run.id": fmt.Sprintf("gone_%d", i)}})
	}
	if err := db.Write(ctx, obsdb.Batch{Spans: runless}); err != nil {
		t.Fatal(err)
	}
	batches = nil
	if _, err := d.sweepRunlessSpans(ctx, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(batches, []int{3, 3, 3, 1}) {
		t.Errorf("runless span batches = %v, want [3 3 3 1]", batches)
	}
	var left, kept int
	if err := d.reads.QueryRow(`SELECT count(*) FROM spans WHERE run_id LIKE 'gone_%'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if err := d.reads.QueryRow(`SELECT count(*) FROM spans WHERE run_id = 'kept'`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if left != 0 || kept == 0 {
		t.Errorf("after the batches: %d runless spans left, %d kept spans; want 0 and the kept run's", left, kept)
	}
}
