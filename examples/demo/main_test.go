package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/examples/demo/shop"
)

// outbox reads the events GET path replays (an SSE stream) until ctx
// ends.
func outbox(t *testing.T, ctx context.Context, c client, path string) []any {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out []any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var e any
			if json.Unmarshal([]byte(data), &e) == nil {
				out = append(out, e)
			}
		}
	}
	return out
}

// getAny reads path into a generic JSON value.
func getAny(t *testing.T, c client, path string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := c.get(context.Background(), path, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// at walks a decoded JSON value: keys for objects, ints for arrays.
func at(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

func list(v any, path ...any) []any {
	a, _ := at(v, path...).([]any)
	return a
}

func num(v any, path ...any) float64 {
	f, _ := at(v, path...).(float64)
	return f
}

func str(v any, path ...any) string {
	s, _ := at(v, path...).(string)
	return s
}

// find is the first element of rows that is.
func find(rows []any, is func(any) bool) any {
	for _, r := range rows {
		if is(r) {
			return r
		}
	}
	return nil
}

// ofApp tells the runs of the sessions an app keeps itself (threads.go,
// office.go): the only ones with a namespace.
func ofApp(r any) bool { return str(r, "namespace") != "" }

func ofDesk(r any) bool { return at(r, "namespace") == deskNamespace }

// refundTalk is the refunds conversation of two turns and one approval.
func refundTalk(s any) bool {
	return at(s, "first_prompt") == shop.AskRefund && at(s, "turns") == 2.0
}

// tally counts rows by the string at key.
func tally(rows []any, key string) map[string]int {
	out := map[string]int{}
	for _, r := range rows {
		out[str(r, key)]++
	}
	return out
}

// What the first batch leaves in /v1, by the scripts of the scenes.
const (
	// Runs of the desk's sessions, one per model step: 18 of the desk
	// (12 turns, 6 of them of two steps), 2 of its fork, 2 of its subagent.
	deskRuns = 22
	// The back office's: the small orders 6, the import costs 2 and 2 of
	// the freight subagent, the hold 1.
	officeRuns = 11
	// The other logical runs: support 14 (two of them the rollout's),
	// refunds 10, warehouse 6, reports 2, concierge, payouts, labels and
	// the derived recommender.
	shopRuns = 36
	// Every run: with 9 resumes and the subagents', 2 of billing, 9 of
	// supplier-quotes, 1 each of loyalty, customs and tariffs.
	allRuns = deskRuns + officeRuns + shopRuns + 23
)

// The demo boots, plays its first batch with no scripted latency, and
// /v1 then shows everything the Console is built against: each subtest
// is one thing a screen needs, read from the real API over real data.
func TestDemo(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	ready := make(chan client, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, config{addr: "127.0.0.1:0", dir: t.TempDir(), speed: 0, out: io.Discard},
			func(url, key string) { ready <- client{base: url, key: key} })
	}()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("the demo did not stop")
		}
	})
	var c client
	select {
	case c = <-ready:
	case err := <-done:
		done <- err
		t.Fatalf("the demo ended early: %v", err)
	case <-time.After(3 * time.Minute):
		t.Fatal("the first batch did not finish")
	}

	// The runs reach the trace store over OTLP in batches (records
	// first, spans up to a second later): wait until nothing runs, every
	// run has its spans, and nothing was ingested for two seconds.
	var all []any
	deadline := time.Now().Add(40 * time.Second)
	ingested, since := -1.0, time.Now()
	for {
		all = list(getAny(t, c, "/v1/runs?parent=*&chains=0&limit=300"), "runs")
		var unsettled []any
		for _, r := range all {
			if s := at(r, "status"); s == "running" || s == "queued" || at(r, "settling") == true || at(r, "ledger_only") == true ||
				len(list(getAny(t, c, "/v1/runs/"+url.PathEscape(str(r, "id"))+"/spans"), "spans")) == 0 {
				unsettled = append(unsettled, at(r, "agent"))
			}
		}
		if n := num(getAny(t, c, "/v1/meta"), "ingest", "accepted"); n != ingested {
			ingested, since = n, time.Now()
		}
		if len(unsettled) == 0 && len(all) >= allRuns && time.Since(since) > 2*time.Second {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the batch's traces did not settle: %d rows, want %d, unsettled %v: %v", len(all), allRuns, unsettled, tally(all, "agent"))
		}
		time.Sleep(250 * time.Millisecond) // a round is a request a run: leave the node time to store
	}
	if len(all) != allRuns {
		t.Errorf("%d runs, want %d: %v", len(all), allRuns, tally(all, "agent"))
	}
	chains := list(getAny(t, c, "/v1/runs?chains=1&limit=300"), "runs")
	byAgent := func(rows []any, agent string) []any {
		var out []any
		for _, r := range rows {
			if at(r, "agent") == agent {
				out = append(out, r)
			}
		}
		return out
	}

	t.Run("cases", func(t *testing.T) { checkCases(t, c) })

	t.Run("placements and versions", func(t *testing.T) {
		via := map[any]bool{}
		for _, r := range chains {
			if at(r, "agent_version") == nil {
				continue // an app's own run (desk), a derived one
			}
			via[at(r, "resolved_via")] = true
			if num(r, "agent_version", "number") < 1 || !strings.HasPrefix(str(r, "meta", "weftbase.agent_version"), "agv_") {
				t.Errorf("run %v: version %v", at(r, "id"), at(r, "agent_version"))
			}
		}
		if !via["label:prod"] || !via["label:staging"] || !via["latest"] {
			t.Errorf("resolved_via seen: %v", via)
		}
		// The local build reports with no wiring of its own: the
		// supervisor hands it the node's URL and an ingest key.
		refunds := byAgent(chains, "refunds")
		if len(refunds) == 0 || at(refunds[0], "service") != "refunds-build" || at(refunds[0], "placement") != "local" {
			t.Fatalf("the local build's runs = %v", refunds)
		}
		if s := byAgent(chains, "support"); len(s) == 0 || at(s[0], "service") != "support-build" || at(s[0], "placement") != "local" {
			t.Errorf("support's service %v, placement %v", at(s, 0, "service"), at(s, 0, "placement"))
		}
	})

	t.Run("two versions and the live label", func(t *testing.T) {
		// Both versions answered under prod (it moved to #2 and back)
		// and #2 under staging, each run on the version its label named.
		runs := map[string]int{}
		for _, r := range byAgent(chains, "support") {
			runs[str(r, "resolved_via")+" #"+strconv.Itoa(int(num(r, "agent_version", "number")))]++
		}
		if len(runs) != 3 || runs["label:prod #1"] < 7 || runs["label:prod #2"] != 1 || runs["label:staging #2"] < 2 {
			t.Errorf("support's runs by label and version = %v", runs)
		}
		stream, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var moves []any
		for _, e := range outbox(t, stream, c, "/v1/events?type=label.moved") {
			if at(e, "data", "agent") == "support" && at(e, "data", "label") == "prod" {
				moves = append(moves, e)
			}
		}
		if len(moves) != 3 {
			t.Errorf("support's prod label moved %d times, want 3 (set, rolled out, rolled back): %v", len(moves), moves)
		}
	})

	t.Run("statuses", func(t *testing.T) {
		states := map[any]int{}
		for _, r := range chains {
			if ofApp(r) {
				continue
			}
			states[at(r, "status")]++
			if at(r, "resumed_from") != nil {
				t.Errorf("a resume is a row of its own: %v", at(r, "id"))
			}
		}
		// waiting: two refunds and the kettle order. cancelled: the export.
		// failed: the address change, the provider outage, the second
		// restocking and the labels.
		if states["waiting"] != 3 || states["cancelled"] != 1 || states["failed"] != 4 || states["succeeded"] != shopRuns-8 || len(states) != 4 {
			t.Errorf("statuses = %v", states)
		}
		failed := list(getAny(t, c, "/v1/runs?chains=1&status=failed"), "runs")
		if kinds := tally(failed, "error_type"); len(failed) != 4 || kinds["max_steps"] != 1 || kinds["model_error"] != 2 {
			t.Errorf("status=failed = %v", kinds)
		}
		// The search honours chains and status as the list does.
		found := list(getAny(t, c, "/v1/runs?q=refund&chains=1&status=succeeded"), "runs")
		chained := 0
		for _, r := range found {
			if ofApp(r) {
				continue // an app's own run is resolved by no label
			}
			if at(r, "resumed_from") != nil || at(r, "status") != "succeeded" || at(r, "resolved_via") == nil {
				t.Errorf("search row %v: %v via %v", at(r, "id"), at(r, "status"), at(r, "resolved_via"))
			}
			if len(list(r, "chain", "runs")) > 1 {
				chained++
			}
		}
		if chained < 4 {
			t.Errorf("the search folded %d chains of %d rows, want the 4 decided refunds", chained, len(found))
		}
		if rows := list(getAny(t, c, "/v1/runs?sort=duration&chains=1&status=failed"), "runs"); len(rows) != 4 {
			t.Errorf("sort=duration&status=failed: %d rows", len(rows))
		}
		for _, r := range list(getAny(t, c, "/v1/runs?sort=tokens&chains=1&status=succeeded&limit=300"), "runs") {
			if at(r, "status") != "succeeded" {
				t.Errorf("a %v run under status=succeeded", at(r, "status"))
			}
		}
	})

	t.Run("statuses of the desk", func(t *testing.T) {
		// A weft session makes one run per model step, and each of them
		// ended: what waits, was denied or cut short is the turn.
		var runs []any
		for _, r := range chains {
			if ofDesk(r) {
				runs = append(runs, r)
				if n := num(r, "steps"); n != 1 || num(r, "turn") < 1 || at(r, "namespace") != deskNamespace {
					t.Errorf("run %v: %v steps, turn %v of %v/%v", at(r, "id"), n, at(r, "turn"), at(r, "namespace"), at(r, "session_id"))
				}
			}
		}
		if got := tally(runs, "status"); len(runs) != deskRuns || got["succeeded"] != deskRuns {
			t.Errorf("the desk's runs = %v, want %d succeeded", got, deskRuns)
		}
		// calls_returned: the turns' first steps that asked for a tool
		// (wrap, wrap again, summary, stock, ship, late, points, match),
		// the fork's last and the subagent's first.
		if got := tally(runs, "stopped_by"); got["calls_returned"] != 10 || got["final_answer"] != deskRuns-10 {
			t.Errorf("the desk's runs stopped by %v", got)
		}
	})

	t.Run("pages and totals", func(t *testing.T) {
		// A folded list fills its pages: walking it four rows at a time
		// gives the same rows in the same order, each once.
		full := getAny(t, c, "/v1/runs?chains=1&limit=300")
		if at(full, "total_exact") != true || at(full, "total") != float64(len(chains)) {
			t.Errorf("the whole list: total %v, exact %v, %d rows", at(full, "total"), at(full, "total_exact"), len(chains))
		}
		var walked []any
		for path := "/v1/runs?chains=1&limit=4"; ; {
			page := getAny(t, c, path)
			rows := list(page, "runs")
			for _, r := range rows {
				walked = append(walked, at(r, "id"))
			}
			if at(page, "next_before") == nil {
				break
			}
			if len(rows) != 4 || at(page, "total_exact") != false {
				t.Fatalf("a page of %d rows (total_exact %v), want 4 and an upper-bound total", len(rows), at(page, "total_exact"))
			}
			path = "/v1/runs?chains=1&limit=4&before=" + url.QueryEscape(str(page, "next_before")) + "&before_id=" + url.QueryEscape(str(page, "next_before_id"))
		}
		want := make([]any, len(chains))
		for i, r := range chains {
			want[i] = at(r, "id")
		}
		if !slices.Equal(walked, want) {
			t.Errorf("walking the list by 4: %d rows, want the %d of one read, in order", len(walked), len(want))
		}
		// "Failed in the last hour" has one answer: the search by
		// status and the stats agree, for every status.
		total := at(getAny(t, c, "/v1/stats?by=total&since=1h"), "total")
		since := url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
		for _, status := range []string{"succeeded", "failed", "cancelled", "waiting"} {
			n := 0
			for offset := 0.0; ; {
				page := getAny(t, c, "/v1/runs?chains=1&limit=5&status="+status+"&since="+since+"&offset="+strconv.Itoa(int(offset)))
				n += len(list(page, "runs"))
				if at(page, "next_offset") == nil {
					break
				}
				offset = num(page, "next_offset")
			}
			if float64(n) != num(total, status) {
				t.Errorf("%s in the last hour: the search lists %d, the stats count %v", status, n, at(total, status))
			}
		}
	})

	t.Run("an expired approval", func(t *testing.T) {
		// Nobody decided the payout: the node denied the call and
		// resumed the run, which went on to its answer. The run did
		// end succeeded; what happened to its approval is said beside.
		paid := find(chains, func(r any) bool { return at(r, "agent") == "payouts" })
		if at(paid, "status") != "succeeded" || at(paid, "approvals_outcome") != "expired" || at(paid, "chain", "approvals_expired") != 1.0 {
			t.Errorf("the payout run: %v, approvals %v", at(paid, "status"), at(paid, "approvals_outcome"))
		}
		if rows := list(getAny(t, c, "/v1/runs?chains=1&approvals=expired"), "runs"); len(rows) != 1 || at(rows[0], "id") != at(paid, "id") {
			t.Errorf("approvals=expired lists %d runs", len(rows))
		}
		if rows := list(getAny(t, c, "/v1/runs?chains=1&approvals=denied"), "runs"); len(rows) != 2 || tally(rows, "agent")["refunds"] != 2 {
			t.Errorf("approvals=denied lists %d runs", len(rows))
		}
		if rows := list(getAny(t, c, "/v1/runs?chains=1&approvals=pending"), "runs"); len(rows) != 3 || tally(rows, "status")["waiting"] != 3 {
			t.Errorf("approvals=pending lists %d runs", len(rows))
		}
		for agent, want := range map[string][2]float64{"payouts": {1, 0}, "refunds": {0, 4}} {
			total := at(getAny(t, c, "/v1/stats?by=total&since=1h&agent="+agent), "total")
			if num(total, "approvals_expired") != want[0] || num(total, "approvals_denied") != want[1] {
				t.Errorf("stats of %s: %v expired, %v denied, want %v", agent, at(total, "approvals_expired"), at(total, "approvals_denied"), want)
			}
		}
		if total := at(getAny(t, c, "/v1/stats?by=total&since=1h"), "total"); at(total, "approvals_expired") != 1.0 || at(total, "approvals_denied") != 5.0 {
			t.Errorf("stats: %v expired, %v denied, want 1 and 5 (four refunds' and a desk session's)", at(total, "approvals_expired"), at(total, "approvals_denied"))
		}
		if doc := getAny(t, c, "/v1/runs/"+str(paid, "id")); at(doc, "approvals_outcome") != "expired" {
			t.Errorf("the payout's document: approvals_outcome %v", at(doc, "approvals_outcome"))
		}
		// The events name the logical run: the account closure's second
		// approval was asked by the resume, and carries the first run.
		twice := find(chains, func(r any) bool { return len(list(r, "chain", "runs")) == 3 })
		var matched bool
		stream, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for _, e := range outbox(t, stream, c, "/v1/events?type=approval.requested,approval.decided") {
			if at(e, "data", "chain_run_id") == at(twice, "id") && at(e, "data", "run_id") != at(twice, "id") {
				matched = true
			}
		}
		if !matched {
			t.Error("no approval event of the chain's later run names the chain's first run")
		}
	})

	t.Run("approvals", func(t *testing.T) {
		inbox := getAny(t, c, "/v1/approvals")
		// 15: seven refunds decided (four of them denied), the account
		// closure, the store credit, the invoice, the payout that expired,
		// three refunds and the kettle order left pending, which come first.
		if at(inbox, "pending") != 4.0 || at(inbox, "total") != 15.0 || at(inbox, "approvals", 3, "status") != "pending" {
			t.Fatalf("approvals = %v", inbox)
		}
		pending := find(list(inbox, "approvals"), func(a any) bool { return at(a, "args", "reason") == "duplicate charge" })
		if num(pending, "agent_version", "number") != 2 || at(pending, "agent_version", "labels", 0) != "staging" {
			t.Errorf("the pending approval's version = %v", at(pending, "agent_version"))
		}
		states := map[any]int{}
		for _, a := range list(inbox, "approvals")[4:] {
			states[at(a, "status")]++
			if at(a, "actor", "kind") == nil || at(a, "resumed_by") == nil || at(a, "decided_at") == nil {
				t.Errorf("decided approval = %v", a)
			}
		}
		if states["approved"] != 6 || states["denied"] != 4 || states["expired"] != 1 {
			t.Errorf("decided approvals = %v", states)
		}
		expired := find(list(inbox, "approvals"), func(a any) bool { return at(a, "status") == "expired" })
		if at(expired, "agent") != "payouts" || at(expired, "actor", "kind") != "system" || at(expired, "outcome") != "deny" {
			t.Errorf("the expired approval = %v", expired)
		}
		path := "/v1/approvals/" + str(pending, "id")
		if err := c.post(ctx, path+"/decision", map[string]any{"decision": "approve", "args_sha256": "0000"}, nil); err == nil || !strings.Contains(err.Error(), "args_changed") {
			t.Errorf("a decision on other arguments: %v, want 409 args_changed", err)
		}
		if got := getAny(t, c, path); at(got, "status") != "pending" || at(got, "args", "order_id") != "1077" {
			t.Errorf("the pending approval = %v", got)
		}
		if w := list(getAny(t, c, "/v1/runs?status=waiting"), "runs"); len(w) != 3 || find(w, func(r any) bool { return at(r, "id") == at(pending, "run_id") }) == nil {
			t.Errorf("status=waiting = %v", w)
		}
	})

	t.Run("chains", func(t *testing.T) {
		// The account closure waited twice: three runs, two waits.
		twice := find(chains, func(r any) bool { return len(list(r, "chain", "runs")) == 3 })
		if twice == nil || len(list(twice, "chain", "waits")) != 2 || at(twice, "chain", "status") != "succeeded" ||
			at(twice, "chain", "waits", 0, "approvals", 0, "tool") != "issue_refund" || at(twice, "chain", "waits", 1, "approvals", 0, "tool") != "close_account" ||
			at(twice, "chain", "waits", 1, "decided_by", 0, "kind") != "key" || at(twice, "chain", "waits", 1, "to") == nil {
			t.Fatalf("the twice-parked chain = %v", at(twice, "chain"))
		}
		spans := getAny(t, c, "/v1/runs/"+str(twice, "id")+"/spans?tree=1&chain=1")
		runsSeen := map[any]bool{}
		for _, s := range list(spans, "spans") {
			runsSeen[at(s, "run_id")] = true
		}
		if len(list(spans, "chain")) != 3 || len(list(spans, "waits")) != 2 || len(runsSeen) != 3 {
			t.Errorf("chain spans: chain %v, %d waits, spans of %d runs", at(spans, "chain"), len(list(spans, "waits")), len(runsSeen))
		}
		detail := getAny(t, c, "/v1/runs/"+str(twice, "id"))
		if at(detail, "decided", "actor_kind") != "key" || len(list(detail, "approvals")) != 1 || at(detail, "chain", "status") != "succeeded" ||
			num(detail, "chain", "usage", "input_tokens") <= num(detail, "usage", "input_tokens") {
			t.Errorf("run detail: decided %v, approvals %v, chain usage %v", at(detail, "decided"), at(detail, "approvals"), at(detail, "chain", "usage"))
		}
		// The expired payout is a chain too: decided by the system.
		paid := find(chains, func(r any) bool { return at(r, "agent") == "payouts" })
		if at(paid, "chain", "waits", 0, "decided_by", 0, "kind") != "system" || at(paid, "chain", "waits", 0, "approvals", 0, "status") != "expired" ||
			at(paid, "status") != "succeeded" {
			t.Errorf("the payout's chain = %v", at(paid, "chain"))
		}
	})

	t.Run("queued", func(t *testing.T) {
		// reports takes one run at a time: of its two, admitted
		// together, one waited in the queue until the other was done —
		// the order, not a time (a loaded machine stretches every wait).
		type status struct {
			ID         string    `json:"id"`
			CreatedAt  time.Time `json:"created_at"`
			StartedAt  time.Time `json:"started_at"`
			FinishedAt time.Time `json:"finished_at"`
		}
		var runs []status
		for _, r := range byAgent(chains, "reports") {
			var st status
			if err := c.get(ctx, "/v1/runs/"+str(r, "id")+"/status", &st); err != nil {
				t.Fatal(err)
			}
			runs = append(runs, st)
		}
		slices.SortFunc(runs, func(a, b status) int { return a.StartedAt.Compare(b.StartedAt) })
		if len(runs) != 2 || runs[0].FinishedAt.IsZero() || runs[1].StartedAt.Before(runs[0].FinishedAt) ||
			!runs[1].CreatedAt.Before(runs[0].FinishedAt) {
			t.Errorf("the reports runs = %+v, want the second admitted before the first ended and started after it", runs)
		}
	})

	t.Run("a run with everything", func(t *testing.T) {
		gift := find(chains, func(r any) bool { return at(r, "agent") == "concierge" })
		if gift == nil || at(gift, "public_id") != "pub_gift_4471" || at(gift, "meta", "weft.page_url") != "https://shop.example/gifts/coffee" ||
			num(gift, "attempts_retried") < 1 || num(gift, "fallbacks") != 2 || num(gift, "repaired") != 1 || num(gift, "truncated") != 1 ||
			at(gift, "stopped_by") != "output_submitted" || at(gift, "status") != "succeeded" {
			t.Fatalf("the concierge run = %v", gift)
		}
		id := str(gift, "id")
		if doc := getAny(t, c, "/v1/runs/"+id); num(doc, "log_warn") < 1 || num(doc, "log_error") < 1 {
			t.Errorf("log counts: warn %v, error %v", at(doc, "log_warn"), at(doc, "log_error"))
		}
		// The first model call was retried; the last one went to another
		// model at once; the reply carries reasoning.
		step := getAny(t, c, "/v1/runs/"+id+"/steps/0")
		if len(list(step, "attempts")) != 2 || at(step, "tool_calls", 0, "name") != "inventory_search" || at(step, "tool_calls", 0, "args", "query") != "pour-over" {
			t.Errorf("step 0: %d attempts, tool call %v", len(list(step, "attempts")), at(step, "tool_calls", 0))
		}
		last := getAny(t, c, "/v1/runs/"+id+"/steps/2")
		if at(last, "model", "requested") != "gpt-4o-mini" || at(last, "model", "answered") != "gpt-4o" {
			t.Errorf("step 2's model = %v", at(last, "model"))
		}
		var transcript, tools json.RawMessage
		if err := c.get(ctx, "/v1/runs/"+id+"/transcript", &transcript); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"type":"reasoning"`, `"name":"submit_output"`, `"sku":"DRP-02"`} {
			if !strings.Contains(string(transcript), want) {
				t.Errorf("the transcript lacks %s", want)
			}
		}
		// The MCP tool says where it comes from; the reviews result was
		// cut at the tool's cap.
		if err := c.get(ctx, "/v1/runs/"+id+"/tools", &tools); err != nil || !strings.Contains(string(tools), `"inventory_search"`) || !strings.Contains(string(tools), `mcp`) {
			t.Errorf("the tool catalog does not show the MCP tool: %v %.300s", err, tools)
		}
		if res := at(getAny(t, c, "/v1/runs/"+id+"/steps/1"), "tool_calls", 0, "result"); at(res, "truncated") != true {
			t.Errorf("the reviews result = %v, want truncated", res)
		}
	})

	t.Run("children", func(t *testing.T) {
		// A failed child under a succeeded parent.
		parent := find(chains, func(r any) bool { return num(r, "children_failed") == 1 })
		if parent == nil || at(parent, "status") != "succeeded" || at(parent, "agent") != "support" {
			t.Fatalf("no succeeded run with a failed child: %v", parent)
		}
		child := find(all, func(r any) bool { return at(r, "parent_run_id") == at(parent, "id") })
		if at(child, "agent") != "billing" || at(child, "status") != "failed" || at(child, "cost_known") != false {
			t.Errorf("the failed child = %v", child)
		}
		if ok := find(all, func(r any) bool { return at(r, "agent") == "billing" && at(r, "status") == "succeeded" }); ok == nil {
			t.Error("no succeeded billing child")
		}
	})

	t.Run("stock traces", func(t *testing.T) {
		derived := find(all, func(r any) bool { return at(r, "derived") == true })
		if at(derived, "agent") != "recommender" || !strings.HasPrefix(str(derived, "id"), "otel-") || num(derived, "usage", "input_tokens") != 1960 {
			t.Errorf("the derived run = %v", derived)
		}
		notRun := getAny(t, c, "/v1/traces?not_run=1")
		if at(notRun, "total") != 1.0 || at(notRun, "traces", 0, "service") != "review-digest-job" {
			t.Errorf("traces?not_run=1 = %v", notRun)
		}
		web := find(list(getAny(t, c, "/v1/traces?service=checkout-web"), "traces"), func(any) bool { return true })
		if num(web, "span_count") != 3 || len(list(web, "run_ids")) != 0 {
			t.Errorf("the web trace = %v", web)
		}
	})

	t.Run("inventory", func(t *testing.T) {
		agents := getAny(t, c, "/v1/agents?include=summary")
		// Eight registered; the desk's three, the back office's four, the
		// subagents of support and warehouse and recommender only seen in
		// runs.
		if at(agents, "totals", "agents") != 8.0 || len(list(agents, "totals", "placements")) != 1 || len(list(agents, "agents")) != 18 {
			t.Errorf("agents summary totals = %v (%d rows)", at(agents, "totals"), len(list(agents, "agents")))
		}
		for _, a := range list(agents, "agents") {
			switch at(a, "name") {
			case "billing", "desk", "price-checker", "loyalty", "recommender":
				if at(a, "registered") != false {
					t.Errorf("%v = %v", at(a, "name"), a)
				}
			case "support":
				if at(a, "registered") != true || at(a, "summary", "subagents") != 1.0 || at(a, "summary", "placement") != "local" ||
					at(a, "summary", "model", "name") != "gpt-4o-mini" || num(a, "summary", "stats", "runs") < 8 ||
					at(a, "label_versions", "prod", "number") != 1.0 || at(a, "label_versions", "staging", "number") != 2.0 ||
					at(a, "summary", "stats", "failed") != 2.0 || at(a, "summary", "stats", "cancelled") != 1.0 {
					t.Errorf("support = %v", a)
				}
			}
		}
		agent := getAny(t, c, "/v1/agents/refunds")
		if at(agent, "placement") != "local" || at(agent, "version_list", 0, "changes", "tools_added", 0) != "give_store_credit" ||
			at(agent, "by_label", "prod", "number") != 1.0 || at(agent, "newest", "manifest", "tools", 1, "needs_approval") != true ||
			at(agent, "version_list", 0, "manifest_drift", "drift") != false {
			t.Errorf("agent refunds = %v", agent)
		}
		if d := getAny(t, c, "/v1/agents/support/versions/1/diff/2"); at(d, "tools_added", 0) != "handoff_to_human" || at(d, "instructions_changed") != false {
			t.Errorf("support 1 → 2 = %v", d)
		}
		tools := list(getAny(t, c, "/v1/tools"), "tools")
		tool := func(name string) any { return find(tools, func(x any) bool { return at(x, "name") == name }) }
		if tl := tool("lookup_order"); len(list(tl, "agents")) != 2 || num(tl, "stats", "calls") < 5 || at(tl, "stats", "duration_ms") == nil {
			t.Errorf("lookup_order = %v", tl)
		}
		// A call that parks is not a call that ran: issue_refund ran
		// three times (the approved ones), though it was asked for five.
		if tl := tool("issue_refund"); at(tl, "needs_approval") != true || at(tl, "agents", 0, "agent") != "refunds" || at(tl, "stats", "calls") != 3.0 {
			t.Errorf("issue_refund = %v", tl)
		}
		if tl := tool("send_payout"); at(tl, "stats") != nil {
			t.Errorf("send_payout never ran, its stats = %v", at(tl, "stats"))
		}
		if tl := tool("update_address"); at(tl, "stats", "failure_rate") != 1.0 {
			t.Errorf("update_address = %v", tl)
		}
		if tl := tool("inventory_search"); at(tl, "agents", 0, "agent") != "concierge" {
			t.Errorf("inventory_search = %v", tl)
		}
		off := getAny(t, c, "/v1/meta")
		if at(off, "capabilities_off") == nil || len(list(off, "capabilities_off")) != 0 || at(off, "capabilities", 0) != "ingest" {
			t.Errorf("meta capabilities = %v off %v", at(off, "capabilities"), at(off, "capabilities_off"))
		}
	})

	t.Run("stats", func(t *testing.T) {
		total := getAny(t, c, "/v1/stats?by=total&since=1h&buckets=12")
		if len(list(total, "series")) != 12 || len(list(total, "bucket_starts")) != 12 || at(total, "bucket_ms") != 300000.0 {
			t.Fatalf("total series = %v", total)
		}
		// The provider outage has no usage: the cost is what is known of it.
		tot := at(total, "total")
		if at(tot, "failed") != 4.0 || at(tot, "runs") != float64(len(chains)) ||
			at(tot, "cost_usd") != nil || num(tot, "cost_partial", "usd") <= 0 || at(tot, "duration_ms", "p95") == nil || num(tot, "failure_rate") >= 0.5 {
			t.Errorf("total = %v (rows with chains: %d)", tot, len(chains))
		}
		if at(total, "series", 11, "runs") != at(tot, "runs") {
			t.Errorf("the last bucket = %v", at(total, "series", 11))
		}
		for _, g := range list(getAny(t, c, "/v1/stats?by=agent&since=1h"), "groups") {
			if at(g, "key") == "billing" {
				t.Error("by=agent counts a subagent's child run by default")
			}
			if at(g, "key") == "support" && (at(g, "outcomes", "cancelled") != 1.0 || at(g, "outcomes", "failed") != 2.0 || len(list(g, "outcome_series")) != 24) {
				t.Errorf("support's outcomes = %v", at(g, "outcomes"))
			}
		}
	})

	t.Run("stats with the desk", func(t *testing.T) {
		// Every run of the apps' sessions counts, and none as failed,
		// cancelled or waiting: those are words for its turns.
		total := at(getAny(t, c, "/v1/stats?by=total&since=1h"), "total")
		if at(total, "runs") != float64(deskRuns+officeRuns+shopRuns) || at(total, "succeeded") != float64(deskRuns+officeRuns+shopRuns-8) ||
			at(total, "cancelled") != 1.0 || at(total, "waiting") != 3.0 || at(total, "interrupted") != 0.0 {
			t.Errorf("total = %v", total)
		}
		groups := list(getAny(t, c, "/v1/stats?by=agent&since=1h"), "groups")
		for agent, runs := range map[string]float64{"desk": deskRuns - 2, "price-checker": 2} {
			g := find(groups, func(g any) bool { return at(g, "key") == agent })
			if at(g, "outcomes", "runs") != runs || at(g, "outcomes", "succeeded") != runs {
				t.Errorf("%s's outcomes = %v, want %v runs, all succeeded", agent, at(g, "outcomes"), runs)
			}
		}
	})

	t.Run("sessions", func(t *testing.T) {
		sessions := list(getAny(t, c, "/v1/sessions"), "sessions")
		// turns are logical: a resume continues its turn.
		turns := map[string][]float64{}
		for _, s := range sessions {
			turns[str(s, "agent")] = append(turns[str(s, "agent")], num(s, "turns"))
			slices.Sort(turns[str(s, "agent")])
		}
		if !slices.Equal(turns["support"], []float64{2, 3}) || !slices.Equal(turns["refunds"], []float64{1, 1, 2, 2}) {
			t.Errorf("session turns = %v", turns)
		}
		// A ledger session: a park and its resume are one turn.
		ref := find(sessions, refundTalk)
		if at(ref, "status") != "succeeded" || at(ref, "namespace") != nil || at(ref, "delegated_usage") != nil || num(ref, "cost_usd") <= 0 {
			t.Errorf("the refunds session = %v", ref)
		}
		path := "/v1/sessions/" + str(ref, "session_id")
		conv := getAny(t, c, path+"/conversation")
		first := at(conv, "turns", 0)
		if at(conv, "total_turns") != 2.0 || at(conv, "status") != "succeeded" || at(first, "turn") != 1.0 || at(first, "status") != "succeeded" ||
			at(first, "steps") != 4.0 || at(first, "tool_calls") != 3.0 || at(first, "approvals_outcome") != "approved" ||
			!strings.HasPrefix(str(first, "reply"), "Done: $64.00") || at(first, "input") != "Refund order #1042, the kettle arrived cracked." ||
			at(conv, "turns", 1, "turn") != 2.0 || at(conv, "turns", 1, "reply") != "You're welcome." || len(list(conv, "turns", 1, "waits")) != 0 {
			t.Errorf("the refund conversation = %v", conv)
		}
		parked, resumed := str(first, "first_run_id"), str(first, "last_run_id")
		if at(first, "run_count") != 2.0 || at(getAny(t, c, "/v1/runs/"+parked), "stopped_by") != "parked" ||
			at(getAny(t, c, "/v1/runs/"+resumed), "resumed_from") != parked {
			t.Errorf("the waiting turn's runs = %v of %v", []string{parked, resumed}, at(first, "run_count"))
		}
		// Its wait: which call, at which step, and who let it go on.
		wait := at(first, "waits", 0)
		if len(list(first, "waits")) != 1 || at(wait, "state") != "approved" || at(wait, "tool") != "issue_refund" || at(wait, "step") != 1.0 ||
			at(wait, "run_id") != parked || at(wait, "args", "order_id") != "1042" || at(wait, "answer") != nil ||
			len(list(wait, "decisions")) != 1 || at(wait, "decisions", 0, "outcome") != "approve" || at(wait, "decisions", 0, "via") != "key" {
			t.Errorf("the refund's wait = %v", wait)
		}
		if a := getAny(t, c, "/v1/approvals/"+str(wait, "approval_id")); at(a, "status") != "approved" || at(a, "run_id") != at(wait, "run_id") {
			t.Errorf("the wait's approval = %v", a)
		}
		// The parked run took two steps; its resume goes on with the third.
		lines := getAny(t, c, path+"/turns/"+str(first, "key")+"/steps")
		if steps := list(lines, "steps"); len(steps) != 4 || at(steps, 1, "run_id") != parked || at(steps, 2, "run_id") != resumed {
			t.Errorf("the waiting turn's steps = %v", steps)
		}
	})

	t.Run("sessions of the desk", func(t *testing.T) {
		rows := func(query string) []any { return list(getAny(t, c, "/v1/sessions?"+query), "sessions") }
		has := func(rows []any, s any) bool {
			return find(rows, func(r any) bool { return at(r, "session_id") == at(s, "session_id") }) != nil
		}
		// The desk, its fork and its subagent's session, by namespace.
		mine := rows("namespace=" + deskNamespace)
		if len(mine) != 3 || len(rows("namespace=")) != 12 || len(rows("")) != 19 {
			t.Errorf("sessions: %d of the desk's namespace, %d of none, %d in all", len(mine), len(rows("namespace=")), len(rows("")))
		}
		desk := find(mine, func(s any) bool { return at(s, "agent") == "desk" && num(s, "turns") == 12 })
		fork := find(mine, func(s any) bool { return at(s, "agent") == "desk" && num(s, "turns") == 2 })
		subagent := find(mine, func(s any) bool { return at(s, "agent") == "price-checker" })
		if desk == nil || fork == nil || subagent == nil {
			t.Fatalf("the desk's sessions = %v", mine)
		}
		// A session is named by its namespace and its id.
		id := str(desk, "session_id")
		if err := c.get(ctx, "/v1/sessions/"+id, nil); err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("the desk's session read outside its namespace: %v, want 404", err)
		}
		// Its own spending, apart from its subagent's and its summary's.
		doc := getAny(t, c, "/v1/sessions/"+id+"?namespace="+deskNamespace)
		if at(doc, "runs") != 18.0 || at(doc, "status") != "succeeded" || at(doc, "waiting") != nil || at(doc, "ended_turns") != 2.0 ||
			num(doc, "usage", "input_tokens") != 9410 || num(doc, "usage", "output_tokens") != 514 ||
			num(doc, "delegated_usage", "input_tokens") != 370 || num(doc, "delegated_usage", "output_tokens") != 46 ||
			num(doc, "delegated_sessions_usage", "input_tokens") != 370 || num(doc, "summarizer_usage", "input_tokens") != 1840 {
			t.Errorf("the desk's session = %v", doc)
		}
		outcomes := []any{"succeeded", "succeeded", "succeeded", "succeeded", "succeeded", "ended", "succeeded", "ended", "succeeded", "succeeded", "succeeded", "succeeded"}
		if !slices.Equal(list(doc, "outcomes"), outcomes) {
			t.Errorf("the desk's outcomes = %v, want %v", at(doc, "outcomes"), outcomes)
		}
		// The subagent's session says whose call began it.
		d := list(getAny(t, c, "/v1/sessions/"+id+"/family?namespace="+deskNamespace), "nodes")
		if i := slices.IndexFunc(d, func(n any) bool { return at(n, "session_id") == at(subagent, "session_id") }); i < 0 || at(d, i, "from", "session_id") != id ||
			at(subagent, "parent_session") != id || at(subagent, "parent_turn") != 12.0 || at(subagent, "turns") != 1.0 || at(subagent, "runs") != 2.0 ||
			num(subagent, "usage", "input_tokens") != 370 {
			t.Errorf("the subagent's session = %v, the family %v", subagent, d)
		}
		if at(fork, "status") != "waiting" || at(fork, "waiting", "count") != 1.0 || at(fork, "waiting", "oldest") == nil || at(fork, "waiting", "expires") == nil {
			t.Errorf("the fork's session = %v", fork)
		}
		// Search by public id and by id prefix, and the filters.
		for _, q := range []string{str(desk, "public_id"), id[:14]} {
			if !has(rows("q="+url.QueryEscape(q)), desk) {
				t.Errorf("sessions?q=%s does not find the desk session", q)
			}
		}
		for query, want := range map[string]any{"status=waiting": fork, "awaiting=1": fork, "lineage=fork": fork, "lineage=child": subagent, "compacted=1": desk} {
			if got := rows("namespace=" + deskNamespace + "&" + query); len(got) != 1 || !has(got, want) {
				t.Errorf("sessions?%s = %v", query, got)
			}
		}
		// The desk's cut turns ended, by a later message: nobody cancelled
		// them, and they did not fail.
		if a, b := rows("cancelled=1"), rows("failed=1&namespace="+deskNamespace); len(a) != 0 || len(b) != 0 {
			t.Errorf("%d sessions with a cancelled turn, %d with a failed one, want none", len(a), len(b))
		}
	})

	t.Run("a thread session", func(t *testing.T) {
		sessions := list(getAny(t, c, "/v1/sessions?agent=desk"), "sessions")
		desk := find(sessions, func(s any) bool { return num(s, "turns") == 12 })
		fork := find(sessions, func(s any) bool { return num(s, "turns") == 2 })
		if desk == nil || fork == nil || !strings.HasPrefix(str(fork, "forked_from_session"), str(desk, "session_id")+"#") || !strings.HasPrefix(str(desk, "public_id"), "pub_desk_") ||
			at(desk, "title") == at(fork, "title") {
			t.Fatalf("desk sessions = %v", sessions)
		}
		read := func(s any, sub, query string) map[string]any {
			return getAny(t, c, "/v1/sessions/"+str(s, "session_id")+sub+"?namespace="+deskNamespace+query)
		}
		conv := read(desk, "/conversation", "&tail=1&limit=4")
		if at(conv, "total_turns") != 12.0 || at(conv, "offset") != 8.0 || len(list(conv, "turns")) != 4 || at(conv, "next_offset") != nil ||
			at(conv, "public_id") != at(desk, "public_id") || at(conv, "namespace") != deskNamespace || at(conv, "status") != "succeeded" {
			t.Fatalf("the newest page = offset %v, %d turns of %v", at(conv, "offset"), len(list(conv, "turns")), at(conv, "total_turns"))
		}
		conv = read(desk, "/conversation", "&limit=50")
		turns := list(conv, "turns")
		marks := map[string]any{}
		for _, turn := range turns {
			for _, m := range list(turn, "marks") {
				key := str(m, "kind")
				if p := str(m, "fields", "policy"); p != "" {
					key += ":" + p
				}
				if _, seen := marks[key]; !seen {
					marks[key] = m
				}
			}
		}
		for _, kind := range []string{"approval.request", "approval.decision", "grant.mint", "grant.use", "receipt", "compaction",
			"interrupt:interrupt", "interrupt:rollback", "rewind", "subagent.call", "subagent.result", "fork"} {
			if marks[kind] == nil {
				t.Errorf("no %s mark in the conversation: %v", kind, slices.Sorted(maps.Keys(marks)))
			}
		}
		if m := marks["approval.decision"]; at(m, "content", "who") != "op_maria" || at(m, "fields", "outcome") != "approve" {
			t.Errorf("the approval decision mark = %v", m)
		}
		if m := marks["compaction"]; num(m, "fields", "tokens_before") <= num(m, "fields", "tokens_after") || num(m, "fields", "tokens_after") <= 0 {
			t.Errorf("the compaction mark = %v", at(m, "fields"))
		}
		// Every number has its turn: a resumed turn and a steered message
		// take none of their own.
		if len(list(conv, "skipped_turns")) != 0 {
			t.Errorf("skipped turns = %v", at(conv, "skipped_turns"))
		}
		for i, turn := range turns {
			if at(turn, "turn") != float64(i+1) || at(turn, "key") == nil {
				t.Errorf("turn %d is numbered %v (key %v)", i+1, at(turn, "turn"), at(turn, "key"))
			}
		}
		byInput := func(text string) any { return find(turns, func(x any) bool { return at(x, "input") == text }) }
		// The approved turn is one turn of two steps, each its run, with
		// the call it waited on and the person who let it go on.
		wrap := byInput(deskWrap)
		if at(wrap, "run_count") != 2.0 || at(wrap, "steps") != 2.0 || at(wrap, "status") != "succeeded" || !strings.HasPrefix(str(wrap, "reply"), "Gift wrap is added") {
			t.Errorf("the approved turn = %v", wrap)
		}
		if w := at(wrap, "waits", 0); len(list(wrap, "waits")) != 1 || at(w, "state") != "approved" || at(w, "tool") != "add_gift_wrap" || at(w, "step") != 0.0 ||
			at(w, "args", "order_id") != "1042" || at(w, "answer") != nil || at(w, "decisions", 0, "who") != "op_maria" || at(w, "decisions", 0, "via") != "user" {
			t.Errorf("the approved call = %v", w)
		}
		// The next one did not wait: the standing grant let it run.
		if w := at(byInput(deskWrapAgain), "waits", 0); at(w, "state") != "approved" || at(w, "decisions", 0, "via") != "grant" || at(w, "requested_at") != nil {
			t.Errorf("the granted call = %v", w)
		}
		// The steered message is answered in the turn it was sent into.
		if x := byInput(deskSummary); !strings.HasPrefix(str(x, "reply"), "This month:") || byInput(deskSteer) != nil {
			t.Errorf("the steered turn's reply = %v", at(x, "reply"))
		}
		// The turns cut short say by which turn, and how.
		for _, cut := range [][3]string{{deskStock, deskNevermind, "interrupt"}, {deskShip, deskKeep, "rollback"}} {
			x, by := byInput(cut[0]), byInput(cut[1])
			if at(x, "status") != "ended" || at(x, "reply") != nil || by == nil || at(x, "ended_by", "key") != at(by, "key") ||
				at(x, "ended_by", "turn") != at(by, "turn") || at(x, "ended_by", "policy") != cut[2] {
				t.Errorf("the turn cut short by an %s = %v", cut[2], x)
			}
		}
		// Two calls answered differently: the edit closes the refund and
		// opens it again with the new amount, which goes through.
		late := byInput(deskLate)
		states := tally(list(late, "waits"), "tool")
		edited := find(list(late, "waits"), func(w any) bool { return at(w, "state") == "edited" })
		again := find(list(late, "waits"), func(w any) bool { return at(w, "revision_of") != nil })
		denied := find(list(late, "waits"), func(w any) bool { return at(w, "state") == "denied" })
		if states["refund_shipping"] != 2 || states["cancel_order"] != 1 || at(again, "revision_of") != at(edited, "wait_id") || at(again, "state") != "approved" ||
			at(denied, "tool") != "cancel_order" || at(denied, "decisions", 0, "reason") != "the order is already packed" || at(late, "denied") != 1.0 {
			t.Errorf("the turn with two waits = %v", at(late, "waits"))
		}
		// The subagent's run is in its turn, under the call that made it,
		// and in the turn's usage; the subagent is a session beside it.
		points, match := byInput(deskPoints), byInput(deskMatch)
		if doc := read(desk, "/turns/"+str(points, "key"), ""); len(list(doc, "nested")) != 1 || at(doc, "nested", 0, "agent") != "loyalty" || at(doc, "nested", 0, "parent_step") != 0.0 {
			t.Errorf("the subagent's turn: nested %v", at(doc, "nested"))
		}
		if num(points, "usage", "input_tokens") != 540+600+120+170 || at(points, "delegated_sessions") != nil {
			t.Errorf("the subagent's turn = %v", points)
		}
		if num(match, "usage", "input_tokens") != 620+700 || num(match, "delegated_usage", "input_tokens") != 140+230 || at(match, "delegated_sessions") != 1.0 {
			t.Errorf("the subagent's turn = %v", match)
		}
		// The fork begins after the turn it was forked at, and waits on a
		// call that only the app can answer.
		got := read(fork, "/conversation", "")
		if at(got, "status") != "waiting" || at(got, "skipped_turns", 0, "reason") != "forked" || at(got, "skipped_turns", 0, "session_id") != at(desk, "session_id") ||
			!strings.HasPrefix(str(got, "turns", 0, "reply"), "Returns are free") {
			t.Errorf("the fork's conversation = %v", got)
		}
		if x := at(got, "turns", 1); at(x, "status") != "waiting" || at(x, "reply") != nil || at(x, "waiting", "count") != 1.0 || at(x, "waits", 0, "state") != "waiting" ||
			at(x, "waits", 0, "tool") != "start_return" || at(x, "waits", 0, "answer", "here") != false || str(x, "waits", 0, "answer", "reason") == "" {
			t.Errorf("the fork's waiting turn = %v", x)
		}
	})

	t.Run("logs", func(t *testing.T) {
		failed := find(chains, func(r any) bool { return at(r, "error_type") == "max_steps" })
		logs := getAny(t, c, "/v1/runs/"+str(failed, "id")+"/logs?severity=error")
		if num(failed, "tool_errors") != 4 || at(logs, "logs", 0, "body") != "address service unavailable" {
			t.Errorf("the failed run: %v tool errors, logs %v", at(failed, "tool_errors"), at(logs, "logs"))
		}
	})

	t.Run("logs of a logical run", func(t *testing.T) {
		twice := find(chains, func(r any) bool { return len(list(r, "chain", "runs")) == 3 })
		id := str(twice, "id")
		// One paged read over the chain's three runs, each line with
		// its run.
		seen := map[any]bool{}
		lines := 0
		for path := "/v1/runs/" + id + "/logs?chain=1&limit=4"; ; {
			page := getAny(t, c, path)
			for _, l := range list(page, "logs") {
				seen[at(l, "run_id")] = true
				lines++
			}
			if len(list(page, "runs")) != 3 {
				t.Fatalf("chain logs read %v runs", at(page, "runs"))
			}
			if at(page, "next_cursor") == nil {
				break
			}
			path = "/v1/runs/" + id + "/logs?chain=1&limit=4&cursor=" + url.QueryEscape(str(page, "next_cursor"))
		}
		if len(seen) != 3 || lines < 12 {
			t.Errorf("chain logs: %d lines of %d runs", lines, len(seen))
		}
		found := list(getAny(t, c, "/v1/runs/"+id+"/logs?chain=1&q=CUS_8841"), "logs")
		if len(found) != 1 || at(found[0], "body") != "account closed" || at(found[0], "run_id") == id {
			t.Errorf("q=CUS_8841 (an attribute value, another case) = %v", found)
		}
		// tree=1: a subagent's lines under its parent's run.
		parent := find(chains, func(r any) bool {
			return at(r, "agent") == "support" && num(r, "children_count") == 1 && at(r, "children_failed") == nil
		})
		tree := list(getAny(t, c, "/v1/runs/"+str(parent, "id")+"/logs?tree=1&q=charges+listed"), "logs")
		if len(tree) != 1 || !strings.HasPrefix(str(tree[0], "run_id"), str(parent, "id")+"/") {
			t.Errorf("tree logs q=charges listed = %v", tree)
		}
		if doc := getAny(t, c, "/v1/runs/"+str(parent, "id")); at(doc, "children_total") != 1.0 || len(list(doc, "children")) != 1 {
			t.Errorf("children_total = %v", at(doc, "children_total"))
		}
	})

	t.Run("a new turn of a session", func(t *testing.T) {
		// POST /v1/runs with session_id continues the session: the
		// ledger numbers the turn, and the conversation so far is put
		// before the new message.
		ses := find(list(getAny(t, c, "/v1/sessions?agent=support"), "sessions"), func(s any) bool { return num(s, "turns") == 2 })
		var run map[string]any
		if err := c.post(ctx, "/v1/runs", map[string]any{"agent": "support", "session_id": str(ses, "session_id"), "input": map[string]any{"prompt": shop.AskReturn}}, &run); err != nil {
			t.Fatal(err)
		}
		if at(run, "metadata", "weft.turn") != "3" || len(list(run, "input", "messages")) != 5 {
			t.Fatalf("the admitted turn: metadata %v, %d input messages", at(run, "metadata"), len(list(run, "input", "messages")))
		}
		if _, err := c.wait(ctx, str(run, "id"), "succeeded", "failed"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			conv := getAny(t, c, "/v1/sessions/"+str(ses, "session_id")+"/conversation")
			if third := at(conv, "turns", 2); at(third, "input") == shop.AskReturn && strings.HasPrefix(str(third, "reply"), "Yes. Order #1042") && at(third, "turn") == 3.0 && at(third, "status") == "succeeded" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the continued conversation = %v", at(conv, "turns"))
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	t.Run("sign-in links and the event tail", func(t *testing.T) {
		var link struct {
			Link string `json:"link"`
		}
		if err := c.post(ctx, "/v1/auth/links", map[string]string{"origin": "http://localhost:3000"}, &link); err != nil || !strings.HasPrefix(link.Link, "http://localhost:3000/#signin=") {
			t.Errorf("a fresh sign-in link: %q %v", link.Link, err)
		}
		// The audit trail has the link; a run's delete goes there too.
	})

	t.Run("delete", func(t *testing.T) {
		// A waiting run is refused; a finished chain goes whole.
		waiting := find(chains, func(r any) bool { return at(r, "status") == "waiting" })
		if err := c.do(ctx, "DELETE", "/v1/runs/"+str(waiting, "id"), nil, nil); err == nil || !strings.Contains(err.Error(), "run_active") {
			t.Errorf("deleting a waiting run: %v, want 409 run_active", err)
		}
		twice := find(chains, func(r any) bool { return len(list(r, "chain", "runs")) == 3 })
		var del map[string]any
		if err := c.do(ctx, "DELETE", "/v1/runs/"+str(twice, "chain", "runs", 2, "id"), nil, &del); err != nil ||
			len(list(del, "run_ids")) != 3 || at(del, "ledger_runs") != 3.0 || at(del, "approvals") != 2.0 {
			t.Fatalf("deleting the chain by its last run: %v %v", del, err)
		}
		for _, r := range list(getAny(t, c, "/v1/runs?parent=*&chains=0&limit=300"), "runs") {
			if slices.Contains(list(del, "run_ids"), at(r, "id")) {
				t.Errorf("run %v is still listed after the delete", at(r, "id"))
			}
		}
		if at(getAny(t, c, "/v1/approvals"), "total") != 13.0 {
			t.Error("the deleted chain's approvals are still listed")
		}
		// A session with its runs.
		ref := find(list(getAny(t, c, "/v1/sessions?agent=refunds"), "sessions"), refundTalk)
		if err := c.do(ctx, "DELETE", "/v1/sessions/"+str(ref, "session_id"), nil, &del); err != nil || at(del, "ledger_runs") != 3.0 || at(del, "approvals") != 1.0 {
			t.Errorf("deleting the refunds session: %v %v", del, err)
		}
		if at(getAny(t, c, "/v1/approvals"), "total") != 12.0 {
			t.Error("the deleted session's approval is still listed")
		}
	})
}
