package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// eachStore runs f on every store this machine has.
func eachStore(t *testing.T, f func(t *testing.T, db obsdb.DB)) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := sqlite.Open(t.TempDir() + "/weft.db")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		f(t, db)
	})
	if os.Getenv("WEFT_CLICKHOUSE_DSN") != "" {
		t.Run("clickhouse", func(t *testing.T) { f(t, freshClickHouse(t)) })
	}
}

// contractServer serves db holding one of weft's contract fixtures.
func contractServer(t *testing.T, db obsdb.DB, fixture string) http.Handler {
	t.Helper()
	srv := New(DB(db))
	t.Cleanup(func() { _ = srv.Close() })
	h := srv.Handler()
	for _, kind := range []string{"traces", "logs"} {
		ingestFile(t, h, "/weftbase/otlp/v1/"+kind, "../../../obsdb/testdata/contract/"+fixture+"/"+kind+".json")
	}
	return h
}

// want200 reads path into doc.
func want200(t *testing.T, h http.Handler, path string, doc any) string {
	t.Helper()
	code, _, body := get(t, h, "/weftbase"+path)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, code, body)
	}
	decode(t, body, doc)
	return body
}

func (t turnRow) line() string {
	runs := ""
	if t.RunCount > 0 {
		short := func(id *string) string { return strings.TrimLeft(strings.TrimPrefix(*id, "a11"), "0") }
		runs = fmt.Sprintf("%d: %s-%s", t.RunCount, short(t.FirstRunID), short(t.LastRunID))
	}
	s := fmt.Sprintf("%d %s %d [%s]", t.Turn, t.Status, t.Steps, runs)
	if t.EndedBy != nil {
		s += fmt.Sprintf(" %s by %d", t.EndedBy.Policy, t.EndedBy.Turn)
	}
	return s
}

// TestSessionTurns reads weft's contract fixtures as turns: each line is
// what the fixture's own records say — the turn's number and status, how
// many steps it had, how many runs, and the first and the last.
func TestSessionTurns(t *testing.T) {
	for _, c := range []struct {
		fixture, session string
		want             []string
	}{
		// Turn 2 asked for a call: one run a step.
		{"session_turns", "s_turns", []string{"1 succeeded 1 [1: 1-1]", "2 succeeded 2 [2: 2-3]"}},
		// The first run died in step 0; the second answered it.
		{"step_retried", "s_retried", []string{"1 succeeded 1 [2: 1-2]"}},
		// Deleted and started again: two turns are number 1.
		{"session_restarted", "s_again", []string{"1 succeeded 1 [1: 1-1]", "1 succeeded 1 [1: 2-2]"}},
		// Turn 3's message was dropped; 5 interrupted 4, 7 rolled 6 back.
		{"thread_busy", "s_busy", []string{"1 succeeded 2 [2: 1-2]", "2 succeeded 1 [1: 3-3]", "3 dropped 0 []",
			"4 ended 1 [1: 4-4] interrupt by 5", "5 succeeded 1 [1: 5-5]", "6 ended 1 [1: 6-6] rollback by 7", "7 succeeded 1 [1: 7-7]"}},
	} {
		t.Run(c.fixture, func(t *testing.T) {
			eachStore(t, func(t *testing.T, db obsdb.DB) {
				h := contractServer(t, db, c.fixture)
				var list struct{ Sessions []sessionRow }
				want200(t, h, "/v1/sessions", &list)
				if len(list.Sessions) != 1 || list.Sessions[0].ID != c.session {
					t.Fatalf("sessions = %+v, want %s", list.Sessions, c.session)
				}
				key := c.session
				if n := list.Sessions[0].Turns; n != len(c.want) {
					t.Errorf("the session's row counts %d turns, want %d", n, len(c.want))
				}
				var doc turnsDoc
				body := want200(t, h, "/v1/sessions/"+key+"/turns", &doc)
				var got []string
				for _, row := range doc.Turns {
					got = append(got, row.line())
				}
				if !slices.Equal(got, c.want) || doc.TotalTurns != len(c.want) || doc.NextOffset != nil {
					t.Errorf("turns =\n%s\nwant\n%s\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"), body)
				}
				// Every turn answers at its key, and every step of it at its index.
				seen := map[string]bool{}
				for _, row := range doc.Turns {
					if seen[row.Key] {
						t.Errorf("two turns have the key %s", row.Key)
					}
					seen[row.Key] = true
					var one turnDoc
					want200(t, h, "/v1/sessions/"+key+"/turns/"+row.Key, &one)
					if one.Turn.line() != row.line() {
						t.Errorf("turn %s = %s, the list's %s", row.Key, one.Turn.line(), row.line())
					}
					var lines stepLines
					want200(t, h, "/v1/sessions/"+key+"/turns/"+row.Key+"/steps", &lines)
					for _, st := range lines.Steps {
						var step stepDocT
						want200(t, h, fmt.Sprintf("/v1/sessions/%s/turns/%s/steps/%d", key, row.Key, st.Step), &step)
						if step.RunID != st.RunID {
							t.Errorf("step %d of turn %s is run %s's, want %s's", st.Step, row.Key, step.RunID, st.RunID)
						}
					}
				}
				// Page by page it is the same list; tail is its end.
				var paged []string
				for at := 0; ; {
					var p turnsDoc
					want200(t, h, fmt.Sprintf("/v1/sessions/%s/turns?limit=2&offset=%d", key, at), &p)
					for _, row := range p.Turns {
						paged = append(paged, row.line())
					}
					if p.NextOffset == nil {
						break
					}
					at = *p.NextOffset
				}
				if !slices.Equal(paged, c.want) {
					t.Errorf("paged by two = %v, want %v", paged, c.want)
				}
				var tail turnsDoc
				want200(t, h, "/v1/sessions/"+key+"/turns?limit=1&tail=1", &tail)
				if len(tail.Turns) != 1 || tail.Turns[0].line() != c.want[len(c.want)-1] || tail.Offset != len(c.want)-1 {
					t.Errorf("tail = %+v, want the last turn", tail)
				}
			})
		})
	}
}

// placedStep is what the tests below read of a step.
type placedStep struct {
	RunID     string `json:"run_id"`
	Status    string
	Turn      *stepTurn
	ToolCalls []struct {
		CallID string `json:"call_id"`
	} `json:"tool_calls"`
}

// TestTurnSteps addresses steps by their turn and by their run: the
// index is the turn's on both, a step nothing holds is not found, and
// the attempt that was cut off stays readable.
func TestTurnSteps(t *testing.T) {
	const run = "a110000000000000000000000000000"
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := contractServer(t, db, "session_turns")
		var turns turnsDoc
		want200(t, h, "/v1/sessions/s_turns/turns", &turns)
		key := turns.Turns[1].Key
		at := "/v1/sessions/s_turns/turns/" + key + "/steps/"
		var step placedStep
		want200(t, h, at+"0", &step)
		if step.RunID != run+"2" || len(step.ToolCalls) != 1 || step.ToolCalls[0].CallID != "l1" || step.Turn == nil ||
			step.Turn.Key != key || step.Turn.Turn != 2 || step.Turn.Step != 0 {
			t.Errorf("step 0 = run %s turn %+v calls %+v, want run 2's with the call l1", step.RunID, step.Turn, step.ToolCalls)
		}
		for _, path := range []string{at + "1", "/v1/runs/" + run + "3/steps/1"} {
			step = placedStep{}
			want200(t, h, path, &step)
			if step.RunID != run+"3" || step.Status != "ok" || step.Turn == nil || step.Turn.Step != 1 || !slices.Equal(step.Turn.Attempts, []string{run + "3"}) {
				t.Errorf("%s = run %s %s turn %+v, want run 3's one attempt", path, step.RunID, step.Status, step.Turn)
			}
		}
		// The run's own steps are numbered on from the run before it.
		var own runPage
		want200(t, h, "/v1/runs/"+run+"3", &own)
		if own.OwnFirstStep != 1 || own.Steps != 1 || own.FirstStep == nil || *own.FirstStep != 1 || own.TurnKey != key {
			t.Errorf("run 3 = own first step %d, %d steps, place %v in turn %q, want 1, 1, 1 in %q", own.OwnFirstStep, own.Steps, own.FirstStep, own.TurnKey, key)
		}
		for path, want := range map[string]int{
			at + "2":                                 http.StatusNotFound,
			at + "x":                                 http.StatusBadRequest,
			at + "1?attempt=2":                       http.StatusNotFound,
			at + "1?attempt=0":                       http.StatusBadRequest,
			"/v1/runs/" + run + "3/steps/0":          http.StatusNotFound, // run 2's
			"/v1/runs/" + run + "3/steps/2":          http.StatusNotFound,
			"/v1/sessions/s_turns/turns/nope":        http.StatusNotFound,
			"/v1/sessions/s_none/turns":              http.StatusNotFound,
			"/v1/sessions/s_turns/turns?limit=x":     http.StatusBadRequest,
			"/v1/sessions/s_turns/turns?namespace=a": http.StatusNotFound,
		} {
			if code, _, body := get(t, h, "/weftbase"+path); code != want {
				t.Errorf("GET %s = %d %s, want %d", path, code, body, want)
			}
		}
	})
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := contractServer(t, db, "step_retried")
		var turns turnsDoc
		want200(t, h, "/v1/sessions/s_retried/turns", &turns)
		at := "/v1/sessions/s_retried/turns/" + turns.Turns[0].Key
		var doc stepLines
		want200(t, h, at+"/steps", &doc)
		if len(doc.Steps) != 1 || doc.Steps[0].RunID != run+"2" || !slices.Equal(doc.Steps[0].Restarts, []string{run + "1"}) {
			t.Fatalf("steps = %+v, want step 0, run 2's, that run 1 tried first", doc.Steps)
		}
		for path, want := range map[string]string{"/steps/0": run + "2", "/steps/0?attempt=1": run + "1", "/steps/0?attempt=2": run + "2"} {
			var step placedStep
			want200(t, h, at+path, &step)
			if step.RunID != want || len(step.Turn.Attempts) != 2 {
				t.Errorf("%s = run %s of %+v, want %s of two", path, step.RunID, step.Turn, want)
			}
		}
	})
}

// TestTurnNested: what a turn's tools started is under it, each at the
// step that asked — the Subagent child under step 0, the Generate a
// handler made under step 1 — and no step of the turn.
func TestTurnNested(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := contractServer(t, db, "session_nested")
		var list struct{ Sessions []sessionRow }
		want200(t, h, "/v1/sessions", &list)
		sess := "/v1/sessions/" + list.Sessions[0].ID + "/turns"
		var turns turnsDoc
		want200(t, h, sess, &turns)
		if len(turns.Turns) != 1 || turns.Turns[0].line() != "1 succeeded 3 [3: 1-4]" {
			t.Fatalf("turns = %+v, want one of runs 1, 2 and 4", turns.Turns)
		}
		var doc turnDoc
		want200(t, h, sess+"/"+turns.Turns[0].Key, &doc)
		var got []string
		for _, n := range doc.Nested {
			at := "?"
			if n.ParentStep != nil {
				at = fmt.Sprint(*n.ParentStep)
			}
			got = append(got, n.Agent+"@"+at)
		}
		if want := []string{"researcher@0", "translator@1"}; !slices.Equal(got, want) {
			t.Errorf("nested = %v, want %v", got, want)
		}
		// The run's own page says the same.
		for _, n := range doc.Nested {
			var row runRow
			want200(t, h, "/v1/runs/"+esc(n.ID), &row)
			if row.TurnKey != doc.Turn.Key || row.ParentStep == nil || *row.ParentStep != *n.ParentStep || row.FirstStep != nil {
				t.Errorf("run %s stands at turn %q step %v, want %q step %v", n.ID, row.TurnKey, row.ParentStep, doc.Turn.Key, *n.ParentStep)
			}
		}
	})
}

// TestStepCallWithoutResult: a session's call has its result in the step
// after it. Turn 4 was interrupted before there was one: its call says
// why it has none; turn 2 of the other session went on, and its has.
func TestStepCallWithoutResult(t *testing.T) {
	for _, c := range []struct {
		fixture, session string
		turn             int
		result           bool
	}{{"thread_busy", "s_busy", 3, false}, {"session_turns", "s_turns", 1, true}} {
		eachStore(t, func(t *testing.T, db obsdb.DB) {
			h := contractServer(t, db, c.fixture)
			var doc turnsDoc
			want200(t, h, "/v1/sessions/"+c.session+"/turns", &doc)
			var st stepDocT
			body := want200(t, h, "/v1/sessions/"+c.session+"/turns/"+doc.Turns[c.turn].Key+"/steps/0", &st)
			hole := slices.ContainsFunc(st.Holes, func(h struct{ Hole, Reason, Fix string }) bool {
				return h.Hole == "not_recorded" && strings.Contains(h.Reason, "a call's result")
			})
			if len(st.ToolCalls) != 1 || (st.ToolCalls[0].Result != nil) != c.result || hole == c.result {
				t.Errorf("%s: step = %s, want a call with its result (%v), else a hole", c.fixture, body, c.result)
			}
		})
	}
}

// TestConversationDroppedTurn: the conversation has the dropped message
// as a turn that never ran, and nothing is skipped; the turns that ended
// early have no reply.
func TestConversationDroppedTurn(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := contractServer(t, db, "thread_busy")
		var doc conversationDoc
		want200(t, h, "/v1/sessions/s_busy/conversation", &doc)
		var got []string
		for _, turn := range doc.Turns {
			reply := "-"
			if turn.Reply != nil {
				reply = *turn.Reply
			}
			got = append(got, fmt.Sprintf("%d %s: %s", turn.Turn, turn.Status, reply))
		}
		want := []string{"1 succeeded: EU only: rps 4120.", "2 succeeded: In one line: all is well.", "3 dropped: -", "4 ended: -",
			"5 succeeded: p99 is 1880 ms.", "6 ended: -", "7 succeeded: error rate 2.3%."}
		if !slices.Equal(got, want) || len(doc.SkippedTurns) != 0 {
			t.Errorf("conversation =\n%s\nskipped %+v, want\n%s\nand none", strings.Join(got, "\n"), doc.SkippedTurns, strings.Join(want, "\n"))
		}
		if d := doc.Turns[2]; d.InputKnown || d.RunCount != 0 || d.Finished != nil || len(d.Marks) != 2 ||
			d.Marks[0].Kind != "turn.end" || d.Marks[0].Fields["state"] != "dropped" || d.Marks[1].Kind != "receipt" || d.Marks[1].Fields["state"] != "dropped" {
			t.Errorf("the dropped turn = %+v, want no run, no known input, its end and its receipt", d)
		}
	})
}

// TestConversationNewsIsNobodysInput: a turn that went on in a new run
// after a call's late answer has that answer last in the run's input, as a
// user message of weft's own: what the user said stays the turn's input.
func TestConversationNewsIsNobodysInput(t *testing.T) {
	said := func(texts ...string) []obsdb.TranscriptBatch {
		var msgs []core.Message
		for _, s := range texts {
			msgs = append(msgs, core.User(s))
		}
		b, err := json.Marshal(msgs)
		if err != nil {
			t.Fatal(err)
		}
		return []obsdb.TranscriptBatch{{Input: true, Messages: b}}
	}
	p := &turnPage{rows: make([]turnRow, 1), turns: []obsdb.Turn{{Runs: []obsdb.RunRow{{ID: "r1"}, {ID: "r2"}}}}}
	got := (&Server{}).conversationTurn(p, 0, map[string][]obsdb.TranscriptBatch{
		"r1": said("Pay it"), "r2": said("Pay it", obsdb.NewsPrefix+`pay {} (call c1). The tool has answered since.`)})
	if got.Input != "Pay it" || !got.InputKnown {
		t.Errorf("input = %q (known %v), want the user's words", got.Input, got.InputKnown)
	}
}

// TestDroppedOnlySession: a session whose one message was dropped has no
// run, yet it is one turn, dropped, and its public id finds it. Asked
// for outside its namespace, the answer says a namespace can be named.
func TestDroppedOnlySession(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		run := "t:1dc0a8fcb42fe9958be91020566a7c64"
		if err := db.Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{{Time: time.Now().Add(-time.Minute), EventName: "weft.thread.receipt",
			Severity: 9, Service: "svc", Resource: map[string]any{"service.name": "svc"},
			Body: `{"kind":"receipt","session":"s_drop","minted_run":"` + run + `","receipt_id":"r1","state":"dropped"}`,
			Attrs: map[string]any{"weft.record": "thread", "weft.content": "none", "weft.run.id": run, "gen_ai.agent.name": "warroom",
				"weft.session.id": "s_drop", "weft.session.namespace": "acme", "weft.session.public_id": "pub_drop", "weft.turn": int64(1)}}}}); err != nil {
			t.Fatal(err)
		}
		h := New(DB(db)).Handler()
		var pub publicResolution
		want200(t, h, "/v1/public/pub_drop", &pub)
		var row sessionRow
		body := want200(t, h, "/v1/sessions/"+pub.SessionID+"?namespace="+pub.Namespace, &row)
		if pub.SessionID != "s_drop" || row.Status != "dropped" || row.Turns != 1 || row.PublicID != "pub_drop" {
			t.Errorf("session = %s, want one dropped turn and its public id", body)
		}
		// The Console shows this sentence too, and its address takes the
		// same parameter.
		want := "no session s_drop without a namespace; if it has one, add ?namespace= and its name to the address"
		if code, _, body := get(t, h, "/weftbase/v1/sessions/s_drop"); code != http.StatusNotFound || !strings.Contains(body, want) {
			t.Errorf("without its namespace = %d %s, want 404: %s", code, body, want)
		}
	})
}

// TestForkPointsToItsOrigin: the turns before a fork's first are the
// session's it was forked from; without that session nothing has them.
func TestForkPointsToItsOrigin(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := contractServer(t, db, "session_forked")
		var doc conversationDoc
		path := "/v1/sessions/s_zoqz3dph6vkaewrlaruzpm3xti/conversation"
		want200(t, h, path, &doc)
		if s := doc.SkippedTurns; len(s) != 1 || s[0].Turn != 1 || s[0].To != 1 || s[0].Reason != "forked" || s[0].SessionID != "s_trip" {
			t.Errorf("skipped = %+v, want turn 1, in s_trip", s)
		}
		if err := db.DeleteSession(context.Background(), obsdb.SessionKey{ID: "s_trip"}); err != nil {
			t.Fatal(err)
		}
		doc = conversationDoc{}
		want200(t, h, path, &doc)
		if s := doc.SkippedTurns; len(s) != 1 || s[0].Reason != "not_recorded" || s[0].SessionID != "" {
			t.Errorf("skipped without the origin = %+v, want not recorded", s)
		}
	})
}

// countReads counts the runs whose words a request reads, and the reads.
type countReads struct {
	obsdb.DB
	obsdb.SessionEventReader
	transcripts, reads, sessions int
}

func (c *countReads) Session(ctx context.Context, key obsdb.SessionKey) (obsdb.SessionRow, error) {
	c.sessions++
	return c.DB.Session(ctx, key)
}

func (c *countReads) Transcripts(ctx context.Context, runs, inputs []string) (map[string][]obsdb.TranscriptBatch, error) {
	c.transcripts, c.reads = c.transcripts+len(runs), c.reads+1
	return c.DB.Transcripts(ctx, runs, inputs)
}

// TestConversationReadsItsPage: a page reads the words of its own turns,
// says which numbers are missing ahead of it, and bounds what it reads.
func TestConversationReadsItsPage(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/page.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for n := 1; n <= 9; n++ {
		if n != 5 && n != 6 { // two turns this server never heard of
			seedRun(t, db, fmt.Sprintf("s_page-t%d", n), "", "s_page", "", map[string]any{"weft.turn": fmt.Sprint(n)})
		}
	}
	reads := &countReads{DB: db, SessionEventReader: db.(obsdb.SessionEventReader)}
	h := Handler(DB(reads))
	var doc conversationDoc
	want200(t, h, "/v1/sessions/s_page/conversation?limit=2&offset=4", &doc)
	if len(doc.Turns) != 2 || doc.Turns[0].Turn != 7 || reads.transcripts != 2 || reads.reads != 1 || doc.TotalTurns != 7 {
		t.Errorf("the page = %d turns of %d, %d transcripts in %d reads; want turns 7 and 8 of 7, 2 in one", len(doc.Turns), doc.TotalTurns, reads.transcripts, reads.reads)
	}
	if reads.sessions != 0 {
		t.Errorf("the session was read %d times beside its turns, want none: one read has both", reads.sessions)
	}
	if s := doc.SkippedTurns; len(s) != 1 || s[0].Turn != 5 || s[0].To != 6 || s[0].Reason != "not_recorded" {
		t.Errorf("skipped = %+v, want 5 to 6, not recorded", s)
	}
	var next conversationDoc
	want200(t, h, "/v1/sessions/s_page/conversation?limit=2&offset=5", &next)
	if len(next.SkippedTurns) != 0 {
		t.Errorf("the next page repeats the gap: %+v", next.SkippedTurns)
	}
}

// TestSessionStatusWords: ?status= takes the words of obsdb.TurnStatus
// and no other.
func TestSessionStatusWords(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/words.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedRun(t, db, "s_ok-t1", "", "s_ok", "", nil)
	h := Handler(DB(db))
	for _, word := range []string{"queued", "running", "waiting", "succeeded", "failed", "cancelled", "interrupted", "ended", "unknown", "dropped"} {
		code, _, body := get(t, h, "/weftbase/v1/sessions?status="+word)
		var page struct{ Sessions []json.RawMessage }
		if code != http.StatusOK {
			t.Errorf("status=%s: %d %s", word, code, body)
			continue
		}
		decode(t, body, &page)
		if (len(page.Sessions) == 1) != (word == "succeeded") {
			t.Errorf("status=%s = %s; want the one session under succeeded alone", word, body)
		}
	}
	for _, word := range []string{"parked", "done"} {
		if code, _, body := get(t, h, "/weftbase/v1/sessions?status="+word); code != http.StatusBadRequest {
			t.Errorf("status=%s: %d %s, want 400", word, code, body)
		}
	}
}

// TestTurnsAt: at= answers the page that holds a turn, on both lists.
func TestTurnsAt(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := New(DB(db)).Handler()
		s := obsdbtest.Steps{Session: "s", Turns: 7, Runs: 2, Steps: 1}
		s.Write(t, db)
		for _, list := range []string{"turns", "conversation"} {
			at := "/v1/sessions/s/" + list + "?limit=3&at="
			for i, offset := range []int{0, 0, 0, 3, 3, 3, 6} {
				var doc turnsDoc
				want200(t, h, at+s.Key(i), &doc)
				if doc.Offset != offset || !slices.ContainsFunc(doc.Turns, func(r turnRow) bool { return r.Key == s.Key(i) && r.Position == i+1 }) {
					t.Errorf("%s at turn %d: offset %d, want %d; %d turns", list, i+1, doc.Offset, offset, len(doc.Turns))
				}
			}
			for q, want := range map[string]int{"gone": http.StatusNotFound, s.Key(0) + "&offset=1": http.StatusBadRequest, s.Key(0) + "&tail=1": http.StatusBadRequest} {
				if code, _, body := get(t, h, "/weftbase"+at+q); code != want {
					t.Errorf("%s at=%s = %d %s, want %d", list, q, code, body, want)
				}
			}
		}
	})
}
