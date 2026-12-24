// Command demo is Weftbase in one command, with no model provider and
// no key: a node on http://127.0.0.1:7331 over a throwaway data
// directory, the agents of a make-believe kitchenware store, and a
// steady trickle of runs to look at in the Console.
//
//	go run ./examples/demo            # from the repository root
//	go run ./examples/demo -every 0   # the first batch only
//	go run ./examples/demo -large     # and two sessions of some 10,000 steps
//
// The agents (package shop) are programs of their own, as every agent on
// Weftbase is: the demo compiles ./build and the node runs each binary as
// a supervised child process (weftbase.App.Local, which is what
// `weftbase serve --build` calls).
//
// support and refunds are deployed twice each. Both versions serve side
// by side: the label prod is on the first and staging on the second, and
// a run names a label. After the first batch the demo moves support's
// prod label to the second version and back (rollout), while neither
// build stops.
//
// The agents of shop/extras.go and shop/warehouse.go add the less common
// things a run can be, stock.go sends traces that are not weft runs, and
// threads.go and office.go hold conversations kept by weft's thread
// package in this process. A session's title says what it shows.
// Every other run is admitted through the public API (POST /v1/runs), and
// every model is scripted: succeeded runs with parallel tool calls, a
// delegation to a subagent, a run that fails on a tool and one on the
// model, a cancelled run, conversations of several turns, and refunds
// that wait for a person (each parked call is an approval, decided
// through /v1/approvals): some approved, some denied, some left pending
// for you to decide.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/otel"

	"github.com/weftbase/weftbase"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/examples/demo/shop"
)

type config struct {
	addr    string        // where the node listens
	dir     string        // data directory; "" is a temporary one, removed on exit
	speed   float64       // scales the scripted latency (0: none)
	every   time.Duration // a new run this often after the first batch (0: never)
	console string        // a Console dev server to print a second sign-in link for
	pending int           // after the first batch, every Nth refund is left for a person (0: none)
	large   bool          // after the first batch, the two sessions of some 10,000 steps
	before  []scene       // played ahead of the first batch
	serial  bool          // play the scenes one after the other
	in      io.Reader     // Enter on it prints a fresh sign-in link (nil: never)
	out     io.Writer
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "fixtures" { // fixtures.go
		if err := fixturesMain(ctx, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "fixtures:", err)
			os.Exit(1)
		}
		return
	}
	cfg := config{in: os.Stdin, out: os.Stdout}
	// The demo's own flag set: a package it imports (weft's wefttest,
	// for the scripted models) registers a test flag on flag.CommandLine,
	// which -h would otherwise list.
	flags := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	flags.StringVar(&cfg.addr, "addr", "127.0.0.1:7331", "listen `address` (the Console dev server proxies /v1 to :7331)")
	flags.StringVar(&cfg.dir, "data", "", "data `dir`ectory (default: a temporary one, removed on exit)")
	flags.Float64Var(&cfg.speed, "speed", 1, "scale of the scripted latency: 1 is realistic, 0 is none")
	flags.DurationVar(&cfg.every, "every", 4*time.Second, "start a new run this often after the first batch (0: never)")
	flags.StringVar(&cfg.console, "console", "http://localhost:3000", "also print a sign-in link for a Console dev server at this `url` (\"\": none)")
	flags.IntVar(&cfg.pending, "pending-every", 0, "after the first batch, leave every `n`th refund pending for you to decide (0: decide them all)")
	flags.BoolVar(&cfg.large, "large", false, "after the first batch, also play one run and one turn of some 10,000 steps each (minutes)")
	_ = flags.Parse(os.Args[1:])

	if err := run(ctx, cfg, nil); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}

// run serves the demo until ctx ends. ready, when given, is called once
// the first batch of runs has played.
func run(ctx context.Context, cfg config, ready func(url, key string)) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(cfg.out, "demo: "+format+"\n", args...) }
	speed := shop.Speed(cfg.speed)

	dir := cfg.dir
	if dir == "" {
		tmp, err := os.MkdirTemp("", "weftbase-demo-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		dir = tmp
	}

	// The builds: another release is another binary, another digest and
	// another version.
	say("building the agents…")
	builds := []*build{{agents: "support", release: 1}, {agents: "support", release: 2},
		{agents: "refunds", release: 1}, {agents: "refunds", release: 2}, {agents: "extras", release: 1}, {agents: "labels", release: 1}}
	for _, b := range builds {
		if err := b.compile(ctx, dir); err != nil {
			return err
		}
	}

	// The node: the kernel behind one listener. The key is the secret
	// API key of the default project (what `weftbase dev` keeps in
	// <data>/bootstrap.key).
	key := newKey()
	logger := slog.New(slog.NewTextHandler(cfg.out, &slog.HandlerOptions{Level: slog.LevelWarn}))
	app, err := weftbase.New(weftbase.DataDir(dir), weftbase.BootstrapKey(key), weftbase.Logger(logger),
		// A payout nobody decides is denied after a few seconds, a
		// warehouse order after a quarter of an hour (the other agents'
		// approvals wait for as long as it takes).
		weftbase.AgentApprovalExpiry("payouts", max(time.Duration(float64(6*time.Second)*cfg.speed), 400*time.Millisecond)),
		weftbase.AgentApprovalExpiry("warehouse", 15*time.Minute),
		weftbase.TimerPoll(100*time.Millisecond))
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		_ = app.Shutdown(context.Background())
		return fmt.Errorf("%w (is `weftbase dev` or another demo running?)", err)
	}
	base := "http://" + ln.Addr().String()
	app.Serving(base)
	srv := &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	go func() { _ = app.Run(context.Background()) }()

	// This process has runs of its own (threads.go, office.go): they
	// report to the node like any app's, traces and log lines over OTLP.
	flush := exporter.Install(exporter.Remote(base, key), otel.Service("weftbase-demo"), otel.Slog(), otel.NoEnv())

	// The stop, in the order that loses nothing: this process sends what
	// is left of its traces, then the node ends the builds, which send
	// theirs, all to a node that still answers; its server goes last.
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		flush()
		if err := app.Shutdown(sctx); err != nil {
			say("shutdown: %v", err)
		}
		_ = srv.Close()
	}()

	// Deploy them. The node keeps its own copy of each binary.
	crash := filepath.Join(dir, "crash")
	_ = os.Remove(crash) // an earlier demo's, in a directory that is kept
	versions := map[string][]string{}
	for _, b := range builds {
		vs, err := app.Local(b.path,
			weftbase.LocalEnv("DEMO_SPEED="+strconv.FormatFloat(cfg.speed, 'f', -1, 64), "DEMO_CRASH="+crash),
			weftbase.LocalOutput(cfg.out))
		if err != nil {
			return err
		}
		_ = os.Remove(b.path)
		if b.agents == "support" || b.agents == "refunds" { // deployed twice
			versions[b.agents] = append(versions[b.agents], vs[0].ID)
		}
	}

	// Labels: the first release is prod, the second is staging.
	c := client{base: base, key: key, crash: crash}
	for agent, vs := range versions {
		for i, label := range []string{"prod", "staging"} {
			if err := c.post(ctx, "/v1/agents/"+agent+"/labels/"+label, map[string]any{"version": vs[i], "reason": "demo setup"}, nil); err != nil {
				return err
			}
		}
	}

	say("serving %s (data in %s)", base, dir)
	say("API key: %s", key)
	// A sign-in link works once and for 15 minutes; a session lasts 12 h
	// from its last use. A fresh link comes from the running node:
	// POST /v1/auth/links, which is what `weftbase signin` calls.
	links := func() error {
		for _, origin := range []string{base, cfg.console} {
			if origin == "" {
				continue
			}
			var link struct {
				Link string `json:"link"`
			}
			if err := c.post(ctx, "/v1/auth/links", map[string]string{"origin": origin}, &link); err != nil {
				return err
			}
			say("sign in to the Console: %s (one use, 15 min)", link.Link)
		}
		return nil
	}
	if err := links(); err != nil {
		return err
	}
	if cfg.in != nil {
		say("press Enter for a fresh sign-in link (or: weftbase signin --url %s --token <the API key>)", base)
		go func() {
			for sc := bufio.NewScanner(cfg.in); sc.Scan(); {
				if err := links(); err != nil {
					return
				}
			}
		}()
	}

	say("playing the first batch of runs…")
	if err := c.playAll(ctx, speed, append(slices.Clone(cfg.before), firstBatch(base, key)...), cfg.serial); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if err := c.rollout(ctx, speed, versions["support"], say); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if cfg.large {
		say("playing one run and one turn of some 10,000 steps, for some minutes…")
		start := time.Now()
		// One after the other: both at once is more than the node stores
		// as it comes, and the traces that must wait are dropped.
		if err := c.playAll(ctx, speed, largeBatch(), true); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		say("the two long ones took %s", time.Since(start).Round(time.Second))
	}
	if cfg.every > 0 {
		say("first batch done; a new run every %s (Ctrl-C to stop)", cfg.every)
	} else {
		say("first batch done (Ctrl-C to stop)")
	}
	if ready != nil {
		ready(base, key)
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	refunds := 0
	if cfg.every > 0 {
		tick := time.NewTicker(cfg.every)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
				s := steady[i%len(steady)]
				if s.agent == "refunds" && s.then != "" && cfg.pending > 0 {
					if refunds++; refunds%cfg.pending == 0 {
						s.then = "leave pending"
					}
				}
				wg.Go(func() {
					if err := c.play(ctx, speed, s); err != nil && ctx.Err() == nil {
						say("%v", err)
					}
				})
			}
		}
	}
	<-ctx.Done()
	return nil
}

// ── What gets played ─────────────────────────────────────────────────

// scene is one conversation: an agent, the version to run ("" is the
// prod label), the user's messages (each one is a run; a title or more
// than one makes a session), and what happens when a run waits for a
// person: "approve", "deny", "leave pending", "expire" (nobody decides: the
// node denies it when the agent's approval expiry passes), "cancel" (the
// last run is cancelled while it runs), or "crash" (the labels build dies
// while it runs the message's second step). A scene can also be a function
// of its own (do).
type scene struct {
	title   string
	agent   string
	version string
	upgrade string // the version from the second message on ("": the same)
	prompts []string
	then    string
	meta    map[string]string // run metadata (identity: a public id, the page it came from)
	do      func(ctx context.Context, speed shop.Speed) error
}

func firstBatch(base, key string) []scene {
	return []scene{
		{agent: "support", prompts: []string{shop.AskTracking}},
		{agent: "support", version: "label:staging", prompts: []string{shop.AskStock}},
		{agent: "support", prompts: []string{shop.AskCharge}},  // delegates to the billing subagent
		{agent: "support", prompts: []string{shop.AskInvoice}}, // the subagent's run fails; the parent carries on
		{agent: "support", prompts: []string{shop.AskAddress}}, // fails: the tool keeps erroring
		{agent: "support", prompts: []string{shop.AskOutage}},  // fails: the model call errors
		{agent: "support", prompts: []string{shop.AskExport}, then: "cancel"},
		{agent: "support", prompts: []string{shop.AskTracking, shop.AskReturn, shop.AskThanks}},
		{agent: "support", version: "label:staging", prompts: []string{shop.AskStock, shop.AskThanks}},
		{agent: "refunds", prompts: []string{shop.AskRefund}, then: "approve"},
		{agent: "refunds", prompts: []string{shop.AskRefund90}, then: "deny"},
		{agent: "refunds", prompts: []string{shop.AskRefund, shop.AskThanks}, then: "approve"}, // a conversation that waits on a person
		{agent: "refunds", prompts: []string{shop.AskClose}, then: "approve"},                  // waits twice: two approvals in a row
		{agent: "refunds", version: "label:staging", prompts: []string{shop.AskRefund77}, then: "leave pending"},
		// shop/extras.go
		{agent: "concierge", prompts: []string{shop.AskGift},
			title: "Coffee gift: the first model kept failing, another one answered",
			meta:  map[string]string{"weft.session.public_id": "pub_gift_4471", "weft.page_url": "https://shop.example/gifts/coffee"}},
		{agent: "reports", prompts: []string{shop.AskReport}},
		{agent: "reports", prompts: []string{shop.AskReport}}, // queued behind the first
		{agent: "payouts", prompts: []string{shop.AskPayout}, then: "expire"},
		{do: func(ctx context.Context, speed shop.Speed) error { return sendStockTraces(ctx, speed, base, key) }},
		// shop/warehouse.go
		{agent: "warehouse", prompts: []string{shop.AskRestock, shop.AskRestockPan},
			title: "Restocking two products: one step failed, then the whole second request"},
		{agent: "warehouse", prompts: []string{shop.AskCourier}, then: "approve", title: "Courier invoice: the bank did not answer, it may have been paid"},
		{agent: "warehouse", prompts: []string{shop.AskQuotes, shop.AskQuoteMore}, title: "Eight suppliers asked for a price at the same time"},
		{agent: "warehouse", prompts: []string{shop.AskOrder}, then: "leave pending", title: "Kettle order: needs an answer within 15 minutes"},
		{agent: "labels", prompts: []string{shop.AskLabels}, then: "crash", title: "Shipping labels: the worker was lost while printing"},
		{agent: "refunds", prompts: []string{shop.AskBoth}, then: "leave pending", title: "Two refunds in one message, both wait for a yes"},
		{agent: "refunds", prompts: []string{shop.AskThree}, then: "deny", title: "Three refunds in one message, all refused"},
		{agent: "refunds", prompts: []string{shop.AskPolicy, shop.AskCredit}, upgrade: "label:staging", then: "approve",
			title: "Store credit: a newer version of the agent took over"},
		// threads.go
		{do: deskSession},
		// office.go
		{do: func(ctx context.Context, speed shop.Speed) error { return officeSessions(ctx, speed, base, key) }},
	}
}

// largeBatch is what -large adds: some 10,000 steps as one run, and as
// one turn of a session an app keeps, where each step is a run.
func largeBatch() []scene {
	return []scene{
		{agent: "stocktake", prompts: []string{shop.AskStocktake}, title: "Stocktake of 9,999 shelves, in one run"},
		{do: stocktakeSession},
	}
}

// steady is the rotation played after the first batch.
var steady = []scene{
	{agent: "support", prompts: []string{shop.AskTracking}},
	{agent: "refunds", prompts: []string{shop.AskRefund}, then: "approve"},
	{agent: "support", version: "label:staging", prompts: []string{shop.AskStock}},
	{agent: "support", prompts: []string{shop.AskCharge}},
	{agent: "support", prompts: []string{shop.AskAddress}},
	{agent: "support", prompts: []string{shop.AskTracking, shop.AskReturn}},
	{agent: "refunds", version: "label:staging", prompts: []string{shop.AskRefund77}, then: "deny"},
	{agent: "support", prompts: []string{shop.AskOutage}},
	{agent: "support", prompts: []string{shop.AskExport}, then: "cancel"},
	{agent: "concierge", prompts: []string{shop.AskGift}, meta: map[string]string{"weft.page_url": "https://shop.example/gifts/coffee"}},
	{agent: "refunds", prompts: []string{shop.AskClose}, then: "approve"},
	{agent: "support", prompts: []string{shop.AskInvoice}},
	{agent: "reports", prompts: []string{shop.AskReport}},
	{agent: "payouts", prompts: []string{shop.AskPayout}, then: "expire"},
}

// ── Playing a scene over /v1 ─────────────────────────────────────────

type client struct {
	base, key string
	crash     string // the file that ends the labels build once it exists
}

// runStatus is the part of a run's status (GET /v1/runs/{id}/status)
// the demo reads.
type runStatus struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	ResumedBy string `json:"resumed_by"`
}

func (c client) playAll(ctx context.Context, speed shop.Speed, scenes []scene, serial bool) error {
	errs := make([]error, len(scenes))
	var wg sync.WaitGroup
	for i, s := range scenes {
		wg.Go(func() { errs[i] = c.play(ctx, speed, s) })
		if serial {
			wg.Wait()
		}
	}
	wg.Wait()
	return errors.Join(errs...)
}

// rollout moves an agent's live label: prod goes from the first of two
// versions to the second, a customer is answered, and prod goes back.
// Both versions are being served, so nothing is started or stopped, and a
// run that names a version or another label does not notice.
func (c client) rollout(ctx context.Context, speed shop.Speed, versions []string, say func(string, ...any)) error {
	for i, step := range []struct{ from, to, why string }{
		{versions[0], versions[1], "roll out the hand-off tool"},
		{versions[1], versions[0], "roll back"},
	} {
		// expected: refused with 409 if somebody else moved it first.
		if err := c.post(ctx, "/v1/agents/support/labels/prod", map[string]any{"version": step.to, "expected": step.from, "reason": step.why}, nil); err != nil {
			return err
		}
		say("support: the label prod is on version #%d (%s)", 2-i, step.why)
		if err := c.play(ctx, speed, scene{agent: "support", prompts: []string{shop.AskTracking}}); err != nil {
			return err
		}
	}
	return nil
}

// play runs a scene's messages one after the other. The messages of a
// session share its id (the weft.session.id metadata key), and each run
// gets the conversation so far as its input.
func (c client) play(ctx context.Context, speed shop.Speed, s scene) error {
	if s.do != nil {
		return s.do(ctx, speed)
	}
	var session string
	if s.title != "" || len(s.prompts) > 1 {
		session = "ses_" + newID()
	}
	var history []core.Message
	for turn, prompt := range s.prompts {
		history = append(history, core.User(prompt))
		meta := map[string]string{}
		for k, v := range s.meta {
			meta[k] = v
		}
		if session != "" {
			meta["weft.session.id"], meta["weft.turn"] = session, strconv.Itoa(turn+1)
		}
		if s.title != "" {
			meta["weft.session.title"] = s.title
		}
		version := s.version
		if turn > 0 && s.upgrade != "" {
			version = s.upgrade
		}
		var run runStatus
		if err := c.post(ctx, "/v1/runs", map[string]any{"agent": s.agent, "version": version,
			"input": map[string]any{"messages": history}, "metadata": meta}, &run); err != nil {
			return err
		}
		if s.then == "cancel" && turn == len(s.prompts)-1 {
			if _, err := c.wait(ctx, run.ID, "running"); err != nil {
				return err
			}
			pause(ctx, speed, 2500*time.Millisecond)
			return c.post(ctx, "/v1/runs/"+run.ID+"/cancel", map[string]any{"reason": "the customer closed the chat"}, nil)
		}
		if s.then == "crash" {
			if err := c.reported(ctx, run.ID); err != nil {
				return err
			}
			if err := os.WriteFile(c.crash, nil, 0o600); err != nil {
				return err
			}
		}
		// A run that waits for a person is parked: each call it waits
		// on is an approval. Deciding the last one resumes the run as a
		// new run on the same AgentVersion, which may park again.
		for id := run.ID; ; {
			done, err := c.wait(ctx, id, "succeeded", "failed", "cancelled", "parked")
			if err != nil {
				return err
			}
			if done.Status != "parked" {
				break
			}
			if id, err = c.decide(ctx, speed, id, s.then); err != nil || id == "" {
				return err
			}
		}
		history = append(history, core.Assistant(shop.Reply(prompt)))
	}
	return nil
}

// decide answers a parked run's approvals as the scene says, and
// returns the run that resumes it ("" when the run is left waiting).
func (c client) decide(ctx context.Context, speed shop.Speed, runID, then string) (string, error) {
	switch then {
	case "leave pending":
		return "", nil
	case "expire":
		// Nobody decides. The node denies the calls once the agent's
		// approval expiry passes, and resumes the run.
		for {
			var run runStatus
			if err := c.get(ctx, "/v1/runs/"+runID+"/status", &run); err != nil || run.ResumedBy != "" {
				return run.ResumedBy, err
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	pause(ctx, speed, 5*time.Second)
	var inbox struct {
		Approvals []struct {
			ID         string `json:"id"`
			ArgsSHA256 string `json:"args_sha256"`
		} `json:"approvals"`
	}
	if err := c.get(ctx, "/v1/approvals?status=pending&run="+runID, &inbox); err != nil {
		return "", err
	}
	var decided struct {
		ResumedBy string `json:"resumed_by"`
	}
	for _, a := range inbox.Approvals {
		// args_sha256 binds the decision to the arguments shown.
		decision := map[string]any{"decision": then, "args_sha256": a.ArgsSHA256}
		if then == "deny" {
			decision["reason"] = "outside the 30-day refund window"
		}
		if err := c.post(ctx, "/v1/approvals/"+a.ID+"/decision", decision, &decided); err != nil {
			return "", err
		}
	}
	return decided.ResumedBy, nil
}

// reported waits until the node has what a run's second step sent before
// its tool call ends: the model's answer and the call.
func (c client) reported(ctx context.Context, id string) error {
	for {
		var step struct {
			Attempts []struct {
				Outcome string `json:"outcome"`
			} `json:"attempts"`
			ToolCalls []any `json:"tool_calls"`
		}
		// Not found until its first record is in.
		if err := c.get(ctx, "/v1/runs/"+id+"/steps/1", &step); err == nil &&
			len(step.ToolCalls) == 1 && len(step.Attempts) == 1 && step.Attempts[0].Outcome == "ok" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// wait polls a run's status until it is one of want.
func (c client) wait(ctx context.Context, id string, want ...string) (runStatus, error) {
	for {
		var run runStatus
		if err := c.get(ctx, "/v1/runs/"+id+"/status", &run); err != nil {
			return run, err
		}
		for _, w := range want {
			if run.Status == w {
				return run, nil
			}
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (c client) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, "GET", path, nil, out)
}

func (c client) post(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, "POST", path, body, out)
}

func (c client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// ── Small helpers ────────────────────────────────────────────────────

// build is one release of some agents, as one binary.
type build struct {
	agents  string // what ./build serves: support, refunds, extras or labels
	release int
	path    string
}

// compile builds ./build under dir.
func (b *build) compile(ctx context.Context, dir string) error {
	b.path = filepath.Join(dir, "bin", fmt.Sprintf("%s-r%d", b.agents, b.release))
	cmd := exec.CommandContext(ctx, "go", "build", "-o", b.path,
		"-ldflags", fmt.Sprintf("-s -w -X main.agents=%s -X main.release=%d", b.agents, b.release),
		"github.com/weftbase/weftbase/examples/demo/build")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("building the %s agents (run the demo from inside the weftbase repository, with the go tool on PATH): %w\n%s", b.agents, err, out)
	}
	return nil
}

func pause(ctx context.Context, speed shop.Speed, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(time.Duration(float64(d) * float64(speed))):
	}
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

func newKey() string { return "wb_sk_test_" + randomString(20) }
func newID() string  { return randomString(10) }
