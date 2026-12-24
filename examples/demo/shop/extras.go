package shop

// The agents for the less common things a run can be, each once, so
// every view of the Console has something real to show: retries, a model
// fallback, reasoning, a typed answer and an MCP tool (Concierge); one
// run at a time, so a second one queues (Reports); and approvals that
// expire (Payouts). Support and Refunds (shop.go) are the ones to read
// first.

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/mw"
	"github.com/weftbase/weft/mcp"
)

const (
	AskGift   = "I need a gift for a friend who loves pour-over coffee, under $80."
	AskReport = "Monthly sales report for October."
	AskPayout = "Pay out $1,250.00 to supplier Kiln & Co."
)

// Recommendation is the concierge's typed answer.
type Recommendation struct {
	SKU      string  `json:"sku"`
	Name     string  `json:"name"`
	PriceUSD float64 `json:"price_usd"`
	Why      string  `json:"why" jsonschema:"one sentence"`
}

// Concierge recommends a product and answers with a Recommendation. Its
// run shows: a model attempt that fails and is retried, a reasoning
// part, tool arguments that arrive fenced and are repaired, a tool
// imported from an MCP server, a step whose retry fails too, so that the
// backup model answers it, a result cut at the tool's cap, WARN and ERROR
// log lines, and a last step that goes to the backup model at once
// because the first one refuses it.
func Concierge(ctx context.Context, speed Speed) (*core.Agent, error) {
	inventory, err := inventoryTools(ctx, speed)
	if err != nil {
		return nil, err
	}
	submit := Calls(900*time.Millisecond, 1480, 96, Tool("submit_output",
		`{"sku":"DRP-02","name":"Ceramic Dripper Set","price_usd":58.00,"why":"A hand-glazed dripper with a matching carafe, well reviewed and under budget."}`))
	steps := []Beat{
		Calls(800*time.Millisecond, 512, 61, Tool("inventory_search", "```json\n{\"query\":\"pour-over\",\"max_price_usd\":80}\n```")).
			Thinking("Pour-over means drippers, kettles and filters. The budget rules out the grinder bundles; search the catalog first.").
			Flaky(),
		Calls(700*time.Millisecond, 884, 38, Tool("product_reviews", `{"sku":"DRP-02"}`)),
	}
	primary := NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}, speed, map[string][]Beat{
		AskGift: {steps[0],
			Fail(900*time.Millisecond, &APIError{StatusCode: 503, Message: "openai: the model is overloaded, try again later"}),
			Fail(1500*time.Millisecond, &APIError{StatusCode: 400, Message: "openai: this model's rate limit tier does not allow structured output"})},
	})
	backup := NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o"}, speed, map[string][]Beat{
		AskGift: append(steps[:2:2], submit),
	})
	opts := []core.Option{
		core.Name("concierge"),
		core.Instructions("You recommend one product from the catalog and answer with a Recommendation."),
		core.Output[Recommendation](),
		// The first model's failed attempts are retried once; what still
		// fails goes to the backup model. Fenced or cut arguments are
		// repaired before a tool sees them.
		core.WrapModel(mw.Fallback(backup), mw.Retry(mw.MaxRetries(1), mw.BaseDelay(0)), mw.RepairJSON()),
		Slow(speed, 500*time.Millisecond, "product_reviews", "Customer reviews of a product.", productReviews, core.MaxResultBytes(240), core.NoApproval()),
	}
	for _, t := range inventory {
		opts = append(opts, t)
	}
	return core.New(primary, opts...), nil
}

func productReviews(ctx context.Context, in struct {
	SKU string `json:"sku"`
}) (string, error) {
	slog.WarnContext(ctx, "reviews service answered slowly", "sku", in.SKU, "took_ms", 2140)
	slog.ErrorContext(ctx, "review translation failed; returning the originals", "sku", in.SKU, "lang", "pt")
	review := `{"stars":5,"text":"Bought it as a gift. The glaze is beautiful, the carafe pours cleanly and the filters are a standard size."}`
	return "[" + strings.Repeat(review+",", 11) + review + "]", nil
}

// inventoryTools imports the tools of the store's inventory service: an
// MCP server, here inside the build.
func inventoryTools(ctx context.Context, speed Speed) ([]*core.ToolDef, error) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "inventory-service", Version: "1.4.0"}, nil)
	srv.AddTool(&sdk.Tool{Name: "search", Description: "Search the catalog by text and price.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"max_price_usd":{"type":"number"}},"required":["query"]}`)},
		func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			if err := speed.Sleep(ctx, 650*time.Millisecond); err != nil {
				return nil, err
			}
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{
				Text: `[{"sku":"DRP-02","name":"Ceramic Dripper Set","price_usd":58.00},{"sku":"KET-GSN-09","name":"Gooseneck Kettle 0.9 L","price_usd":74.00}]`}}}, nil
		})
	st, ct := sdk.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, st) }()
	sess, err := sdk.NewClient(&sdk.Implementation{Name: "weftbase-demo", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		return nil, err
	}
	return mcp.Tools(ctx, sess, mcp.Server("inventory"), mcp.Transport("memory"), mcp.Prefix("inventory_"), mcp.Policy(core.NoApproval()))
}

// Reports builds a report slowly. Its build serves it one run at a time
// (worker.Concurrency), so a second request waits in the queue.
func Reports(speed Speed) *core.Agent {
	build := core.Tool("build_report", "Build the monthly sales report.", func(ctx context.Context, _ struct {
		Month string `json:"month"`
	}) (string, error) {
		// At least a second whatever the speed: long enough to see the
		// run behind it queued.
		if err := Speed(1).Sleep(ctx, max(time.Duration(float64(3*time.Second)*float64(speed)), 1200*time.Millisecond)); err != nil {
			return "", err
		}
		return `{"orders":1284,"revenue_usd":96412.50,"refunds_usd":1873.00}`, nil
	}, core.NoApproval())
	return core.New(NewModel(core.ModelInfo{Provider: "google", Name: "gemini-2.5-flash"}, speed, map[string][]Beat{
		AskReport: {
			Calls(500*time.Millisecond, 240, 22, Tool("build_report", `{"month":"2026-10"}`)),
			Say(900*time.Millisecond, 410, 64, "October: 1,284 orders, $96,412.50 in revenue, $1,873.00 refunded."),
		},
	}), core.Name("reports"), core.Instructions("You report on the store's sales. Amounts are in USD."), build)
}

// Payouts pays suppliers; every payout needs a person. The demo gives
// its approvals a short expiry (weftbase.AgentApprovalExpiry).
func Payouts(speed Speed) *core.Agent {
	send := Slow(speed, 700*time.Millisecond, "send_payout", "Send money to a supplier.", func(context.Context, struct {
		Supplier  string  `json:"supplier"`
		AmountUSD float64 `json:"amount_usd"`
	}) (string, error) {
		return `{"state":"sent"}`, nil
	}, core.RequireApproval())
	return core.New(NewModel(core.ModelInfo{Provider: "anthropic", Name: "claude-haiku-4-5"}, speed, map[string][]Beat{
		AskPayout: {
			Calls(700*time.Millisecond, 310, 41, Tool("send_payout", `{"supplier":"Kiln & Co.","amount_usd":1250.00}`)),
			Say(800*time.Millisecond, 450, 30, "Sent: $1,250.00 to Kiln & Co.").
				OrDenied("Nobody approved the payout in time, so nothing was sent to Kiln & Co."),
		},
	}), core.Name("payouts"), core.Instructions("You pay the store's suppliers. Every payout needs a person's approval. Amounts are in USD."), send)
}
