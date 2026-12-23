package ingest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// TestParentsFollowChild: a Subagent's end that arrives after its
// parent's announces every run above it again, after its own frame: what
// they delegated has changed. By the writer's hub and by the receiver's.
func TestParentsFollowChild(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	at := time.Now().UTC().Add(-time.Minute)
	run := func(id, parent, span string) obsdb.Batch {
		return obsdb.Batch{Spans: []obsdb.Span{{TraceID: strings.Repeat("a", 32), SpanID: strings.Repeat(span, 16), Name: "invoke_agent x", StatusCode: 1,
			Start: at, End: at.Add(time.Second), Resource: map[string]any{},
			Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": id, "weft.parent.run.id": parent}}}}
	}
	for _, b := range []obsdb.Batch{run("top", "", "1"), run("top/0/c", "top", "2")} {
		if err := db.Write(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	late := run("top/0/c/0/d", "top/0/c", "3")
	mine := obsdb.NewHub()
	for name, hub := range map[string]obsdb.Hub{"writer": db.(*sqlite.DB).Hub(), "receiver": mine} {
		frames, err := hub.Subscribe(ctx, obsdb.Selector{All: true}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Write(ctx, late); err != nil {
			t.Fatal(err)
		}
		publishRuns(ctx, db, mine, late)
		var got []string
		for len(got) < 3 {
			select {
			case f := <-frames:
				if f.Kind == obsdb.FrameRun {
					got = append(got, f.Run.ID)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: run frames %v, want the late run's and those of the two above it", name, got)
			}
		}
		if s := strings.Join(got, " "); s != "top/0/c/0/d top/0/c top" {
			t.Errorf("%s: run frames %s", name, s)
		}
	}
}
