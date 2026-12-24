package main

// A conversation kept by weft's thread package, the way an app that
// owns its sessions runs one: in this process, outside the node's run
// ledger, its traces and session records exported to the node like any
// app's. It walks through what a session can do, so the Console's
// conversation view has each of them to show: an approval decided by a
// person, a grant given and then used, a message steered into a running
// turn and one queued behind it, a compaction, a turn interrupted by
// the next message, a turn rolled back, two calls of one turn answered
// differently, a subagent inside a call, one with a session of its own, and a
// fork that is left waiting for a person.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/examples/demo/shop"
)

const (
	deskHello     = "Hi, has order #1042 shipped yet?"
	deskWrap      = "Add gift wrap to order #1042."
	deskWrapAgain = "Add gift wrap to order #1077 as well."
	deskSummary   = "Summarise my last three orders."
	deskSteer     = "Only this month's orders, please."
	deskThanks    = "Thanks, that's all for now."
	deskStock     = "Is the red kettle back in stock?"
	deskNevermind = "Never mind the kettle, I found it."
	deskShip      = "Ship order #1042 to my office instead."
	deskKeep      = "Actually, keep the home address."
	deskLate      = "Order #1090 is late: refund the express shipping and cancel it."
	deskPoints    = "How many loyalty points do I have?"
	deskMatch     = "I saw the red kettle cheaper elsewhere. Can you match it?"
	deskReturn    = "What if I return the kettle instead?"
	deskLabel     = "Yes please, start the return."

	askPoints = "Points balance of customer cus_8841."            // the desk to its loyalty subagent
	askPrices = "Find the lowest price for the Red Kettle 1.7 L." // the desk to its price_check subagent
)

// deskNamespace is the namespace of the desk's sessions: with the id it
// names a session, here and in /v1 (?namespace=).
const deskNamespace = "storefront"

// operator is the person who answers the apps' approvals.
const operator = thread.Actor("op_maria")

// summarizer is the model a session compacts with: it always answers
// with the same summary.
type summarizer struct {
	speed shop.Speed
	text  string
}

const deskSummarized = "The customer added gift wrap to orders #1042 and #1077 (approved by an operator, then under a standing grant) " +
	"and asked for this month's orders: #1042 Blue Kettle $64.00 and #1077 Cast Iron Pan $129.00."

func (summarizer) Info() core.ModelInfo {
	return core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}
}

func (s summarizer) Stream(ctx context.Context, req core.ModelRequest) iter.Seq2[core.ModelEvent, error] {
	turn := wefttest.Say(s.text).WithUsage(core.Usage{InputTokens: 1840, OutputTokens: 58})
	return func(yield func(core.ModelEvent, error) bool) {
		if err := s.speed.Sleep(ctx, 900*time.Millisecond); err != nil {
			yield(nil, err)
			return
		}
		for ev, err := range wefttest.Script(turn).Stream(ctx, req) {
			if !yield(ev, err) {
				return
			}
		}
	}
}

type orderIn struct {
	OrderID string `json:"order_id"`
}

type queryIn struct {
	Query string `json:"query"`
}

// deskAgent is the order desk. Its lookups stay open until gate gives
// them a token, so the script can send a message "while the turn is
// running" at any speed.
func deskAgent(speed shop.Speed, gate <-chan struct{}) *core.Agent {
	held := func(name, desc, result string) *core.ToolDef {
		return shop.Slow(speed, 600*time.Millisecond, name, desc, func(ctx context.Context, _ queryIn) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-gate:
				return result, nil
			}
		}, core.Idempotent(), core.NoApproval()) // a lookup: a turn that only looked things up can be rolled back
	}
	// A subagent runs inside the desk's own tool call.
	loyalty := core.New(shop.NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}, speed, map[string][]shop.Beat{
		askPoints: {
			shop.Calls(500*time.Millisecond, 120, 18, shop.Tool("points_balance", `{"query":"cus_8841"}`)),
			shop.Say(600*time.Millisecond, 170, 16, "cus_8841 has 1,250 points, worth $12.50."),
		},
	}),
		core.Name("loyalty"),
		core.Instructions("You know the store's loyalty programme."),
		shop.Slow(speed, 300*time.Millisecond, "points_balance", "A customer's points.", func(context.Context, queryIn) (string, error) {
			return `{"points":1250,"worth_usd":12.50}`, nil
		}, core.Idempotent(), core.NoApproval()),
	)
	return core.New(shop.NewModel(core.ModelInfo{Provider: "anthropic", Name: "claude-haiku-4-5"}, speed, map[string][]shop.Beat{
		deskHello: {shop.Say(700*time.Millisecond, 240, 26, "Not yet: order #1042 (Blue Kettle, $64.00) is being packed and ships tomorrow.")},
		deskWrap: {
			shop.Calls(700*time.Millisecond, 310, 28, shop.Tool("add_gift_wrap", `{"order_id":"1042"}`)),
			shop.Say(800*time.Millisecond, 402, 22, "Gift wrap is added to order #1042.").OrDenied("I could not add gift wrap: it was not approved."),
		},
		deskWrapAgain: {
			shop.Calls(700*time.Millisecond, 468, 28, shop.Tool("add_gift_wrap", `{"order_id":"1077"}`)),
			shop.Say(800*time.Millisecond, 560, 22, "Done, order #1077 is gift wrapped too."),
		},
		deskSummary: {
			shop.Calls(700*time.Millisecond, 640, 24, shop.Tool("order_history", `{"query":"last 3 orders"}`)),
			shop.Say(900*time.Millisecond, 820, 52, "Your last three orders: #1042 Blue Kettle, #1077 Cast Iron Pan and #1090 Espresso Machine."),
		},
		deskSteer: {
			shop.Say(900*time.Millisecond, 860, 44, "This month: #1042 Blue Kettle ($64.00) and #1077 Cast Iron Pan ($129.00)."),
		},
		deskThanks: {shop.Say(500*time.Millisecond, 910, 10, "You're welcome!")},
		deskStock: {
			shop.Calls(700*time.Millisecond, 300, 24, shop.Tool("warehouse_stock", `{"query":"red kettle"}`)),
			shop.Say(700*time.Millisecond, 380, 18, "The red kettle is back: 6 in stock."),
		},
		deskNevermind: {shop.Say(500*time.Millisecond, 330, 12, "No problem. Anything else?")},
		deskShip: {
			shop.Calls(700*time.Millisecond, 350, 30, shop.Tool("shipping_options", `{"query":"order 1042 to office"}`)),
			shop.Say(700*time.Millisecond, 430, 20, "Order #1042 can ship to your office at no extra cost. Shall I change it?"),
		},
		deskKeep: {shop.Say(500*time.Millisecond, 360, 14, "Understood: order #1042 still ships to your home address.")},
		deskLate: {
			shop.Calls(900*time.Millisecond, 410, 56,
				shop.Tool("refund_shipping", `{"order_id":"1090","amount_cents":1400}`), shop.Tool("cancel_order", `{"order_id":"1090"}`)),
			shop.Say(900*time.Millisecond, 520, 38, "I refunded $7.50, the extra you paid for express. The cancellation was not approved: order #1090 is already packed."),
		},
		deskPoints: {
			shop.Calls(600*time.Millisecond, 540, 26, shop.Tool("loyalty", `{"prompt":"`+askPoints+`"}`)),
			shop.Say(600*time.Millisecond, 600, 18, "You have 1,250 points, worth $12.50."),
		},
		deskMatch: {
			shop.Calls(700*time.Millisecond, 620, 30, shop.Tool("price_check", `{"prompt":"`+askPrices+`"}`)),
			shop.Say(700*time.Millisecond, 700, 28, "Yes: Pots & Co. has the red kettle at $58.00, and we match that price."),
		},
		deskReturn: {shop.Say(800*time.Millisecond, 480, 30, "Returns are free within 30 days; I can email you a label for order #1042.")},
		deskLabel:  {shop.Calls(700*time.Millisecond, 530, 26, shop.Tool("start_return", `{"order_id":"1042"}`))}, // nobody answers it
	}),
		core.Name("desk"),
		core.Instructions("You are the order desk of an online kitchenware store. Prices are in USD."),
		shop.Slow(speed, 400*time.Millisecond, "add_gift_wrap", "Add gift wrap to an order.", func(_ context.Context, in orderIn) (string, error) {
			return `{"order_id":"` + in.OrderID + `","gift_wrap":true}`, nil
		}, core.RequireApproval(), core.AllowAlways()),
		held("order_history", "A customer's past orders.", `[{"order_id":"1042","month":"this"},{"order_id":"1077","month":"this"},{"order_id":"1090","month":"last"}]`),
		held("warehouse_stock", "Stock in the warehouse.", `{"in_stock":6}`),
		held("shipping_options", "Where an order can ship, and what it costs.", `{"office":{"usd":0},"home":{"usd":0}}`),
		shop.Slow(speed, 500*time.Millisecond, "refund_shipping", "Refund an order's shipping.", func(_ context.Context, in struct {
			OrderID     string `json:"order_id"`
			AmountCents int    `json:"amount_cents"`
		}) (string, error) {
			return fmt.Sprintf(`{"order_id":%q,"refunded_cents":%d}`, in.OrderID, in.AmountCents), nil
		}, core.RequireApproval()),
		shop.Slow(speed, 500*time.Millisecond, "cancel_order", "Cancel an order.", func(_ context.Context, in orderIn) (string, error) {
			return `{"order_id":"` + in.OrderID + `","state":"cancelled"}`, nil
		}, core.RequireApproval()),
		shop.Slow(speed, 500*time.Millisecond, "start_return", "Email the customer a return label.", func(_ context.Context, in orderIn) (string, error) {
			return `{"order_id":"` + in.OrderID + `","label":"sent"}`, nil
		}, core.RequireApproval()),
		core.Subagent("loyalty", "Ask the loyalty specialist about points.", loyalty, core.NoApproval()),
	)
}

// deskDefinition is what the desk's sessions run: the agent, how they
// are compacted, and the price_check subagent, whose every call is a child
// session.
func deskDefinition(speed shop.Speed, gate <-chan struct{}) (*thread.Definition, error) {
	prices, err := thread.Define("price-checker", core.New(shop.NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}, speed, map[string][]shop.Beat{
		askPrices: {
			shop.Calls(600*time.Millisecond, 140, 22, shop.Tool("competitor_prices", `{"query":"Red Kettle 1.7 L"}`)),
			shop.Say(700*time.Millisecond, 230, 24, "The lowest price is $58.00, at Pots & Co. We sell it at $64.00."),
		},
	}),
		core.Name("price-checker"),
		core.Instructions("You compare the store's prices with other shops."),
		shop.Slow(speed, 900*time.Millisecond, "competitor_prices", "Other shops' prices for a product.", func(context.Context, queryIn) (string, error) {
			return `[{"shop":"Pots & Co.","usd":58.00},{"shop":"Kettle Corner","usd":66.00}]`, nil
		}, core.Idempotent(), core.NoApproval()),
	), thread.Compaction(thread.CompactionConfig{Window: 200_000}))
	if err != nil {
		return nil, err
	}
	return thread.Define("desk", deskAgent(speed, gate),
		thread.Subagent("price_check", "Have a colleague look up other shops' prices.", prices, thread.ToolPolicy(core.NoApproval())),
		thread.Compaction(thread.CompactionConfig{SummaryModel: summarizer{speed, deskSummarized}, Window: 200_000, KeepRecent: 1}))
}

// deskSession plays the conversation and its fork over a store of its
// own, in memory.
func deskSession(ctx context.Context, speed shop.Speed) error {
	st := thread.Memory()
	return errors.Join(playDesk(ctx, speed, st), st.Close())
}

func playDesk(ctx context.Context, speed shop.Speed, st *thread.Storage) error {
	gate := make(chan struct{})
	def, err := deskDefinition(speed, gate)
	if err != nil {
		return err
	}
	return withWorker(ctx, st, def, func(ctx context.Context, w *thread.Worker) error {
		return deskScript(ctx, speed, st, w, def, gate)
	})
}

// withWorker runs a Worker over st for as long as the script takes.
func withWorker(ctx context.Context, st *thread.Storage, def *thread.Definition, script func(context.Context, *thread.Worker) error) error {
	w, err := thread.NewWorker(st, def)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	ran := make(chan error, 1)
	go func() {
		defer cancel() // a Worker that cannot run ends the script too
		ran <- w.Run(ctx, thread.ShutdownGrace(2*time.Second))
	}()
	err = script(ctx, w)
	cancel()
	return errors.Join(err, <-ran)
}

// say sends a message and waits until its turn is at rest: answered, or
// waiting for a person on this many calls.
func say(ctx context.Context, s *thread.Session, text string, waiting int) (*thread.Turn, []thread.ToolApproval, error) {
	t, err := s.Send(ctx, core.User(text))
	if err != nil {
		return nil, nil, err
	}
	res, err := t.Wait(ctx)
	if err == nil && len(res.ToolApprovals) != waiting {
		err = fmt.Errorf("%q waits on %d calls, want %d", text, len(res.ToolApprovals), waiting)
	}
	return t, res.ToolApprovals, err
}

// deskScript is the customer and the operator: what they send and
// decide, in order.
func deskScript(ctx context.Context, speed shop.Speed, st *thread.Storage, w *thread.Worker, def *thread.Definition, gate chan<- struct{}) error {
	s := st.Session(thread.SessionKey{Namespace: deskNamespace, ID: thread.NewSessionID()})
	if _, err := s.Start(ctx, def, thread.PublicID("pub_desk_"+newID()[:8]), thread.Title("Gift wrap and this month's orders: a long chat, summarised on the way")); err != nil {
		return err
	}
	// while sends first, waits until its tool call is open, runs during,
	// then lets the call finish.
	while := func(first string, during func() error) (*thread.Turn, error) {
		t, err := s.Send(ctx, core.User(first))
		if err != nil {
			return nil, err
		}
		for ev, err := range t.Events(ctx) {
			if err != nil {
				return nil, err
			}
			if _, open := ev.Event.(core.ToolStart); !open {
				continue
			}
			if err := during(); err != nil {
				return nil, err
			}
			select {
			case gate <- struct{}{}:
				return t, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, fmt.Errorf("desk: %q ended before its tool call", first)
	}

	// 0. An ordinary turn. The fork at the end starts from here.
	if _, _, err := say(ctx, s, deskHello, 0); err != nil {
		return err
	}
	status, err := s.Status(ctx)
	if err != nil {
		return err
	}
	forkAt := status.Leaf

	// 1. A call that needs a person: the turn waits, the operator
	// approves, the same turn goes on.
	t, waiting, err := say(ctx, s, deskWrap, 1)
	if err != nil {
		return err
	}
	pause(ctx, speed, 3*time.Second)
	if err := st.ToolApproval(waiting[0].ID).Approve(ctx, operator); err != nil {
		return err
	}
	if _, err := t.Wait(ctx); err != nil {
		return err
	}

	// 2. A standing grant: the operator allows gift wrap for the rest of
	// the conversation, so the next call does not wait.
	if _, err := s.Grant(ctx, thread.Grant{Tool: "add_gift_wrap", MaxUses: 5, Reason: "gift wrap is free this month"},
		thread.IdempotencyKey("free-gift-wrap"), operator); err != nil {
		return err
	}
	if _, _, err := say(ctx, s, deskWrapAgain, 0); err != nil {
		return err
	}

	// 3. While a turn runs, one message is steered into it and another
	// queues behind it.
	var next *thread.Turn
	t, err = while(deskSummary, func() (err error) {
		if _, err := s.Send(ctx, core.User(deskSteer), thread.BusySteer); err != nil {
			return err
		}
		next, err = s.Send(ctx, core.User(deskThanks), thread.BusyQueue)
		return err
	})
	if err != nil {
		return err
	}
	if _, err := t.Wait(ctx); err != nil {
		return err
	}
	if _, err := next.Wait(ctx); err != nil {
		return err
	}

	// 4. The context is compacted: a summary stands in for the turns so
	// far.
	if _, err := w.Compact(ctx, s.Key(), operator); err != nil {
		return fmt.Errorf("desk: compact: %w", err)
	}

	// 5. A turn interrupted by the next message.
	// 6. A turn rolled back: the next message also takes the
	// conversation back to before it.
	for _, cut := range []struct {
		first, then string
		how         thread.BusyPolicy
	}{{deskStock, deskNevermind, thread.BusyInterrupt}, {deskShip, deskKeep, thread.BusyRollback}} {
		t, err := while(cut.first, func() (err error) {
			next, err = s.Send(ctx, core.User(cut.then), cut.how)
			return err
		})
		if err != nil {
			return err
		}
		if _, err := t.Wait(ctx); !errors.Is(err, thread.ErrCanceled) {
			return fmt.Errorf("desk: %q was not cut short: %w", cut.first, err)
		}
		if _, err := next.Wait(ctx); err != nil {
			return err
		}
	}

	// 7. One turn waits on two calls, and the operator answers them
	// differently: the refund with a smaller amount, the cancellation
	// with a no.
	t, waiting, err = say(ctx, s, deskLate, 2)
	if err != nil {
		return err
	}
	pause(ctx, speed, 3*time.Second)
	for _, a := range waiting {
		h := st.ToolApproval(a.ID)
		if a.Call.Name == "refund_shipping" {
			err = h.Edit(ctx, json.RawMessage(`{"order_id":"1090","amount_cents":750}`), operator)
		} else {
			err = h.Deny(ctx, "the order is already packed", operator)
		}
		if err != nil {
			return err
		}
	}
	if _, err := t.Wait(ctx); err != nil {
		return err
	}

	// 8. A subagent answers inside the turn's tool call.
	// 9. A subagent answers from a child session.
	for _, text := range []string{deskPoints, deskMatch} {
		if _, _, err := say(ctx, s, text, 0); err != nil {
			return err
		}
	}

	// 10. A fork: another conversation that starts from the first turn.
	// It ends on a call nobody answers.
	fork, err := s.Fork(ctx, forkAt, thread.Title("Returning the kettle: a copy of an earlier chat, waits in the store's app"))
	if err != nil {
		return fmt.Errorf("desk: fork: %w", err)
	}
	if _, _, err := say(ctx, fork, deskReturn, 0); err != nil {
		return err
	}
	_, _, err = say(ctx, fork, deskLabel, 1)
	return err
}
