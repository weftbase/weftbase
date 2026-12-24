package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"
	v1 "github.com/weftbase/weftbase/api/http/v1"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/observe/local"
)

// TestSessionTimelineFromARealRun: acme-support's
// session, a support desk that asks for approvals, driven through
// a real thread session and a Local pipeline into SQLite, read back
// through GET /v1/sessions/{id}/timeline: the three turns in order, the
// marks in order under the turns they concern (each request, its decision
// and the approve-always grant under the turn that waited, the label under
// the last turn), on their lanes; then every
// field the session-timeline and session-entries goldens pin exists in
// the real answers with the same JSON type (TestGoldensMatchARealRun's
// rule), and the tag filter finds the session by its
// thread.Metadata tag.
func TestSessionTimelineFromARealRun(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	p, err := exporter.Start(ctx, local.Local(filepath.Join(dir, "weft.db")), otel.NoGlobal())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(ctx) })
	srv := v1.New(v1.DB(local.DBOf(p)))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	type in struct {
		OrderID string `json:"order_id"`
	}
	refund := core.Tool("issue_refund", "Refund an order.", func(_ context.Context, a in) (string, error) {
		return "refunded " + a.OrderID, nil
	}, core.RequireApproval())
	email := core.Tool("send_email", "Email the customer.", func(_ context.Context, a in) (string, error) {
		return "emailed about " + a.OrderID, nil
	}, core.RequireApproval(), core.AllowAlways())
	agt := core.New(wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "issue_refund", ID: "r1", Args: `{"order_id":"A-1002"}`}),
		wefttest.Say("I need a photo of the damage first."),
		wefttest.ToolCalls(wefttest.Call{Name: "issue_refund", ID: "r2", Args: `{"order_id":"A-1002"}`}),
		wefttest.Say("Refund issued."),
		wefttest.ToolCalls(wefttest.Call{Name: "send_email", ID: "e1", Args: `{"order_id":"A-1002"}`}),
		wefttest.Say("Email sent."),
	), core.Name("acme-support"), core.Instructions("You are a support agent."),
		core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider()), refund, email)
	def := obsdbtest.Define(t, "acme-support", agt)
	th := obsdbtest.NewThreads(t, []*thread.Definition{def})
	const sid = "s_acme"
	s := th.Start("", sid, def, thread.PublicID("pub_acme"), thread.Metadata(map[string]string{"arena.batch": "b_u122"}))
	who := thread.Actor("agent-7")
	th.Ask(s, "Order A-1002 arrived with the dripper cracked — refund it in full, please.")
	th.Must(th.Decide(s, "r1").Deny(ctx, "need a photo of the damage", who))
	th.Idle()
	th.Ask(s, "Here is the photo of the cracked dripper.")
	th.Must(th.Decide(s, "r2").Approve(ctx, who))
	th.Idle()
	th.Ask(s, "Please email me a confirmation.")
	th.Must(th.Decide(s, "e1").ApproveAlways(ctx, who))
	th.Idle()
	st, err := s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	th.Must(s.Label(ctx, st.Leaf, "case-closed"))
	th.Idle()

	fetch := func(path string) (any, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, resp.StatusCode, b)
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		return doc, string(b)
	}
	doc, body := fetch("/v1/sessions/" + sid + "/timeline")
	var tl struct {
		Turns []struct {
			Turn int `json:"turn"`
		} `json:"turns"`
		Marks []struct {
			Kind    string            `json:"kind"`
			Lane    string            `json:"lane"`
			Turn    *int              `json:"turn"`
			Content map[string]string `json:"content"`
		} `json:"marks"`
	}
	if err := json.Unmarshal([]byte(body), &tl); err != nil {
		t.Fatal(err)
	}
	var turns []string
	for _, tr := range tl.Turns {
		turns = append(turns, fmt.Sprint(tr.Turn))
	}
	if want := []string{"1", "2", "3"}; !slices.Equal(turns, want) {
		t.Errorf("acme-support's turns = %v, want %v", turns, want)
	}
	var marks []string
	for _, m := range tl.Marks {
		turn := "-"
		if m.Turn != nil {
			turn = fmt.Sprint(*m.Turn)
		}
		marks = append(marks, fmt.Sprintf("t%s %s %s", turn, m.Kind, m.Lane))
	}
	want := []string{
		"t1 approval.request approvals", "t1 approval.decision approvals", "t1 turn.end other",
		"t2 approval.request approvals", "t2 approval.decision approvals", "t2 turn.end other",
		"t3 approval.request approvals", "t3 approval.decision approvals", "t3 grant.mint grants", "t3 turn.end other",
		"t3 label branch_fork",
	}
	if !slices.Equal(marks, want) {
		t.Errorf("acme-support's marks = %q\nwant %q", marks, want)
	}
	if len(tl.Marks) > 1 && (tl.Marks[1].Content["who"] != "agent-7" || tl.Marks[1].Content["reason"] != "need a photo of the damage") {
		t.Errorf("the deny's content = %v, want who and reason (Local is content on)", tl.Marks[1].Content)
	}
	entries, _ := fetch("/v1/sessions/" + sid + "/entries?limit=3")
	for _, c := range []struct {
		golden string
		doc    any
		absent []string
	}{
		// The fixture holds what this session does not: a stripped
		// receipt (the stripped hole), a compaction marker (no fact_at),
		// a session-level mark (turn_key/turn null), a parked turn, a priced summarizer
		// call (a turn's and the session's summarizer), an unpriced
		// model, a wait no step is known of (it has no spans); a mark's
		// fields are its kind's (data, not shape: the field set is weft's
		// record contract §4's table).
		{"session-timeline.golden.json", doc, []string{".marks[].turn_key=<nil>", ".marks[].turn=<nil>", ".holes[]", ".marks[].fields.", ".summarizer", ".turns[].summarizer", ".turns[].session_compactions", ".turns[].cost_usd=<nil>", ".turns[].waits[].step=<nil>"}},
		{"session-entries.golden.json", entries, []string{".holes[]", ".entries[].fields."}},
	} {
		b, err := os.ReadFile(filepath.Join("testdata", "v1", c.golden))
		if err != nil {
			t.Fatal(err)
		}
		var g any
		if err := json.Unmarshal(b, &g); err != nil {
			t.Fatal(err)
		}
		wantP, gotP := map[string]bool{}, map[string]bool{}
		shapePaths("", g, wantP)
		shapePaths("", c.doc, gotP)
		var missing []string
	next:
		for k := range wantP {
			if gotP[k] {
				continue
			}
			for _, a := range c.absent {
				if strings.HasPrefix(k, a) {
					continue next
				}
			}
			missing = append(missing, k)
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			t.Errorf("%s pins fields a real thread session's answer does not carry: %v", c.golden, missing)
		}
	}
	// The tag filter finds the session by its WithRunMetadata tag.
	_, list := fetch("/v1/sessions?tag.arena.batch=b_u122")
	if !strings.Contains(list, `"session_id":"`+sid+`"`) || !strings.Contains(list, `"total":1`) {
		t.Errorf("sessions?tag.arena.batch=b_u122 = %s, want the session", list)
	}
}
