package obsdb_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/weftbase/weftbase/obsdb"
)

// checkSessionEvents holds a contract case's session_events index
// (weft's record contract §6) to the session records its logs.json carries (want,
// threadRecordsOf): read back per session through obsdb.SessionEventReader,
// in the order the logs carry them, each line rebuilt from the stored event
// exactly as threadRecordsOf builds it from the OTLP record (turn id, kind,
// weft.content, the body without kind and at). A compaction marker is in the
// index too (kind compaction) and not in want, so it is skipped here; the
// conformance table (obsdbtest's SessionEvents) pins it. Every other session
// the backend could have filed one under — each weft.session.id the case's
// input carries, each session it lists, and the empty id — must hold none.
func checkSessionEvents(t testing.TB, backend, dir string, db obsdb.DB, want []threadLine) {
	t.Helper()
	er, ok := db.(obsdb.SessionEventReader)
	if !ok {
		if len(want) == 0 {
			return
		}
		t.Fatalf("%s: the backend reads no session events", backend)
	}
	bySession := map[obsdb.SessionKey][]string{}
	var order []obsdb.SessionKey
	for _, l := range want {
		if l.session.ID == "" {
			t.Fatalf("%s: a session record names no session: %s", dir, l.text)
		}
		if _, seen := bySession[l.session]; !seen {
			order = append(order, l.session)
		}
		bySession[l.session] = append(bySession[l.session], l.text)
	}
	// The sessions no line names: an empty expectation for each.
	others := map[obsdb.SessionKey]bool{{}: true}
	for _, id := range inputSessionIDs(t, dir) {
		others[obsdb.SessionKey{ID: id}] = true
	}
	page, err := db.Sessions(context.Background(), obsdb.SessionQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Sessions {
		others[obsdb.SessionKey{Namespace: r.Namespace, ID: r.ID}] = true
	}
	for k := range others {
		if _, named := bySession[k]; !named {
			order = append(order, k)
		}
	}
	for _, key := range order {
		var got []string
		for offset := 0; ; {
			page, err := er.SessionEvents(context.Background(), obsdb.SessionEventQuery{Session: key, Offset: offset, Limit: obsdb.MaxSessionEventLimit})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Events {
				if e.Kind != obsdb.RecordThread {
					continue
				}
				var body map[string]any
				if err := json.Unmarshal(e.Body, &body); err != nil {
					t.Fatalf("%s: session %v: a stored thread record's body is not JSON: %v", backend, key, err)
				}
				if e.Name != "weft.thread."+fmt.Sprint(body["kind"]) {
					t.Errorf("%s: session %v: event name %q for kind %v", backend, key, e.Name, body["kind"])
				}
				delete(body, "at")
				kind := body["kind"]
				delete(body, "kind")
				bb, _ := json.Marshal(body)
				got = append(got, fmt.Sprintf("%s %v %s %s", e.RunID, kind, e.Content, bb))
			}
			offset += len(page.Events)
			if len(page.Events) == 0 || offset >= page.Total {
				break
			}
		}
		if !slices.Equal(got, bySession[key]) {
			g, _ := json.MarshalIndent(got, "", "  ")
			w, _ := json.MarshalIndent(bySession[key], "", "  ")
			t.Errorf("%s: session %v's events differ from %s/logs.json's\n got: %s\nwant: %s", backend, key, dir, g, w)
		}
	}
}

// inputSessionIDs is every weft.session.id value the case's OTLP input
// (logs.json, traces.json) carries, as an attribute anywhere in it.
func inputSessionIDs(t testing.TB, dir string) []string {
	t.Helper()
	seen := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["key"] == "weft.session.id" {
				if val, ok := x["value"].(map[string]any); ok {
					if key, ok := val["stringValue"].(string); ok {
						seen[key] = true
					}
				}
			}
			for _, y := range x {
				walk(y)
			}
		case []any:
			for _, y := range x {
				walk(y)
			}
		}
	}
	for _, name := range []string{"logs.json", "traces.json"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s/%s: %v", dir, name, err)
		}
		walk(doc)
	}
	return slices.Sorted(maps.Keys(seen))
}
