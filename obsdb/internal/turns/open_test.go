package turns

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

// askingSource is a store of sessions of one step that asked for a call, and
// counts those that are folded.
type askingSource struct {
	Source
	events map[obsdb.SessionKey][]obsdb.SessionEvent
	folded int
}

func (s *askingSource) add(id string, events ...obsdb.SessionEvent) {
	k := obsdb.SessionKey{ID: id}
	for i := range events {
		events[i].Session, events[i].TurnKey = k, "trace1"
	}
	s.events[k] = events
}

func (s *askingSource) SessionsAsking(context.Context, time.Time) (out []obsdb.SessionKey, _ error) {
	for k := range s.events {
		out = append(out, k)
	}
	return out, nil
}

func (s *askingSource) Events(_ context.Context, keys []obsdb.SessionKey, _ []string) (out []obsdb.SessionEvent, _ error) {
	for _, k := range keys {
		out = append(out, s.events[k]...)
	}
	return out, nil
}

func (s *askingSource) Facts(_ context.Context, keys []obsdb.SessionKey) (f Facts, _ error) {
	s.folded += len(keys)
	for _, k := range keys {
		r := step("run_"+k.ID, 1, 0, 1, callsReturned)
		r.Namespace, r.SessionID, r.Agent, r.TraceID = "", k.ID, "support", "trace1"
		if strings.HasPrefix(k.ID, "sales") {
			r.Agent = "sales"
		}
		f.Runs, f.Events = append(f.Runs, r), append(f.Events, s.events[k]...)
	}
	return f, nil
}

func (s *askingSource) OutputRuns(context.Context, []string) ([]string, error) { return nil, nil }
func (s *askingSource) Rows(context.Context, []string) ([]obsdb.RunRow, error) { return nil, nil }
func (s *askingSource) Calls(context.Context, []string) ([]Call, error)        { return nil, nil }
func (s *askingSource) TraceCalls(context.Context, []Steps) ([]Call, error)    { return nil, nil }
func (s *askingSource) ProblemCalls(context.Context, []Steps) ([]Call, error)  { return nil, nil }
func (s *askingSource) Answered(context.Context, []string) (map[string][]obsdb.ModelUsage, error) {
	return nil, nil
}
func (s *askingSource) Unspanned(context.Context, []string) (map[string][]obsdb.ModelUsage, error) {
	return nil, nil
}
func (s *askingSource) Held(context.Context, []string) (map[string]core.Usage, error) {
	return nil, nil
}
func (s *askingSource) Transcripts(context.Context, []string, []string) (map[string][]obsdb.TranscriptBatch, error) {
	return nil, nil
}

// request asks for call at sec, to expire at until (0: never).
func request(call, tool string, sec, until int) obsdb.SessionEvent {
	expiry := ""
	if until > 0 {
		expiry = fmt.Sprintf(`,"expiry":%q`, at(until).Format("2006-01-02T15:04:05Z"))
	}
	return event("1", "approval.request", fmt.Sprintf(`{"wait_id":"w%s","call_id":%q,"tool":%q,"at":%q%s}`, call, call, tool, at(sec).Format("2006-01-02T15:04:05Z"), expiry), sec)
}

func openWaits(t *testing.T, s *askingSource, q obsdb.OpenWaitQuery) string {
	t.Helper()
	page, err := OpenWaits(context.Background(), s, q, at(100))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range page.Waits {
		out = append(out, w.Session.ID+"/"+w.CallID)
	}
	if page.More {
		out = append(out, "more")
	}
	return strings.Join(out, " ")
}

func TestOpenWaitsFoldsWhatIsOpen(t *testing.T) {
	s := &askingSource{events: map[obsdb.SessionKey][]obsdb.SessionEvent{}}
	closing := []func(id string) obsdb.SessionEvent{
		func(id string) obsdb.SessionEvent {
			return event("1", "approval.decision", `{"wait_id":"w`+id+`","outcome":"approve","via":"user"}`, 3)
		},
		func(id string) obsdb.SessionEvent {
			return event("1", "approval.decision", `{"wait_id":"w`+id+`","outcome":"canceled","via":"cancel"}`, 3)
		},
		func(id string) obsdb.SessionEvent {
			return event("1", "grant.use", `{"call_id":"`+id+`","grant_id":"g1","outcome":"approved"}`, 3)
		},
	}
	for i := range 10_000 {
		id := fmt.Sprint("s", i)
		if i%4 == 3 { // it expired, and no record says so
			s.add(id, request(id, "pay", 1, 50))
			continue
		}
		s.add(id, request(id, "pay", 1, 0), closing[i%4](id))
	}
	if got := openWaits(t, s, obsdb.OpenWaitQuery{Limit: 100}); got != "" || s.folded != 0 {
		t.Errorf("waits %q, %d sessions folded; want none", got, s.folded)
	}
	s.add("open", request("o1", "pay", 2, 200))
	if got := openWaits(t, s, obsdb.OpenWaitQuery{Limit: 100}); got != "open/o1" || s.folded != 1 {
		t.Errorf("waits %q, %d sessions folded; want the open one", got, s.folded)
	}
}

func TestOpenWaitsOrder(t *testing.T) {
	s := &askingSource{events: map[obsdb.SessionKey][]obsdb.SessionEvent{}}
	s.add("never", request("n1", "pay", 1, 0), request("n2", "mail", 2, 900))
	s.add("soon", request("s1", "pay", 5, 300))
	s.add("sales", request("a1", "pay", 4, 500), request("a2", "mail", 3, 500))
	// Interrupted while it waited: no record closes the request.
	s.add("ended", request("e1", "pay", 1, 200), event("1", "interrupt", `{"target":"boundary"}`, 3))
	for k := range s.events {
		rand.Shuffle(len(s.events[k]), func(i, j int) { s.events[k][i], s.events[k][j] = s.events[k][j], s.events[k][i] })
	}
	const all = "soon/s1 sales/a2 sales/a1 never/n2 never/n1"
	for _, c := range []struct {
		q    obsdb.OpenWaitQuery
		want string
	}{
		{obsdb.OpenWaitQuery{Limit: 5}, all},
		{obsdb.OpenWaitQuery{Limit: 4}, strings.Join(slices.Concat(strings.Fields(all)[:4], []string{"more"}), " ")},
		{obsdb.OpenWaitQuery{Limit: 1}, "soon/s1 more"},
		{obsdb.OpenWaitQuery{Limit: 5, Tool: "mail"}, "sales/a2 never/n2"},
		{obsdb.OpenWaitQuery{Limit: 5, Agent: "support"}, "soon/s1 never/n2 never/n1"},
	} {
		if got := openWaits(t, s, c.q); got != c.want {
			t.Errorf("%+v: %s; want %s", c.q, got, c.want)
		}
	}
}
