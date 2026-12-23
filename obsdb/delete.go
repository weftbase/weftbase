package obsdb

import "slices"

// SpanLink is one stored span's place in its trace, what DeletedSpans
// walks: its key, its parent and the weft.run.id it carries ("" for a
// non-weft span).
type SpanLink struct {
	TraceID, SpanID, ParentSpanID, RunID string
	// Own marks a span that goes whatever its run id says: one of the
	// session being deleted, or of the part of a shared run id that goes
	// (SplitRuns).
	Own bool
}

// RunPart is the rows filed under one run id that one session wrote in
// one trace. A run id alone does not say whose a row is: two sessions
// forked from one another while a Subagent call waited give its child,
// and the call, one id.
type RunPart struct {
	RunID, TraceID string
	Session        SessionKey // zero for rows that name none
}

// SplitRuns says which rows go when the runs ids are deleted for the
// sessions owners: whole are the ids every row of which goes, own the
// parts that go of the ids another session's rows share — what is left
// of those is a run still. parts are the ids' stored parts, and named
// the sessions each trace names: a row that names no session is its
// trace's. Of a shared id, a row neither says anything about stays until
// the last session goes. An id none of whose rows is the owners' (a link
// to it names an id two sessions share) is in neither. No owners: every
// id goes whole.
func SplitRuns(ids []string, parts []RunPart, named map[string][]SessionKey, owners []SessionKey) (whole []string, own []RunPart) {
	if len(owners) == 0 {
		return ids, nil
	}
	owned := func(ks []SessionKey) bool {
		return slices.ContainsFunc(ks, func(k SessionKey) bool { return slices.Contains(owners, k) })
	}
	of := map[string][]RunPart{}
	for _, p := range parts {
		of[p.RunID] = append(of[p.RunID], p)
	}
	for _, id := range ids {
		var its []RunPart
		others, inTrace := false, false
		for _, p := range of[id] {
			says := named[p.TraceID]
			inTrace = inTrace || owned(says)
			if !p.Session.IsZero() {
				says = []SessionKey{p.Session}
			}
			switch {
			case owned(says):
				its = append(its, p)
			case len(says) > 0:
				others = true
			}
		}
		switch {
		// The second: a child that names a session of its own, in the
		// trace of the run that started it.
		case !others, len(its) == 0 && inTrace:
			whole = append(whole, id)
		default:
			own = append(own, its...)
		}
	}
	return whole, own
}

// SpanKey names one span.
type SpanKey struct {
	TraceID, SpanID string
}

// DeletedSpans is the rule both backends delete spans by (DB.DeleteRun,
// DeleteSession, Sweep): the deleted runs' own spans, a deleted
// session's (SpanLink.Own) and, transitively,
// the non-weft spans below them — a span carrying a run id stops the
// walk, so a run that is kept keeps its spans. A derived run (§9 of
// the record contract: no run id on any span) is named by its id: its
// root span seeds the walk, which takes its subtree — a nested root's
// too, which is its child run, deleted with it (StockTraces names the
// traces to read). It is the rule a run's
// app logs are attributed by (DB.OtherLogs), so a deleted run takes
// exactly the log records its logs page showed: the backends delete the
// non-weft log records emitted under the returned spans. all holds
// every span of the traces the deleted runs' spans are in; deleted is
// the set of run ids being deleted. A span comes before the one above
// it, so a deletion cut short leaves no span its retry cannot reach.
func DeletedSpans(all []SpanLink, deleted map[string]bool) []SpanKey {
	children := map[SpanKey][]SpanLink{}
	for _, s := range all {
		if s.ParentSpanID != "" {
			p := SpanKey{s.TraceID, s.ParentSpanID}
			children[p] = append(children[p], s)
		}
	}
	set := map[SpanKey]bool{}
	var reached []SpanKey
	for _, s := range all {
		// A derived run's root carries no run id (weft's record contract
		// §9): it is named by its derived id, otel-<trace>-<span>.
		if s.Own || (s.RunID != "" && deleted[s.RunID]) || (s.RunID == "" && deleted[StockRunID(s.TraceID, s.SpanID)]) {
			k := SpanKey{s.TraceID, s.SpanID}
			if !set[k] {
				set[k] = true
				reached = append(reached, k)
			}
		}
	}
	for i := 0; i < len(reached); i++ {
		for _, c := range children[reached[i]] {
			ck := SpanKey{c.TraceID, c.SpanID}
			if set[ck] || c.RunID != "" {
				continue
			}
			set[ck] = true
			reached = append(reached, ck)
		}
	}
	slices.Reverse(reached)
	return reached
}

// StockRunsOf is the derived run ids (StockRunID) of the deleted span
// keys that are non-weft spans (no run id in all) and not already in
// deleted: the derived runs whose root a deletion takes — a stock agent
// under a deleted weft run's tool, whose row is no child of it (weft's record
// contract §9: the walk stops at a weft span) yet would outlive every span it was
// derived from. A key that is no root names no row; deleting by its id
// deletes nothing.
func StockRunsOf(all []SpanLink, keys []SpanKey, deleted map[string]bool) []string {
	weft := map[SpanKey]bool{}
	for _, l := range all {
		if l.RunID != "" {
			weft[SpanKey{l.TraceID, l.SpanID}] = true
		}
	}
	var out []string
	for _, k := range keys {
		if id := StockRunID(k.TraceID, k.SpanID); !weft[k] && !deleted[id] {
			out = append(out, id)
		}
	}
	return out
}
