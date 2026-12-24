package main

import (
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/weftbase/weftbase/examples/demo/shop"
)

// demoCase is one session of the first batch, found by its title.
type demoCase struct {
	title  string
	status string
	turns  int
	show   func(t *testing.T, s sessionReader)
}

// sessionReader reads one session, its page of the conversation read
// already.
type sessionReader struct {
	t       *testing.T
	c       client
	session any
	turns   []any
}

// step is step n (from 0) of a turn of the conversation.
func (r sessionReader) step(turn, n int) any {
	return getAny(r.t, r.c, r.path("/turns/"+str(r.turns, turn, "key")+"/steps/"+strconv.Itoa(n)))
}

func (r sessionReader) path(sub string) string {
	return "/v1/sessions/" + str(r.session, "session_id") + sub + "?namespace=" + url.QueryEscape(str(r.session, "namespace"))
}

// calls are the calls of a step: the tool and what the model read back.
func calls(step any) (out []string) {
	for _, call := range list(step, "tool_calls") {
		out = append(out, str(call, "name")+" "+str(call, "result", "content"))
	}
	return out
}

func marks(turn any, kind string) (out []any) {
	for _, m := range list(turn, "marks") {
		if at(m, "kind") == kind {
			out = append(out, m)
		}
	}
	return out
}

var demoCases = []demoCase{
	{"Restocking two products: one step failed, then the whole second request", "failed", 2, func(t *testing.T, s sessionReader) {
		first, second := s.turns[0], s.turns[1]
		if at(first, "status") != "succeeded" || num(first, "steps") != 5 || num(first, "tool_errors") != 1 {
			t.Errorf("the first turn = %v", first)
		}
		if got := calls(s.step(0, 2)); len(got) != 1 || !strings.Contains(got[0], "DOCK_FULL") {
			t.Errorf("its third step = %q", got)
		}
		if at(second, "status") != "failed" || num(second, "steps") != 3 || !strings.Contains(str(second, "err"), "500") {
			t.Errorf("the second turn = %v", second)
		}
	}},
	{"Shipping labels: the worker was lost while printing", "failed", 1, func(t *testing.T, s sessionReader) {
		if err := str(s.turns, 0, "err"); !strings.HasPrefix(err, "worker_lost") {
			t.Errorf("the turn's error = %q", err)
		}
		if step := s.step(0, 1); at(step, "tool_calls", 0, "name") != "print_labels" || at(step, "tool_calls", 0, "result") != nil {
			t.Errorf("the step at work when it was lost = %v", step)
		}
		lines := getAny(t, s.c, s.path("/turns/"+str(s.turns, 0, "key")+"/steps"))
		if num(s.turns[0], "steps") < 1 || at(lines, "total") != 2.0 || at(lines, "steps", 0, "calls", 0, "status") != "ok" || at(lines, "steps", 1, "calls", 0, "status") != "unknown" {
			t.Errorf("%v steps ended, and the lines are %v", at(s.turns, 0, "steps"), lines)
		}
	}},
	{"Courier invoice: the bank did not answer, it may have been paid", "succeeded", 1, func(t *testing.T, s sessionReader) {
		if got := calls(s.step(0, 0)); len(got) != 1 || !strings.HasPrefix(got[0], "pay_invoice OUTCOME_UNKNOWN:") {
			t.Errorf("the payment = %q", got)
		}
	}},
	{"Two refunds in one message, both wait for a yes", "waiting", 1, func(t *testing.T, s sessionReader) {
		if at(s.session, "waiting", "count") != 2.0 || at(s.session, "waiting", "expires") != nil {
			t.Errorf("it waits: %v, want two calls and no end", at(s.session, "waiting"))
		}
	}},
	{"Kettle order: needs an answer within 15 minutes", "waiting", 1, func(t *testing.T, s sessionReader) {
		if at(s.session, "waiting", "count") != 1.0 || at(s.session, "waiting", "expires") == nil {
			t.Errorf("it waits: %v, want one call with an end", at(s.session, "waiting"))
		}
	}},
	{"Returning the kettle: a copy of an earlier chat, waits in the store's app", "waiting", 2, func(t *testing.T, s sessionReader) {
		if w := at(s.turns, 1, "waits", 0); str(s.session, "forked_from_session") == "" || at(w, "answer", "here") != false {
			t.Errorf("a fork of %v that waits: %v", at(s.session, "forked_from_session"), w)
		}
	}},
	{"Three refunds in one message, all refused", "succeeded", 1, func(t *testing.T, s sessionReader) {
		if states := tally(list(s.turns, 0, "waits"), "state"); states["denied"] != 3 || at(s.turns, 0, "denied") != 3.0 {
			t.Errorf("waits %v, %v denied", states, at(s.turns, 0, "denied"))
		}
	}},
	{"Coffee gift: the first model kept failing, another one answered", "succeeded", 1, func(t *testing.T, s sessionReader) {
		tries := list(s.step(0, 1), "attempts")
		if len(tries) != 3 || at(tries, 0, "http_status") != 503.0 || at(tries, 1, "layer") != "retry" || at(tries, 1, "outcome") != "error" ||
			at(tries, 2, "layer") != "fallback" || at(tries, 2, "outcome") != "ok" {
			t.Errorf("the tries = %v", tries)
		}
	}},
	{"Import costs: the tariff lookup failed, three agents down", "succeeded", 1, func(t *testing.T, s sessionReader) {
		below := list(getAny(t, s.c, s.path("/family")), "nodes")
		if len(below) != 4 || at(below, 1, "agent") != "freight" || at(below, 1, "from", "session_id") != at(s.session, "session_id") ||
			at(below, 3, "agent") != "tariffs" || at(below, 3, "status") != "failed" {
			t.Fatalf("the buyer started %v", below)
		}
		s.session = below[1]
		s.turns = list(getAny(t, s.c, s.path("/conversation")), "turns")
		customs := at(s.step(0, 0), "tool_calls", 0, "child_run_id")
		runs := list(getAny(t, s.c, "/v1/runs?parent=*&chains=0&limit=300"), "runs")
		tariffs := find(runs, func(r any) bool { return customs != nil && at(r, "parent_run_id") == customs })
		if at(tariffs, "agent") != "tariffs" || at(tariffs, "status") != "failed" {
			t.Errorf("under customs (%v): %v", customs, tariffs)
		}
	}},
	{"Eight suppliers asked for a price at the same time", "succeeded", 2, func(t *testing.T, s sessionReader) {
		nested := list(getAny(t, s.c, s.path("/turns/"+str(s.turns, 0, "key"))), "nested")
		if len(nested) != 8 || at(nested, 0, "agent") != "supplier-quotes" || at(nested, 7, "parent_step") != 0.0 {
			t.Errorf("the subagents = %v", nested)
		}
	}},
	{"Gift wrap and this month's orders: a long chat, summarised on the way", "succeeded", 12, func(t *testing.T, s sessionReader) {
		n := 0
		for _, turn := range s.turns {
			n += len(marks(turn, "compaction"))
		}
		if n != 1 {
			t.Errorf("%d compactions, want 1", n)
		}
	}},
	{"Store credit: a newer version of the agent took over", "succeeded", 2, func(t *testing.T, s sessionReader) {
		if a, b := at(s.turns, 0, "agent_version", "number"), at(s.turns, 1, "agent_version", "number"); a != 1.0 || b != 2.0 {
			t.Errorf("versions %v, then %v", a, b)
		}
		if d := getAny(t, s.c, "/v1/agents/refunds/versions/1/diff/2"); at(d, "instructions_changed") != true {
			t.Errorf("refunds 1 → 2 = %v", d)
		}
	}},
	{"Small orders: two allowed in advance, the third had to ask", "succeeded", 3, func(t *testing.T, s sessionReader) {
		used := marks(s.turns[1], "grant.expire")
		if len(used) != 1 || at(used, 0, "fields", "uses") != 2.0 || at(used, 0, "fields", "reason") != "max_uses" {
			t.Errorf("the grant's end = %v", used)
		}
		if via := at(s.turns, 2, "waits", 0, "decisions", 0, "via"); via != "user" {
			t.Errorf("the third order was decided via %v", via)
		}
	}},
	{"Order on hold, with a record this version does not know", "succeeded", 1, func(t *testing.T, s sessionReader) {
		if m := marks(s.turns[0], "order.hold"); len(m) != 1 || at(m, 0, "lane") != "other" || at(m, 0, "fields", "until") != "2026-11-09" {
			t.Errorf("its record = %v", list(s.turns, 0, "marks"))
		}
	}},
}

// checkCases finds every named case through /v1.
func checkCases(t *testing.T, c client) {
	sessions := list(getAny(t, c, "/v1/sessions?limit=200"), "sessions")
	for _, want := range demoCases {
		t.Run(want.title, func(t *testing.T) {
			s := find(sessions, func(s any) bool { return at(s, "title") == want.title })
			if s == nil {
				t.Fatal("no session has this title")
			}
			r := sessionReader{t: t, c: c, session: s}
			if r.turns = list(getAny(t, c, r.path("/conversation")), "turns"); at(s, "status") != want.status || len(r.turns) != want.turns {
				t.Fatalf("%v, %d turns, want %s, %d", at(s, "status"), len(r.turns), want.status, want.turns)
			}
			want.show(t, r)
		})
	}
	t.Run("a run with no session", func(t *testing.T) {
		runs := list(getAny(t, c, "/v1/runs?chains=1&limit=300"), "runs")
		if find(runs, func(r any) bool { return at(r, "prompt_preview") == shop.AskTracking && str(r, "session_id") == "" }) == nil {
			t.Error("none")
		}
	})
}
