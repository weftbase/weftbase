package main

// The back office is a second app that keeps its sessions with weft's
// thread package: orders allowed in advance until the allowance is used
// up, a question that fails three agents down, and a record of a kind
// this version of Weftbase does not know.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/examples/demo/shop"
)

// officeNamespace is the namespace of the back office's sessions.
const officeNamespace = "back-office"

const (
	officeTowels = "Order 20 tea towels."
	officeAprons = "And 10 aprons."
	officeMitts  = "And 15 oven mitts."
	officeImport = "What would it cost to import 40 kettles from Porto?"
	officeHold   = "Keep order #1042 on hold until Monday."

	askFreight = "Freight for 40 kettles from Porto."        // the buyer to its freight subagent
	askCustoms = "Customs duty for 40 steel kettles, Porto." // that subagent to its customs subagent
	askTariff  = "Tariff for steel kettles from Portugal."   // and that one to its tariffs subagent
)

// officeDefinition is the buyer and the agents below it: a call of the
// freight subagent is a session of its own, in which a subagent for customs
// asks a subagent for tariffs.
func officeDefinition(speed shop.Speed) (*thread.Definition, error) {
	mini := core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}
	compaction := thread.Compaction(thread.CompactionConfig{Window: 200_000})
	tariffs := core.New(shop.NewModel(mini, speed, map[string][]shop.Beat{
		askTariff: {
			shop.Calls(600*time.Millisecond, 120, 20, shop.Tool("tariff_code", `{"query":"steel kettle"}`)),
			shop.Fail(1200*time.Millisecond, &shop.APIError{StatusCode: 400, Message: "openai: the request was refused by the content filter"}),
		},
	}),
		core.Name("tariffs"),
		core.Instructions("You look up tariffs."),
		shop.Slow(speed, 400*time.Millisecond, "tariff_code", "The tariff code of a product.", func(context.Context, queryIn) (string, error) {
			return `{"code":"7323.93"}`, nil
		}, core.Idempotent(), core.NoApproval()),
	)
	customs := core.New(shop.NewModel(mini, speed, map[string][]shop.Beat{
		askCustoms: {
			shop.Calls(600*time.Millisecond, 150, 24, shop.Tool("ask_tariffs", `{"prompt":"`+askTariff+`"}`)),
			shop.Say(600*time.Millisecond, 230, 20, "I could not find the tariff, so I do not know the duty."),
		},
	}),
		core.Name("customs"),
		core.Instructions("You work out customs duties."),
		core.Subagent("ask_tariffs", "Look up a tariff.", tariffs, core.NoApproval()),
	)
	freight, freightErr := thread.Define("freight", core.New(shop.NewModel(mini, speed, map[string][]shop.Beat{
		askFreight: {
			shop.Calls(700*time.Millisecond, 180, 24, shop.Tool("ask_customs", `{"prompt":"`+askCustoms+`"}`)),
			shop.Say(700*time.Millisecond, 260, 26, "Shipping is $310.00. I could not get the customs duty."),
		},
	}),
		core.Name("freight"),
		core.Instructions("You price freight, customs duty included."),
		core.Subagent("ask_customs", "Ask the customs specialist.", customs, core.NoApproval()),
	), compaction)
	buyer, buyerErr := thread.Define("buyer", core.New(shop.NewModel(core.ModelInfo{Provider: "anthropic", Name: "claude-haiku-4-5"}, speed, map[string][]shop.Beat{
		officeTowels: orderPlay("tea towels", 20),
		officeAprons: orderPlay("aprons", 10),
		officeMitts:  orderPlay("oven mitts", 15),
		officeImport: {
			shop.Calls(800*time.Millisecond, 300, 30, shop.Tool("ask_freight", `{"prompt":"`+askFreight+`"}`)),
			shop.Say(900*time.Millisecond, 420, 34, "Shipping would be $310.00. The customs duty is missing: nobody could tell me what it is."),
		},
		officeHold: {shop.Say(700*time.Millisecond, 280, 16, "Order #1042 is on hold until Monday.")},
	}),
		core.Name("buyer"),
		core.Instructions("You buy what the store needs. Prices are in USD."),
		shop.Slow(speed, 500*time.Millisecond, "place_order", "Order goods from the usual supplier.", func(_ context.Context, in struct {
			Item     string `json:"item"`
			Quantity int    `json:"quantity"`
		}) (string, error) {
			return fmt.Sprintf(`{"item":%q,"quantity":%d,"state":"ordered"}`, in.Item, in.Quantity), nil
		}, core.RequireApproval(), core.AllowAlways()), // small orders are allowed in advance
	), compaction, thread.Subagent("ask_freight", "Ask the freight specialist.", freight, thread.ToolPolicy(core.NoApproval())))
	return buyer, errors.Join(freightErr, buyerErr)
}

func orderPlay(item string, quantity int) []shop.Beat {
	return []shop.Beat{
		shop.Calls(700*time.Millisecond, 310, 26, shop.Tool("place_order", fmt.Sprintf(`{"item":%q,"quantity":%d}`, item, quantity))),
		shop.Say(600*time.Millisecond, 390, 12, fmt.Sprintf("Ordered: %d %s.", quantity, item)),
	}
}

// officeSessions plays the back office's three conversations.
func officeSessions(ctx context.Context, speed shop.Speed, base, key string) error {
	def, err := officeDefinition(speed)
	if err != nil {
		return err
	}
	st := thread.Memory()
	return errors.Join(withWorker(ctx, st, def, func(ctx context.Context, _ *thread.Worker) error {
		start := func(title string) (*thread.Session, error) {
			s := st.Session(thread.SessionKey{Namespace: officeNamespace, ID: thread.NewSessionID()})
			_, err := s.Start(ctx, def, thread.Title(title))
			return s, err
		}

		// Two orders are allowed in advance; the third one has to ask.
		s, err := start("Small orders: two allowed in advance, the third had to ask")
		if err != nil {
			return err
		}
		if _, err := s.Grant(ctx, thread.Grant{Tool: "place_order", MaxUses: 2, Reason: "small orders for the store"},
			thread.IdempotencyKey("small-orders"), operator); err != nil {
			return err
		}
		for _, text := range []string{officeTowels, officeAprons} {
			if _, _, err := say(ctx, s, text, 0); err != nil {
				return err
			}
		}
		t, waiting, err := say(ctx, s, officeMitts, 1)
		if err != nil {
			return err
		}
		pause(ctx, speed, 2*time.Second)
		if err := st.ToolApproval(waiting[0].ID).Approve(ctx, operator); err != nil {
			return err
		}
		if _, err := t.Wait(ctx); err != nil {
			return err
		}

		// The buyer asks freight, freight customs, customs tariffs, which fails.
		if s, err = start("Import costs: the tariff lookup failed, three agents down"); err != nil {
			return err
		}
		if _, _, err := say(ctx, s, officeImport, 0); err != nil {
			return err
		}

		if s, err = start("Order on hold, with a record this version does not know"); err != nil {
			return err
		}
		if t, _, err = say(ctx, s, officeHold, 0); err != nil {
			return err
		}
		return sendUnknownRecord(ctx, base, key, s.Key(), t.ID())
	}), st.Close())
}

// sendUnknownRecord posts a session record of a kind that exists
// nowhere, as an app on a newer weft would send one. It is written by
// hand: this weft cannot produce a kind that this Weftbase does not know.
func sendUnknownRecord(ctx context.Context, base, key string, session thread.SessionKey, turn string) error {
	now := time.Now().UTC()
	body, err := json.Marshal(map[string]any{"kind": "order.hold", "session": session.ID, "at": now.Format(time.RFC3339Nano),
		"order_id": "1042", "until": "2026-11-09"})
	if err != nil {
		return err
	}
	attrs := []any{}
	for _, kv := range [][2]string{{"weft.record", "thread"}, {"weft.content", "none"}, {"weft.session.id", session.ID},
		{"weft.session.namespace", session.Namespace}, {"weft.run.id", turn}, {"weft.turn", "1"}, {"gen_ai.agent.name", "buyer"}} {
		attrs = append(attrs, map[string]any{"key": kv[0], "value": map[string]any{"stringValue": kv[1]}})
	}
	return postOTLP(ctx, base, key, "/otlp/v1/logs", map[string]any{"resourceLogs": []any{map[string]any{
		"resource": map[string]any{"attributes": []any{map[string]any{"key": "service.name", "value": map[string]any{"stringValue": "weftbase-demo"}}}},
		"scopeLogs": []any{map[string]any{
			"scope": map[string]any{"name": "github.com/weftbase/weft/thread"},
			"logRecords": []any{map[string]any{"timeUnixNano": fmt.Sprint(now.UnixNano()), "severityNumber": 9, "severityText": "INFO",
				"eventName": "weft.thread.order.hold", "body": map[string]any{"stringValue": string(body)}, "attributes": attrs}},
		}},
	}}})
}

// stocktakeSession is one turn of 9,900 steps, close to the longest a
// weft session holds: it ends at 50,000 records, and such a step writes
// five. Its context is compacted on the way, as a turn this long needs.
func stocktakeSession(ctx context.Context, speed shop.Speed) error {
	def, err := thread.Define("stocktake", shop.Stocktake(9_899),
		thread.Compaction(thread.CompactionConfig{SummaryModel: summarizer{speed, "The shelves before this one are counted."}, Window: 6_000, Reserve: 1_000, KeepRecent: 500}))
	if err != nil {
		return err
	}
	st := thread.Memory(thread.CacheBytes(512 << 20)) // the default drops a session this long after every step
	return errors.Join(withWorker(ctx, st, def, func(ctx context.Context, _ *thread.Worker) error {
		s := st.Session(thread.SessionKey{Namespace: officeNamespace, ID: thread.NewSessionID()})
		if _, err := s.Start(ctx, def, thread.Title("Stocktake of 9,899 shelves, in one turn")); err != nil {
			return err
		}
		_, _, err := say(ctx, s, shop.AskStocktake, 0)
		return err
	}), st.Close())
}
