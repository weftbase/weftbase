package worker

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/weftbase/weftbase/client/wire"
)

// refundDesk is an agent whose refund tool needs a person: its model
// plays steps, refunds counts the handler's runs, spans holds what its
// runs recorded.
type refundDesk struct {
	agent   *core.Agent
	model   *wefttest.Model
	refunds int
	spans   *tracetest.InMemoryExporter
}

func newRefundDesk(steps ...wefttest.Step) *refundDesk {
	d := &refundDesk{model: wefttest.Script(steps...), spans: tracetest.NewInMemoryExporter()}
	lookup := core.Tool("lookup", "Look an order up.",
		func(context.Context, struct{}) (string, error) { return "order 42: $20", nil }, core.NoApproval())
	refund := core.Tool("refund", "Refund an order.", func(context.Context, struct {
		Order int `json:"order"`
	}) (string, error) {
		d.refunds++
		return "refunded", nil
	}, core.RequireApproval())
	d.agent = core.New(d.model, core.Name("support"), lookup, refund,
		core.TracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(d.spans))))
	return d
}

// askRefund is a model step that thinks, looks the order up and asks
// for the gated refund.
func askRefund() wefttest.Step {
	return wefttest.Raw(
		core.ModelReasoningDelta{Text: "Look first, then refund.", Signature: "sig"},
		core.ModelToolCall{ID: "call_lookup", Name: "lookup", Args: json.RawMessage(`{}`)},
		core.ModelToolCall{ID: "call_refund", Name: "refund", Args: json.RawMessage(`{"order":42}`)},
		core.ModelFinish{Reason: core.StopToolCalls},
	)
}

// finish runs cmd on r and returns its finished ack.
func finish(t *testing.T, r *Runner, cmd wire.Command) wire.Ack {
	t.Helper()
	if ack := dispatch(r, cmd); ack.State != wire.AckAccepted {
		t.Fatalf("dispatch = %+v", ack)
	}
	for {
		if ack := nextAck(t, r); ack.State == wire.AckFinished {
			return ack
		}
	}
}

// resume is the command that resumes the parked run under d.
func (d *refundDesk) resume(t *testing.T, parked string, checkpoint json.RawMessage, ds ...wire.Decision) wire.Command {
	t.Helper()
	cmd := start(t, d.agent, wire.NewCommandID(), "")
	cmd.Kind, cmd.Input = wire.KindResume, nil
	cmd.Resume = &wire.Resume{ResumeOf: parked, Checkpoint: checkpoint, Decisions: ds}
	return cmd
}

// result is what the resumed run's model read as the refund's result.
func (d *refundDesk) result(t *testing.T) core.ToolResultPart {
	t.Helper()
	for _, m := range d.model.LastRequest().Messages {
		for _, p := range m.Content {
			if r, ok := p.(core.ToolResultPart); ok && r.CallID == "call_refund" {
				return r
			}
		}
	}
	t.Fatal("the model read no result of the refund")
	return core.ToolResultPart{}
}

// resumedFrom is the weft.resumed_from of run's invoke_agent span.
func (d *refundDesk) resumedFrom(run string) string {
	for _, s := range d.spans.GetSpans() {
		at := map[string]string{}
		for _, kv := range s.Attributes {
			at[string(kv.Key)] = kv.Value.String()
		}
		if strings.HasPrefix(s.Name, "invoke_agent") && at["weft.run.id"] == run {
			return at["weft.resumed_from"]
		}
	}
	return ""
}

// TestResumeAParkedRun parks a run and resumes it under each decision:
// an approved call runs, a denied and a resolved one do not, and the new
// run names the one it continues.
func TestResumeAParkedRun(t *testing.T) {
	for _, tc := range []struct {
		decision wire.Decision
		refunds  int
		result   string
		isError  bool
	}{
		{wire.Decision{Decision: "approve"}, 1, "refunded", false},
		{wire.Decision{Decision: "deny", Reason: "over the limit"}, 0, "DENIED: over the limit", true},
		{wire.Decision{Decision: "resolve", Content: "refunded by hand"}, 0, "refunded by hand", false},
	} {
		t.Run(tc.decision.Decision, func(t *testing.T) {
			d := newRefundDesk(askRefund(), wefttest.Say("done"))
			r := newRunner(t, nil, Spec(d.agent))
			first := start(t, d.agent, wire.NewCommandID(), "refund order 42")
			parked := finish(t, r, first)
			if parked.Status != wire.StatusParked || len(parked.Pending) != 1 || parked.Pending[0].CallID != "call_refund" ||
				parked.Pending[0].Tool != "refund" || string(parked.Pending[0].Args) != `{"order":42}` {
				t.Fatalf("parked = %+v", parked)
			}
			var cp struct{ Steps, ToolApprovals []any }
			if err := json.Unmarshal(parked.Checkpoint, &cp); err != nil || cp.Steps != nil || cp.ToolApprovals != nil {
				t.Errorf("checkpoint = %s (%v), want no steps and no approvals", parked.Checkpoint, err)
			}

			tc.decision.CallID = "call_refund"
			cmd := d.resume(t, first.RunID, parked.Checkpoint, tc.decision)
			if fin := finish(t, r, cmd); fin.Status != wire.StatusSucceeded {
				t.Fatalf("resumed = %+v", fin)
			}
			if got := d.result(t); got.Content != tc.result || got.IsError != tc.isError || d.refunds != tc.refunds {
				t.Errorf("result = %+v after %d refunds, want %q (error %v) after %d", got, d.refunds, tc.result, tc.isError, tc.refunds)
			}
			if from := d.resumedFrom(cmd.RunID); from != first.RunID {
				t.Errorf("weft.resumed_from = %q, want %q", from, first.RunID)
			}
		})
	}
}

// TestResumeAWeft028Checkpoint: a run parked by a build on weft 0.28 and
// migrated to this one resumes, keeps its transcript and names the run
// it continues.
//
// testdata/checkpoint-weft-0.28.1.json is the Checkpoint of the finished
// ack a Runner sent at commit 0da91758 (weft/core v0.28.1) for the prompt
// "refund order 42" to refundDesk's agent whose model played askRefund's
// step; only the signature was changed, to "sig-028".
func TestResumeAWeft028Checkpoint(t *testing.T) {
	checkpoint, err := os.ReadFile("testdata/checkpoint-weft-0.28.1.json")
	if err != nil {
		t.Fatal(err)
	}
	const parked = "run_01MAN18QKG8W40D4YBB0AYCB58"
	d := newRefundDesk(wefttest.Say("done"))
	r := newRunner(t, nil, Spec(d.agent))
	cmd := d.resume(t, parked, checkpoint, wire.Decision{CallID: "call_refund", Decision: "approve"})
	if fin := finish(t, r, cmd); fin.Status != wire.StatusSucceeded {
		t.Fatalf("resumed = %+v", fin)
	}
	if got := d.result(t); got.Content != "refunded" || d.refunds != 1 {
		t.Errorf("result = %+v after %d refunds", got, d.refunds)
	}
	msgs := d.model.LastRequest().Messages
	if msgs[0].Text() != "refund order 42" {
		t.Errorf("first message = %+v, want the prompt", msgs[0])
	}
	want := core.ReasoningPart{Text: "Look first, then refund.", Signature: "sig-028"}
	if got := msgs[1].Content[0]; got != core.Part(want) {
		t.Errorf("reasoning = %+v, want %+v", got, want)
	}
	if from := d.resumedFrom(cmd.RunID); from != parked {
		t.Errorf("weft.resumed_from = %q, want %s", from, parked)
	}
}

// TestAResumeWithoutACheckpointFails: it does not start the run afresh.
func TestAResumeWithoutACheckpointFails(t *testing.T) {
	model := wefttest.Script(wefttest.Say("afresh"))
	a := core.New(model, core.Name("a"))
	r := newRunner(t, nil, Spec(a))
	cmd := start(t, a, wire.NewCommandID(), "go")
	cmd.Kind, cmd.Input, cmd.Resume = wire.KindResume, nil, &wire.Resume{ResumeOf: "run_parked"}
	if ack := dispatch(r, cmd); ack.State != wire.AckAccepted {
		t.Fatalf("dispatch = %+v", ack)
	}
	fin := nextAck(t, r)
	for fin.State != wire.AckFinished {
		fin = nextAck(t, r)
	}
	if fin.Status != wire.StatusFailed || !strings.Contains(fin.Error, "no checkpoint") || len(model.Requests()) != 0 {
		t.Errorf("finished = %+v, %d model calls", fin, len(model.Requests()))
	}
}
