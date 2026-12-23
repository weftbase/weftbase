package weftbase

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/worker"
)

// refuser is a worker that refuses every command before running it.
type refuser struct{ *stubExec }

func (refuser) Dispatch(_ context.Context, c wire.Command) (wire.Ack, error) {
	return wire.Ack{CommandID: c.CommandID, State: wire.AckRejected, Error: "not served here"}, nil
}

// turns drives the turns of one session over the API. Nothing exports
// here: a turn's trace is what trace writes.
type turns struct {
	t    *testing.T
	app  *App
	url  string
	sess string
}

func (s turns) post(agent string, input map[string]any) (int, map[string]any) {
	s.t.Helper()
	return postJSON(s.t, s.url+"/v1/runs", map[string]any{"agent": agent, "session_id": s.sess, "input": input})
}

func (s turns) admit(agent string) string {
	s.t.Helper()
	code, run := s.post(agent, map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi"}}}}})
	if code != 202 {
		s.t.Fatalf("admit on %s: %d %v", agent, code, run)
	}
	return run["id"].(string)
}

// ran is a turn a worker ran to its end.
func (s turns) ran() string {
	s.t.Helper()
	id := s.admit("support")
	waitRun(s.t, s.app, id, sessions.StatusSucceeded)
	return id
}

// canceled is a turn canceled in the queue: no worker serves its agent.
func (s turns) canceled() string {
	s.t.Helper()
	id := s.admit("idle")
	if code, body := postJSON(s.t, s.url+"/v1/runs/"+id+"/cancel", map[string]any{}); code != 202 {
		s.t.Fatalf("cancel: %d %v", code, body)
	}
	return id
}

// handed waits until the run is in a worker's hands, unstarted.
func (s turns) handed(id string) {
	s.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var cmd string
		if err := s.app.control.Read(context.Background(), func(tx store.Tx) error {
			return store.QueryRow(tx, `SELECT command_id FROM runs WHERE id = ?`, id).Scan(&cmd)
		}); err != nil {
			s.t.Fatal(err)
		}
		if cmd != "" {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("run %s was never handed to a worker", id)
		}
	}
}

// set writes a run's ledger columns.
func (s turns) set(id, columns string, args ...any) {
	s.t.Helper()
	if err := s.app.control.InTx(context.Background(), func(tx store.Tx) error {
		_, err := store.Exec(tx, `UPDATE runs SET `+columns+` WHERE id = ?`, append(args, id)...)
		return err
	}); err != nil {
		s.t.Fatal(err)
	}
}

// endedLongAgo puts a run's end past the wait for its trace.
func (s turns) endedLongAgo(id string) {
	s.set(id, `finished_at = ?`, time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z"))
}

// trace is what the trace store holds of a turn an hour old.
type trace struct {
	batches  []string // the messages records' bodies
	emitted  int      // how many the run says it sent (default all of them)
	unfinish bool     // the trace stops before the run's end
}

const said = `[{"role":"user","content":[{"type":"text","text":"my order is 42"}]}]`
const answered = `[{"role":"assistant","content":[{"type":"text","text":"noted"}]}]`

func (s turns) trace(id string, tr trace) {
	s.t.Helper()
	at := time.Now().Add(-time.Hour).UTC()
	traceID := fmt.Sprintf("%032x", time.Now().UnixNano())
	attrs := func(kv map[string]any) map[string]any {
		out := map[string]any{"weft.run.id": id, "gen_ai.agent.name": "support", "weft.session.id": s.sess, "weft.turn": "1"}
		for k, v := range kv {
			out[k] = v
		}
		return out
	}
	event := func(typ string, pos int64) obsdb.Record {
		return obsdb.Record{Time: at, EventName: "weft.event", TraceID: traceID, SpanID: "0102030405060708", Severity: 9,
			Body: `{"type":"` + typ + `","id":"` + id + `"}`, Service: "support",
			Attrs: attrs(map[string]any{"weft.record": "event", "weft.event.type": typ, "weft.event.pos": pos})}
	}
	b := obsdb.Batch{Records: []obsdb.Record{event("run_start", 0)}}
	for i, body := range tr.batches {
		b.Records = append(b.Records, obsdb.Record{Time: at, EventName: "weft.messages", TraceID: traceID, SpanID: "0102030405060708",
			Severity: 9, Body: body, Service: "support",
			Attrs: attrs(map[string]any{"weft.record": "messages", "weft.messages.index": int64(i), "weft.messages.input": i == 0})})
	}
	if !tr.unfinish {
		b.Records = append(b.Records, event("run_finish", 1))
		if tr.emitted == 0 {
			tr.emitted = len(tr.batches)
		}
		b.Spans = []obsdb.Span{{TraceID: traceID, SpanID: "0102030405060708", Name: "invoke_agent support", Kind: 1, Start: at, End: at.Add(time.Second),
			StatusCode: 1, Service: "support", Attrs: attrs(map[string]any{"gen_ai.operation.name": "invoke_agent",
				"weft.run.events": int64(2), "weft.run.messages": int64(tr.emitted)})}}
	}
	if err := s.app.Traces().Write(context.Background(), b); err != nil {
		s.t.Fatal(err)
	}
}

// TestATurnNeverLosesItsHistory: a turn that sends only its new message
// is given the conversation so far, or is refused when some of it is
// missing. It never runs on an empty or cut memory in silence.
func TestATurnNeverLosesItsHistory(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir(), BuildDigest(digestA))
	script := make([]wefttest.Step, 40)
	for i := range script {
		script[i] = wefttest.Say("noted")
	}
	if err := app.Agent(core.New(wefttest.Script(script...), core.Name("support"))); err != nil {
		t.Fatal(err)
	}
	silent, refusing := newStub("silent"), refuser{newStub("refusing")}
	refusing.reg.Build.Digest = "sha256:5ac"
	for _, ex := range []worker.Executor{silent, refusing} {
		if _, err := app.Executor(ex); err != nil {
			t.Fatal(err)
		}
	}
	idle := []byte(`{"weft":1,"agents":[{"name":"idle"}]}`)
	if _, err := app.Registry().RegisterIn(context.Background(), tenant.Default(), digestB, wire.BuildBinary,
		[]registry.AgentSpec{{Name: "idle", Manifest: idle, ManifestHash: registry.ManifestHash(idle)}}); err != nil {
		t.Fatal(err)
	}

	const missing = "session_history_missing"
	for _, c := range []struct {
		name    string
		before  func(s turns)
		code    string // "": admitted
		history int    // messages put before the new one
	}{
		{name: "a first turn", before: func(turns) {}},
		{name: "an earlier turn with its whole transcript", history: 2, before: func(s turns) {
			s.trace(s.ran(), trace{batches: []string{said, answered}})
		}},
		{name: "canceled in the queue", before: func(s turns) { s.canceled() }},
		{name: "refused by its worker", before: func(s turns) {
			waitRun(s.t, s.app, s.admit("refusing"), sessions.StatusFailed)
		}},
		{name: "a whole transcript, then a turn canceled in the queue", history: 2, before: func(s turns) {
			s.trace(s.ran(), trace{batches: []string{said, answered}})
			s.canceled()
		}},
		{name: "ended a moment ago, no trace yet", code: "session_settling", before: func(s turns) { s.ran() }},
		{name: "no trace at all", code: missing, before: func(s turns) { s.endedLongAgo(s.ran()) }},
		{name: "no trace, then a turn canceled in the queue", code: missing, before: func(s turns) {
			s.endedLongAgo(s.ran())
			s.canceled()
		}},
		{name: "its worker was lost while it ran", code: missing, before: func(s turns) {
			id := s.ran()
			s.set(id, `status = 'failed', error = 'worker_lost: gone'`)
			s.endedLongAgo(id)
		}},
		{name: "canceled in a worker's hands, its start never reported", code: missing, before: func(s turns) {
			id := s.admit("silent")
			s.handed(id)
			if code, body := postJSON(s.t, s.url+"/v1/runs/"+id+"/cancel", map[string]any{}); code != 202 {
				s.t.Fatalf("cancel: %d %v", code, body)
			}
			s.endedLongAgo(id)
		}},
		{name: "a trace without messages", code: missing, before: func(s turns) {
			id := s.ran()
			s.trace(id, trace{})
			s.endedLongAgo(id)
		}},
		{name: "a transcript with a lost part", code: missing, before: func(s turns) {
			id := s.ran()
			s.trace(id, trace{batches: []string{said}, emitted: 2})
			s.endedLongAgo(id)
		}},
		{name: "a transcript that cannot be read", code: missing, before: func(s turns) {
			id := s.ran()
			s.trace(id, trace{batches: []string{said, `{"role":`}})
			s.endedLongAgo(id)
		}},
		{name: "a trace that stops before the turn's end", code: missing, before: func(s turns) {
			id := s.ran()
			s.trace(id, trace{batches: []string{said}, unfinish: true})
			s.endedLongAgo(id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := turns{t: t, app: app, url: ts.URL, sess: "ses_" + strings.ReplaceAll(c.name, " ", "_")}
			c.before(s)
			code, doc := s.post("support", map[string]any{"prompt": "which order?"})
			if c.code == "" {
				if code != 202 {
					t.Fatalf("the turn: %d %v, want it admitted", code, doc)
				}
				var in wire.Input
				b, _ := json.Marshal(doc["input"])
				if err := json.Unmarshal(b, &in); err != nil {
					t.Fatal(err)
				}
				if got := max(len(in.Messages)-1, 0); got != c.history {
					t.Fatalf("%d messages of history, want %d: %s", got, c.history, b)
				}
				return
			}
			e, _ := doc["error"].(map[string]any)
			if code != 409 || e["code"] != c.code {
				t.Fatalf("the turn: %d %v, want 409 %s", code, doc, c.code)
			}
			if c.code != missing {
				return
			}
			msg, _ := e["message"].(string)
			for _, want := range []string{"start a new session", "input.messages", "try again"} {
				if !strings.Contains(msg, want) {
					t.Errorf("the refusal does not say %q: %s", want, msg)
				}
			}
			// The caller that holds the conversation can go on with it.
			s.admit("support")
		})
	}
}

// TestATurnWithTheTraceStoreDown: nothing is known to be missing, so the
// refusal is one to retry.
func TestATurnWithTheTraceStoreDown(t *testing.T) {
	app, ts := apiNode(t)
	if err := app.Traces().Close(); err != nil {
		t.Fatal(err)
	}
	code, doc := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "session_id": "s1", "input": map[string]any{"prompt": "hi"}})
	e, _ := doc["error"].(map[string]any)
	if msg, _ := e["message"].(string); code != 503 || e["code"] != "unavailable" || !strings.Contains(msg, "try again") {
		t.Fatalf("a turn with the trace store down: %d %v", code, doc)
	}
}

// TestTheSessionNamespaceIsReserved: a run started here belongs to the
// server's own sessions, whose namespace is empty.
func TestTheSessionNamespaceIsReserved(t *testing.T) {
	_, ts := apiNode(t)
	for _, v := range []string{"other", ""} {
		code, doc := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "input": map[string]any{"prompt": "hi"},
			"metadata": map[string]string{"weft.session.id": "s1", "weft.session.namespace": v}})
		e, _ := doc["error"].(map[string]any)
		if msg, _ := e["message"].(string); code != 400 || e["code"] != "bad_request" || !strings.Contains(msg, "weft.session.namespace") {
			t.Errorf("namespace %q: %d %v, want 400 naming the key", v, code, doc)
		}
	}
	if _, page := getJSON(t, ts.URL+"/v1/runs"); len(page["runs"].([]any)) != 0 {
		t.Errorf("a refused run was admitted: %v", page["runs"])
	}
}
