package obsdbtest

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// childSession (U14; O11, D3; record contract §2): a helper's child
// session is a session of its own. The lead's run lead has a core
// Subagent child (weft.parent.*, the lead's session id inherited) and
// two Generates inside a handler (weft.caller.*, the session id
// inherited); its child session's run names no run, its lineage in
// weft.session.parent / parent_call. A session is grouped over its own
// runs: the lead's is one, its usage its own; the child sessions
// exist, carry their lineage and resolve; SessionQuery.Parents lists
// them, a whole tree level per read; a session's top-level runs
// (RunQuery.Session) are its own; RunQuery.CallerRunID lists the
// caller-linked runs, whose caller keys never land in a row's meta;
// SessionQuery.Keys reads a known set of sessions in one query.
func childSession(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		db := open(t)
		run := func(id string, shift time.Duration, in int, extra map[string]any) []obsdb.Record {
			recs := []obsdb.Record{
				record(id, "event", "run_start", 0, `{"type":"run_start","id":"`+id+`"}`, extra),
				record(id, "event", "run_finish", 1, `{"type":"run_finish","run_id":"`+id+`","usage":{"input_tokens":`+strconv.Itoa(in)+`,"output_tokens":2},"steps":1}`, extra),
			}
			for i := range recs {
				recs[i].Time = recs[i].Time.Add(shift)
			}
			return recs
		}
		lead := map[string]any{"weft.session.id": "s_lead", "weft.session.public_id": "pub_lead", "weft.turn": int64(1), "gen_ai.agent.name": "investment-lead"}
		with := func(base map[string]any, kv ...any) map[string]any {
			out := map[string]any{}
			for k, v := range base {
				out[k] = v
			}
			for i := 0; i+1 < len(kv); i += 2 {
				out[kv[i].(string)] = kv[i+1]
			}
			return out
		}
		child := map[string]any{
			"weft.session.id": "s_child", "weft.session.public_id": "pub_lead", "weft.turn": int64(1),
			"gen_ai.agent.name":   "market-analyst",
			"weft.session.parent": "s_lead", "weft.session.parent_call": "m1.d1",
		}
		var recs []obsdb.Record
		recs = append(recs, run("s_lead-t1", 0, 20, lead)...)
		recs = append(recs, run("s_lead-t1/0/c_sub", time.Second, 7,
			with(lead, "gen_ai.agent.name", "researcher", "weft.parent.run.id", "s_lead-t1", "weft.parent.call.id", "c_sub"))...)
		recs = append(recs, run("r_nested", 2*time.Second, 5,
			with(lead, "gen_ai.agent.name", "helper", "weft.caller.run.id", "s_lead-t1", "weft.caller.call.id", "c_n"))...)
		recs = append(recs, run("s_child-t1", 3*time.Second, 30, child)...)
		recs = append(recs, run("r_nested2", 4*time.Second, 5,
			with(lead, "gen_ai.agent.name", "helper", "weft.caller.run.id", "s_lead-t1", "weft.caller.call.id", "c_m"))...)
		// A session the child delegated in turn (one level deeper).
		recs = append(recs, run("s_grand-t1", 5*time.Second, 9, map[string]any{
			"weft.session.id": "s_grand", "weft.session.public_id": "pub_lead", "weft.turn": int64(1), "gen_ai.agent.name": "fact-checker",
			"weft.session.parent": "s_child", "weft.session.parent_call": "m1.g1",
		})...)
		span := invokeSpan("s_child-t1", 1, with(child, "gen_ai.usage.input_tokens", int64(30), "gen_ai.usage.output_tokens", int64(2)))
		span.Start, span.End = at(3*time.Second), at(5*time.Second)
		if err := db.Write(ctx(), obsdb.Batch{Records: recs, Spans: []obsdb.Span{span}}); err != nil {
			t.Fatal(err)
		}

		// The child's run row names no run; its lineage is metadata. A
		// nested Generate's names its caller, in columns alone.
		got, err := db.Run(ctx(), "s_child-t1")
		if err != nil {
			t.Fatal(err)
		}
		if got.ParentRunID != "" || got.CallerRunID != "" || got.Meta["weft.session.parent"] != "s_lead" {
			t.Errorf("s_child-t1: parent %q, caller %q, meta %v; want no link and the lineage weft.session.parent", got.ParentRunID, got.CallerRunID, got.Meta)
		}
		nested, err := db.Run(ctx(), "r_nested")
		if err != nil {
			t.Fatal(err)
		}
		if nested.ParentRunID != "" || nested.CallerRunID != "s_lead-t1" || nested.CallerCallID != "c_n" {
			t.Errorf("r_nested link = parent %q, caller (%q, %q); want no parent, caller (s_lead-t1, c_n)",
				nested.ParentRunID, nested.CallerRunID, nested.CallerCallID)
		}
		for _, k := range []string{"weft.caller.run.id", "weft.caller.call.id"} {
			if v, ok := nested.Meta[k]; ok {
				t.Errorf("meta[%s] = %q: a contract key, never metadata", k, v)
			}
		}
		// The lead's Children are its Subagent child alone.
		det, err := db.Run(ctx(), "s_lead-t1")
		if err != nil {
			t.Fatal(err)
		}
		if ids := idsOf(det.Children); !slices.Contains(ids, "s_lead-t1/0/c_sub") || slices.Contains(ids, "s_child-t1") || slices.Contains(ids, "r_nested") {
			t.Errorf("s_lead-t1 children = %v, want its Subagent child, never a caller-linked run", ids)
		}
		// RunQuery.CallerRunID: the runs started from its calls.
		cp, err := db.Runs(ctx(), obsdb.RunQuery{ParentRunID: "*", CallerRunID: "s_lead-t1"})
		if err != nil {
			t.Fatal(err)
		}
		if ids := idsOf(cp.Runs); len(ids) != 2 || !slices.Contains(ids, "r_nested2") || !slices.Contains(ids, "r_nested") {
			t.Errorf("caller-linked runs of s_lead-t1 = %v, want r_nested and r_nested2", ids)
		}
		// RunQuery.Oldest: start order, the cursor paging forward.
		first, err := db.Runs(ctx(), obsdb.RunQuery{ParentRunID: "*", CallerRunID: "s_lead-t1", Oldest: true, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if ids := idsOf(first.Runs); len(ids) != 1 || ids[0] != "r_nested" || first.NextBefore == nil || first.Total != 2 {
			t.Fatalf("oldest caller-linked run of s_lead-t1 = %v (total %d), want [r_nested] and a cursor", ids, first.Total)
		}
		next, err := db.Runs(ctx(), obsdb.RunQuery{ParentRunID: "*", CallerRunID: "s_lead-t1", Oldest: true, Limit: 1,
			Before: *first.NextBefore, BeforeID: first.NextBeforeID})
		if err != nil {
			t.Fatal(err)
		}
		if ids := idsOf(next.Runs); len(ids) != 1 || ids[0] != "r_nested2" {
			t.Errorf("next oldest caller-linked run = %v, want [r_nested2]", ids)
		}

		// Top-level runs: started from no run — no parent, no caller.
		top, err := db.Runs(ctx(), obsdb.RunQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if ids := idsOf(top.Runs); !slices.Equal(ids, []string{"s_grand-t1", "s_child-t1", "s_lead-t1"}) || top.Total != 3 {
			t.Errorf("top-level runs = %v (total %d), want each session's own: a caller-linked run is on its caller's page", ids, top.Total)
		}

		// A session's top-level runs are its own (D3); the lead's
		// Subagent child and nested Generates are not.
		for sid, want := range map[string]string{"s_child": "s_child-t1", "s_lead": "s_lead-t1"} {
			sp, err := db.Runs(ctx(), obsdb.RunQuery{Session: obsdb.SessionKey{ID: sid}})
			if err != nil {
				t.Fatal(err)
			}
			if ids := idsOf(sp.Runs); len(ids) != 1 || ids[0] != want || sp.Total != 1 {
				t.Errorf("top-level runs of session %s = %v (total %d), want [%s]: its own turns", sid, ids, sp.Total, want)
			}
		}

		// Sessions: the lead's, the child's, the grandchild's.
		page, err := db.Sessions(ctx(), obsdb.SessionQuery{})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]obsdb.SessionRow{}
		for _, s := range page.Sessions {
			byID[s.ID] = s
		}
		if page.Total != 3 || len(byID) != 3 {
			t.Fatalf("sessions = %+v (total %d), want s_lead, s_child and s_grand", page.Sessions, page.Total)
		}
		ls := byID["s_lead"]
		if ls.Turns != 1 || ls.Usage.InputTokens != 20 || ls.ParentSession != "" || ls.ParentCall != "" {
			t.Errorf("s_lead = %+v, want 1 turn, input 20 (its own turn alone), no lineage", ls)
		}
		cs := byID["s_child"]
		if cs.Turns != 1 || cs.Usage.InputTokens != 30 || cs.Agent != "market-analyst" ||
			cs.ParentSession != "s_lead" || cs.ParentCall != "m1.d1" {
			t.Errorf("s_child = %+v, want 1 turn, input 30, lineage (s_lead, m1.d1)", cs)
		}
		// The child session resolves; the lead's turns are its own.
		sd, err := db.Session(ctx(), obsdb.SessionKey{ID: "s_child"})
		if err != nil {
			t.Fatalf("Session(s_child): %v — a child session must resolve", err)
		}
		if ids := idsOf(SessionRuns(t, db, sd.Key())); len(ids) != 1 || ids[0] != "s_child-t1" || sd.ParentSession != "s_lead" {
			t.Errorf("Session(s_child) = runs %v, lineage %q; want [s_child-t1] under s_lead", ids, sd.ParentSession)
		}
		ld, err := db.Session(ctx(), obsdb.SessionKey{ID: "s_lead"})
		if err != nil {
			t.Fatal(err)
		}
		if ids := idsOf(SessionRuns(t, db, ld.Key())); len(ids) != 1 || ids[0] != "s_lead-t1" || ld.Usage.InputTokens != 20 {
			t.Errorf("Session(s_lead) = runs %v, input %d; want [s_lead-t1], 20", ids, ld.Usage.InputTokens)
		}

		// SessionQuery.Parents: the sessions it delegated.
		kids, err := db.Sessions(ctx(), obsdb.SessionQuery{Parents: []obsdb.SessionKey{{ID: "s_lead"}}})
		if err != nil {
			t.Fatal(err)
		}
		var kidIDs []string
		for _, s := range kids.Sessions {
			kidIDs = append(kidIDs, s.ID)
		}
		slices.Sort(kidIDs)
		if kids.Total != 1 || !slices.Equal(kidIDs, []string{"s_child"}) {
			t.Errorf("sessions delegated by s_lead = %v (total %d), want [s_child]", kidIDs, kids.Total)
		}
		if none, err := db.Sessions(ctx(), obsdb.SessionQuery{Parents: []obsdb.SessionKey{{ID: "s_grand"}}}); err != nil || none.Total != 0 {
			t.Errorf("sessions delegated by s_grand = %+v (%v), want none", none.Sessions, err)
		}
		// One read lists a whole tree level: every session delegated by
		// any of them.
		level, err := db.Sessions(ctx(), obsdb.SessionQuery{Parents: []obsdb.SessionKey{{ID: "s_child"}, {ID: "s_grand"}, {ID: "s_lead"}}})
		if err != nil {
			t.Fatal(err)
		}
		var levelIDs []string
		for _, s := range level.Sessions {
			levelIDs = append(levelIDs, s.ID)
		}
		slices.Sort(levelIDs)
		if level.Total != 2 || !slices.Equal(levelIDs, []string{"s_child", "s_grand"}) {
			t.Errorf("sessions delegated by [s_child s_grand s_lead] = %v (total %d), want [s_child s_grand]", levelIDs, level.Total)
		}
		if scoped, err := db.Sessions(ctx(), obsdb.SessionQuery{Parents: []obsdb.SessionKey{{ID: "s_child"}, {ID: "s_lead"}}, PublicID: "pub_lead"}); err != nil || scoped.Total != 2 {
			t.Errorf("sessions delegated by [s_child s_lead] under pub_lead = %+v (%v), want s_child and s_grand", scoped.Sessions, err)
		}
		if scoped, err := db.Sessions(ctx(), obsdb.SessionQuery{Parents: []obsdb.SessionKey{{ID: "s_lead"}}, PublicID: "pub_lead"}); err != nil || scoped.Total != 1 || scoped.Sessions[0].ID != "s_child" {
			t.Errorf("sessions delegated by s_lead under pub_lead = %+v (%v), want s_child alone", scoped.Sessions, err)
		}

		// SessionQuery.Keys (U15.2-fix): a known set of sessions in one
		// read — an id no turn carries is absent, each row its whole
		// grouping (s_lead's one turn and its own usage).
		known, err := db.Sessions(ctx(), obsdb.SessionQuery{Keys: []obsdb.SessionKey{{ID: "s_lead"}, {ID: "s_child"}, {ID: "s_never"}}})
		if err != nil {
			t.Fatal(err)
		}
		var knownIDs []string
		for _, s := range known.Sessions {
			knownIDs = append(knownIDs, s.ID)
			if s.ID == "s_lead" && (s.Turns != 1 || s.Usage.InputTokens != 20) {
				t.Errorf("Sessions(Keys) s_lead = %d turns, input %d; want 1, 20", s.Turns, s.Usage.InputTokens)
			}
		}
		slices.Sort(knownIDs)
		if known.Total != 2 || !slices.Equal(knownIDs, []string{"s_child", "s_lead"}) {
			t.Errorf("sessions [s_lead s_child s_never] = %v (total %d), want [s_child s_lead]", knownIDs, known.Total)
		}
		if one, err := db.Sessions(ctx(), obsdb.SessionQuery{Keys: []obsdb.SessionKey{{ID: "s_child"}}, Parents: []obsdb.SessionKey{{ID: "s_lead"}}}); err != nil || one.Total != 1 || one.Sessions[0].ID != "s_child" {
			t.Errorf("sessions [s_child] delegated by s_lead = %+v (%v), want s_child alone", one.Sessions, err)
		}
	}
}
