package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"

	"github.com/weftbase/weftbase/client/wire"
)

// A run's end always reaches the server: what cannot travel as it is
// ends the run failed, with the reason, and the link lives on.

// TestParkOnArgumentsThatAreNotJSON: a gated call whose arguments a
// careless model left cut short parks like any other, shows its bytes as
// a JSON string (the form weft stores), and takes a decision.
func TestParkOnArgumentsThatAreNotJSON(t *testing.T) {
	for _, tc := range []struct{ name, args, pending string }{
		{"cut short", `{"order":4`, `"{\"order\":4"`},
		{"markup", `<order a="1">&`, `"\u003corder a=\"1\"\u003e\u0026"`},
		{"blank", " \n", ""},
		{"JSON holding a broken character", "{\"order\":\"\xff\"}", "{\"order\":\"\xff\"}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newRefundDesk(wefttest.Raw(
				core.ModelToolCall{ID: "call_refund", Name: "refund", Args: json.RawMessage(tc.args)},
				core.ModelFinish{Reason: core.StopToolCalls},
			), wefttest.Say("done"))
			r := newRunner(t, nil, Spec(d.agent))
			first := start(t, d.agent, wire.NewCommandID(), "refund order 42")
			parked := finish(t, r, first)
			if parked.Status != wire.StatusParked || len(parked.Pending) != 1 {
				t.Fatalf("parked = %+v", parked)
			}
			if got := string(parked.Pending[0].Args); got != tc.pending {
				t.Errorf("pending args = %s, want %s", got, tc.pending)
			}
			if _, err := json.Marshal(parked); err != nil {
				t.Fatalf("the ack does not encode: %v", err)
			}
			cmd := d.resume(t, first.RunID, parked.Checkpoint, wire.Decision{CallID: "call_refund", Decision: "deny", Reason: "unreadable"})
			if fin := finish(t, r, cmd); fin.Status != wire.StatusSucceeded {
				t.Fatalf("resumed = %+v", fin)
			}
			if got := d.result(t); got.Content != "DENIED: unreadable" || d.refunds != 0 {
				t.Errorf("result = %+v after %d refunds", got, d.refunds)
			}
		})
	}
}

// bigPark is an agent whose first run parks with a checkpoint over the
// frame limit and whose second says hello.
func bigPark() *core.Agent {
	big := strings.Repeat("x", wire.MaxFrameBytes)
	read := core.Tool("read", "Read a file.", func(context.Context, struct{}) (string, error) { return big, nil }, core.MaxResultBytes(0))
	gate := core.Tool("gate", "Ask first.", func(context.Context, struct{}) (string, error) { return "", nil }, core.RequireApproval())
	return core.New(wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "read"}),
		wefttest.ToolCalls(wefttest.Call{Name: "gate"}),
		wefttest.Say("hello"),
	), core.Name("a"), read, gate)
}

// TestParkOverTheFrameLimitFailsTheRun: the finished ack used to be
// refused by the writer, put back and tried again on every new link, for
// ever, ahead of every other run's acks.
func TestParkOverTheFrameLimitFailsTheRun(t *testing.T) {
	s := newFakeServer(t)
	a := bigPark()
	serve(t, s, Agent(a))
	c := s.accept()
	cmd := start(t, a, wire.NewCommandID(), "go")
	c.run(cmd)
	fin := c.until(cmd.CommandID, wire.AckFinished)
	if fin.Status != wire.StatusFailed || fin.RunID != cmd.RunID || len(fin.Pending) != 0 || len(fin.Checkpoint) != 0 ||
		!strings.Contains(fin.Error, "8 MiB") || !strings.Contains(fin.Error, "none of the waiting calls ran") {
		t.Fatalf("finished = %+v", fin)
	}
	// The same link serves the next run.
	next := start(t, a, wire.NewCommandID(), "go on")
	c.run(next)
	if fin := c.until(next.CommandID, wire.AckFinished); fin.Status != wire.StatusSucceeded {
		t.Fatalf("the next run = %+v", fin)
	}
}

func quorum(name string) *core.ToolDef {
	return core.Tool(name, "Pay.", func(context.Context, struct{}) (string, error) { return "paid", nil }, core.RequireApprovers(2))
}

// TestNewRunnerRefusesAQuorum: a run cannot count approvers, so a tool
// that needs several is refused when the build starts, a subagent's too.
func TestNewRunnerRefusesAQuorum(t *testing.T) {
	sub := core.New(wefttest.Script(), core.Name("payer"), quorum("pay"))
	for name, a := range map[string]*core.Agent{
		"own tool":        core.New(wefttest.Script(), core.Name("desk"), quorum("pay")),
		"subagent's tool": core.New(wefttest.Script(), core.Name("desk"), core.Subagent("delegate", "Delegate a payment.", sub)),
	} {
		_, err := NewRunner(wire.Build{Digest: digest}, []AgentSpec{Spec(a)})
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, want := range []string{`"pay"`, "2 approvers", "one"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %q does not say %s", name, err, want)
			}
		}
	}
	one := core.Tool("pay", "Pay.", func(context.Context, struct{}) (string, error) { return "", nil }, core.RequireApprovers(1))
	newRunner(t, nil, Spec(core.New(wefttest.Script(), core.Name("desk"), one)))
}

// TestQuorumToolFoundAtRunTimeFailsTheRun: a tool NewRunner cannot see
// ends the run failed, naming the tool, before any model call.
func TestQuorumToolFoundAtRunTimeFailsTheRun(t *testing.T) {
	for name, opt := range map[string]core.Option{
		"ToolSource": core.ToolSource(func() []*core.ToolDef { return []*core.ToolDef{quorum("pay")} }),
		"PrepareStep": core.PrepareStep(func(_ context.Context, _ int, req core.ModelRequest) (core.ModelRequest, error) {
			req.Tools = append(req.Tools, quorum("pay"))
			return req, nil
		}),
	} {
		t.Run(name, func(t *testing.T) {
			m := wefttest.Script(wefttest.Say("never"))
			a := core.New(m, core.Name("desk"), opt)
			r := newRunner(t, nil, Spec(a))
			fin := finish(t, r, start(t, a, wire.NewCommandID(), "pay"))
			if fin.Status != wire.StatusFailed || !strings.Contains(fin.Error, `tool "pay" needs 2 approvers`) || len(m.Requests()) != 0 {
				t.Fatalf("finished = %+v after %d model calls", fin, len(m.Requests()))
			}
		})
	}
}

// TestAFailureTextOverTheFrameLimitIsCut keeps the start of the reason.
func TestAFailureTextOverTheFrameLimitIsCut(t *testing.T) {
	s := newFakeServer(t)
	a := core.New(wefttest.Script(wefttest.Fail(errors.New("disk full: "+strings.Repeat("é", wire.MaxFrameBytes)))), core.Name("a"))
	serve(t, s, Agent(a))
	c := s.accept()
	cmd := start(t, a, wire.NewCommandID(), "go")
	c.run(cmd)
	fin := c.until(cmd.CommandID, wire.AckFinished)
	if fin.Status != wire.StatusFailed || !strings.Contains(fin.Error, "disk full: é") || !strings.Contains(fin.Error, "cut here") || len(fin.Error) > 8192 {
		t.Fatalf("finished = %+v", fin)
	}
}

// TestABuildTooLargeToRegisterStops: no redial can deliver its
// registration.
func TestABuildTooLargeToRegisterStops(t *testing.T) {
	s := newFakeServer(t)
	a := core.New(wefttest.Script(), core.Name("a"), core.Instructions(strings.Repeat("x", wire.MaxFrameBytes)))
	_, done := serve(t, s, Agent(a))
	select {
	case err := <-done:
		if !errors.Is(err, wire.ErrFrameTooLarge) {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve kept redialling")
	}
}
