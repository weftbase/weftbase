package shop

// The agents behind the store: Warehouse restocks it, Labels prints its
// shipping labels, Stocktake counts its shelves.

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
)

const (
	AskRestock    = "Restock the red kettle: 40 pieces, delivered on Thursday if you can."
	AskRestockPan = "Do the same for the cast iron pan."
	AskCourier    = "Pay the courier's October invoice, $86.40."
	AskOrder      = "Order 40 red kettles from Kiln & Co."
	AskQuotes     = "Ask all eight suppliers what 40 red kettles would cost."
	AskQuoteMore  = "And for 60 of them at Northfold Ware?"
	AskLabels     = "Print the shipping labels for today's orders."
	AskStocktake  = "Count every shelf of the warehouse."
)

// Warehouse restocks the store. Its runs show a tool that fails in the
// middle of a turn, a turn that ends on a model error after steps that
// worked, a call that did not answer in time, so that nobody knows
// whether it took effect, and eight subagents at work at once. The demo
// gives its approvals an end (weftbase.AgentApprovalExpiry).
func Warehouse(speed Speed) *core.Agent {
	quotes := []struct {
		supplier, usd string
		takes         time.Duration
	}{
		{"Kiln & Co.", "1,520.00", 900}, {"Harbor Kettles", "1,610.00", 1400}, {"Northfold Ware", "1,480.00", 2100}, {"Copper Lane", "1,720.00", 700},
		{"Stillwater Goods", "1,555.00", 1700}, {"Maple & Iron", "1,590.00", 1100}, {"Blue Anchor Supply", "1,640.00", 2600}, {"Tin Roof Trading", "1,505.00", 1300},
	}
	ask := make([]wefttest.Call, len(quotes))
	suppliers := map[string][]Beat{}
	for i, q := range quotes {
		prompt := "Price of 40 red kettles at " + q.supplier
		args, _ := json.Marshal(map[string]string{"prompt": prompt})
		ask[i] = Tool("ask_supplier", string(args))
		suppliers[prompt] = []Beat{
			Calls(q.takes*time.Millisecond, 130, 20, Tool("read_price_list", fmt.Sprintf(`{"supplier":%q}`, q.supplier))),
			Say(500*time.Millisecond, 210, 18, q.supplier+" asks $"+q.usd+" for 40 red kettles."),
		}
	}
	const more = "Price of 60 red kettles at Northfold Ware"
	suppliers[more] = []Beat{Say(900*time.Millisecond, 140, 18, "Northfold Ware asks $2,130.00 for 60 red kettles.")}
	supplier := core.New(NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}, speed, suppliers),
		core.Name("supplier-quotes"),
		core.Instructions("You find one supplier's price."),
		Slow(speed, 400*time.Millisecond, "read_price_list", "A supplier's price list.", func(context.Context, struct {
			Supplier string `json:"supplier"`
		}) (string, error) {
			return `{"valid_until":"2026-12-31"}`, nil
		}, core.Idempotent(), core.NoApproval()))

	return core.New(NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o"}, speed, map[string][]Beat{
		AskRestock: {
			Calls(700*time.Millisecond, 420, 24, Tool("read_stock", `{"sku":"KET-RED-17"}`)),
			Calls(700*time.Millisecond, 510, 30, Tool("supplier_price", `{"sku":"KET-RED-17","quantity":40}`)),
			Calls(600*time.Millisecond, 600, 22, Tool("book_dock", `{"day":"2026-11-05"}`)),
			Calls(800*time.Millisecond, 690, 22, Tool("book_dock", `{"day":"2026-11-09"}`)),
			Say(900*time.Millisecond, 760, 46, "The 40 red kettles arrive on Monday, 9 November. Thursday was not possible: the dock has no free slot that day."),
		},
		AskRestockPan: {
			Calls(700*time.Millisecond, 860, 24, Tool("read_stock", `{"sku":"PAN-IRN-28"}`)),
			Calls(700*time.Millisecond, 950, 30, Tool("supplier_price", `{"sku":"PAN-IRN-28","quantity":40}`)),
			Fail(1800*time.Millisecond, &APIError{StatusCode: 500, Message: "openai: the server had an error while processing your request"}),
		},
		AskCourier: {
			Calls(700*time.Millisecond, 430, 34, Tool("pay_invoice", `{"payee":"Fennel Couriers","amount_usd":86.40}`)),
			Say(900*time.Millisecond, 560, 40, "The bank did not answer in time, so I cannot tell whether the $86.40 was paid. Please check the account before paying it again."),
		},
		AskOrder: {
			Calls(900*time.Millisecond, 440, 40, Tool("place_order", `{"supplier":"Kiln & Co.","sku":"KET-RED-17","quantity":40,"total_usd":1520.00}`)),
			Say(800*time.Millisecond, 560, 24, "Ordered: 40 red kettles from Kiln & Co. for $1,520.00.").
				OrDenied("Nobody approved the order, so nothing was ordered."),
		},
		AskQuotes: {
			Calls(1200*time.Millisecond, 450, 260, ask...),
			Say(1100*time.Millisecond, 980, 44, "Northfold Ware is the cheapest at $1,480.00, then Tin Roof Trading at $1,505.00 and Kiln & Co. at $1,520.00."),
		},
		AskQuoteMore: {
			Calls(700*time.Millisecond, 1060, 30, Tool("ask_supplier", `{"prompt":"`+more+`"}`)),
			Say(700*time.Millisecond, 1130, 20, "60 red kettles cost $2,130.00 there, $35.50 each."),
		},
	}),
		core.Name("warehouse"),
		core.Instructions("You keep the store's warehouse stocked. Amounts are in USD."),
		core.Parallelism(len(quotes)),
		Slow(speed, 300*time.Millisecond, "read_stock", "Stock of a product by SKU.", func(_ context.Context, in struct {
			SKU string `json:"sku"`
		}) (string, error) {
			return fmt.Sprintf(`{"sku":%q,"in_stock":3}`, in.SKU), nil
		}, core.Idempotent(), core.NoApproval()),
		Slow(speed, 500*time.Millisecond, "supplier_price", "The usual supplier's price for a product.", func(_ context.Context, in struct {
			SKU      string `json:"sku"`
			Quantity int    `json:"quantity"`
		}) (string, error) {
			return fmt.Sprintf(`{"sku":%q,"quantity":%d,"supplier":"Kiln & Co.","each_usd":38.00}`, in.SKU, in.Quantity), nil
		}, core.Idempotent(), core.NoApproval()),
		Slow(speed, 600*time.Millisecond, "book_dock", "Book the loading dock for a day.", bookDock, core.NoApproval()),
		core.Tool("pay_invoice", "Pay an invoice from the store's account.", payInvoice, core.Timeout(2*time.Second), core.RequireApproval()),
		Slow(speed, 700*time.Millisecond, "place_order", "Order goods from a supplier.", func(context.Context, struct {
			Supplier string  `json:"supplier"`
			SKU      string  `json:"sku"`
			Quantity int     `json:"quantity"`
			TotalUSD float64 `json:"total_usd"`
		}) (string, error) {
			return `{"state":"ordered"}`, nil
		}, core.RequireApproval()),
		core.Subagent("ask_supplier", "Ask one supplier for a price.", supplier, core.NoApproval()),
	)
}

func bookDock(ctx context.Context, in struct {
	Day string `json:"day"`
}) (string, error) {
	if in.Day == "2026-11-05" {
		slog.WarnContext(ctx, "no free slot", "day", in.Day)
		return "", &core.ToolError{Code: "DOCK_FULL", Message: "no free slot on " + in.Day + "; the next one is on 2026-11-09"}
	}
	return fmt.Sprintf(`{"day":%q,"slot":"08:30"}`, in.Day), nil
}

// payInvoice is a payment whose bank never answers.
func payInvoice(ctx context.Context, _ struct {
	Payee     string  `json:"payee"`
	AmountUSD float64 `json:"amount_usd"`
}) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// Labels prints shipping labels until its process dies: the printer
// driver takes the whole build down while the call runs, as soon as the
// file crash exists (the demo writes it once the node has the traces so
// far: a process that dies sends nothing more).
func Labels(speed Speed, crash string) *core.Agent {
	return core.New(NewModel(core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}, speed, map[string][]Beat{
		AskLabels: {
			Calls(600*time.Millisecond, 310, 18, Tool("orders_to_ship", `{"day":"2026-11-02"}`)),
			Calls(700*time.Millisecond, 420, 30, Tool("print_labels", `{"orders":["1042","1077","1090"]}`)),
		},
	}),
		core.Name("labels"),
		core.Instructions("You print the store's shipping labels."),
		Slow(speed, 400*time.Millisecond, "orders_to_ship", "The orders to ship on a day.", func(context.Context, struct {
			Day string `json:"day"`
		}) (string, error) {
			return `["1042","1077","1090"]`, nil
		}, core.Idempotent(), core.NoApproval()),
		core.Tool("print_labels", "Print the labels of some orders.", func(ctx context.Context, in struct {
			Orders []string `json:"orders"`
		}) (string, error) {
			slog.InfoContext(ctx, "printing", "labels", len(in.Orders))
			for {
				if _, err := os.Stat(crash); err == nil {
					os.Exit(1)
				}
				if err := Speed(1).Sleep(ctx, 50*time.Millisecond); err != nil {
					return "", err
				}
			}
		}, core.NoApproval()),
	)
}

// Stocktake counts the warehouse one shelf a step, and answers in one
// step more.
func Stocktake(shelves int) *core.Agent {
	return core.New(shelfCounter{shelves},
		core.Name("stocktake"),
		core.Instructions("You count the warehouse, one shelf after the other."),
		core.MaxSteps(shelves+1),
		core.Tool("count_shelf", "Count the pieces on a shelf.", func(_ context.Context, in shelf) (shelf, error) {
			return shelf{Shelf: in.Shelf, Pieces: in.Shelf * 7 % 23}, nil
		}, core.Idempotent(), core.NoApproval()),
	)
}

type shelf struct {
	Shelf  int `json:"shelf"`
	Pieces int `json:"pieces,omitempty"`
}

// shelfCounter asks for the shelf after the last one counted. It reads
// that from the newest result, not from the number of its own answers,
// which a compaction takes away.
type shelfCounter struct{ shelves int }

func (shelfCounter) Info() core.ModelInfo {
	return core.ModelInfo{Provider: "openai", Name: "gpt-4o-mini"}
}

func (m shelfCounter) Stream(ctx context.Context, req core.ModelRequest) iter.Seq2[core.ModelEvent, error] {
	var last shelf
	for _, p := range req.Messages[len(req.Messages)-1].Content {
		if r, ok := p.(core.ToolResultPart); ok {
			_ = json.Unmarshal([]byte(r.Content), &last)
		}
	}
	next := wefttest.Say(fmt.Sprintf("All %d shelves are counted.", m.shelves))
	if last.Shelf < m.shelves {
		n := last.Shelf + 1
		next = wefttest.ToolCalls(wefttest.Call{ID: fmt.Sprintf("call_shelf_%d", n), Name: "count_shelf", Args: fmt.Sprintf(`{"shelf":%d}`, n)})
	}
	return func(yield func(core.ModelEvent, error) bool) {
		// Whatever the speed: slow enough for the records of every step
		// to leave the process (its queue drops what it cannot hold).
		if err := Speed(1).Sleep(ctx, 5*time.Millisecond); err != nil {
			yield(nil, err)
			return
		}
		usage := core.Usage{InputTokens: 200 + 40*int64(min(len(req.Messages), 150)), OutputTokens: 12}
		for ev, err := range wefttest.Script(next.WithUsage(usage)).Stream(ctx, req) {
			if !yield(ev, err) {
				return
			}
		}
	}
}
