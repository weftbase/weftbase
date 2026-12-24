package main

// The Console's test fixtures: real answers of /v1 over the demo's runs.
//
//	go run ./examples/demo fixtures          # retake them (make console-fixtures)
//	go run ./examples/demo fixtures -check   # fail when they and /v1 differ
//
// It plays the demo's first batch one scene after the other, after a few
// conversations only the Console's tests need, on a node of its own, and
// writes one file per entry of fixtureTable. Two takes agree in every
// byte except the times and durations: ids are numbered in the order
// they first appear, over all the files, so a file still names the run
// another one holds.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weftbase/examples/demo/shop"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

const (
	fixtureDir = "console/app/src/test/fixtures"
	goldenDir  = "api/http/v1/testdata/v1"
)

// source is where a fixture comes from: a golden of the server's tests
// it is a copy of, or a route read when the play is over.
type source struct {
	golden string
	route  func(p *played) string
}

func golden(name string) source { return source{golden: name + ".golden.json"} }

func route(path string) source { return source{route: func(*played) string { return path }} }

// fixtureTable is every file of fixtureDir and its source.
var fixtureTable = map[string]source{
	"compare-diff-replay.json":    golden("diff-replay"),
	"events-ok.json":              golden("events-ok"),
	"meta.json":                   golden("meta"),
	"run-children-holes.json":     golden("run-children-holes"),
	"run-fail.json":               golden("run-fail"),
	"runs.json":                   golden("runs"),
	"search.json":                 golden("search"),
	"session-orders.json":         golden("session-orders"),
	"session-timeline.json":       golden("session-timeline"),
	"sessions.json":               golden("sessions"),
	"settings-pricing.json":       golden("settings-pricing"),
	"spans-sub.json":              golden("spans-sub"),
	"spans-tree.json":             golden("spans-tree"),
	"stats-tool.json":             golden("stats-tool"),
	"stats-total.json":            golden("stats-total"),
	"step-1.json":                 golden("step-1"),
	"trace.json":                  golden("trace"),
	"traces.json":                 golden("traces"),
	"transcript-as-of-step.json":  golden("transcript-as-of-step"),
	"agent-detail.json":           route("/v1/agents/support"),
	"agents-summary.json":         route("/v1/agents?include=summary"),
	"approvals.json":              route("/v1/approvals"),
	"runs-chains.json":            route("/v1/runs?limit=100"),
	"runs-outcomes.json":          route("/v1/runs?stopped_by=parked"), // the runs that waited for a person
	"sessions-demo.json":          route("/v1/sessions"),
	"stats-agent-outcomes.json":   route("/v1/stats?by=agent&buckets=4"),
	"tools.json":                  route("/v1/tools"),
	"session-desk.json":           {route: func(p *played) string { return p.session("desk", deskHello, 12, "") }},
	"family-desk.json":            {route: func(p *played) string { return p.session("desk", deskHello, 12, "/family") }},
	"conversation-desk.json":      {route: func(p *played) string { return p.session("desk", deskHello, 12, "/conversation") }},
	"conversation-desk-fork.json": {route: func(p *played) string { return p.session("desk", deskReturn, 2, "/conversation") }},
	"conversation-refunds.json":   {route: func(p *played) string { return p.session("refunds", shop.AskRefund, 2, "/conversation") }},
	"conversation-failed.json":    {route: func(p *played) string { return p.session("support", shop.AskStock, 3, "/conversation") }},
	"conversation-waiting.json":   {route: func(p *played) string { return p.session("refunds", shop.AskThanks, 2, "/conversation") }},
	"conversation-queued.json":    {route: func(p *played) string { return p.queued }},
	"compare-diff-failed.json": {route: func(p *played) string {
		return diff(p.run("support", shop.AskCharge, 0), p.run("support", shop.AskAddress, 0))
	}},
	"compare-diff-same.json": {route: func(p *played) string {
		return diff(p.run("support", shop.AskCharge, 0), p.run("support", shop.AskCharge, 1))
	}},
	"compare-diff-refunds.json": {route: func(p *played) string {
		return diff(p.run("refunds", shop.AskRefund, 0), p.run("refunds", shop.AskRefund90, 0))
	}},
	"compare-diff-resume.json": {route: func(p *played) string {
		return diff(p.resume("refunds", shop.AskRefund), p.resume("refunds", shop.AskRefund90))
	}},
	"compare-spans-support.json": {route: func(p *played) string {
		return "/v1/runs/" + p.run("support", shop.AskCharge, 0) + "/spans?tree=1&chain=1"
	}},
}

// fixtureScenes are played before the first batch: cases the Console's
// tests need and the demo has no reason to show.
var fixtureScenes = []scene{
	{agent: "support", prompts: []string{shop.AskCharge}}, // twice with the first batch's: two runs of one scenario
	{agent: "support", prompts: []string{shop.AskStock, shop.AskAddress, shop.AskThanks}},
	{agent: "refunds", prompts: []string{shop.AskThanks, shop.AskRefund77}, then: "leave pending"},
	{agent: "support", prompts: []string{shop.AskThanks, shop.AskExport}, then: "cancel"},
	{agent: "support", prompts: slices.Repeat([]string{shop.AskThanks}, 24)}, // longer than a page of turns
	{agent: "reports", prompts: []string{shop.AskReport, shop.AskReport}},    // its third turn: playQueued
}

func fixturesMain(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("fixtures", flag.ExitOnError)
	check := flags.Bool("check", false, "write nothing: fail when the files and a new take differ in more than ids, times and durations")
	out := flags.String("out", fixtureDir, "the fixtures' `dir`ectory")
	_ = flags.Parse(args)

	start := time.Now()
	cfg := config{addr: "127.0.0.1:0", speed: 1, before: fixtureScenes, serial: true, out: io.Discard}
	if *check {
		cfg.speed = 0
	}
	files, err := takeFixtures(ctx, cfg)
	if err != nil {
		return err
	}
	if *check {
		err = checkFixtures(*out, files)
	} else {
		err = writeFixtures(*out, files)
	}
	if err == nil {
		fmt.Printf("fixtures: %d files in %s (%s)\n", len(files), *out, time.Since(start).Round(time.Second))
	}
	return err
}

// takeFixtures plays the scenes and reads every fixture.
func takeFixtures(ctx context.Context, cfg config) (map[string][]byte, error) {
	files := map[string][]byte{}
	for name, src := range fixtureTable {
		if src.golden != "" {
			b, err := os.ReadFile(filepath.Join(goldenDir, src.golden))
			if err != nil {
				return nil, fmt.Errorf("%w (run it from the repository root)", err)
			}
			files[name] = b
		}
	}
	dir, err := os.MkdirTemp("", "weftbase-fixtures-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cfg.dir = dir

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ids := numbering{seen: map[string]string{}, next: map[string]int{}}
	var takeErr error
	runErr := run(ctx, cfg, func(base, key string) {
		defer stop() // the node has said all it has to
		c := client{base: base, key: key}
		p := &played{ctx: ctx, c: c}
		take := func(name string) error {
			path := fixtureTable[name].route(p)
			if p.err != nil {
				return p.err
			}
			var body json.RawMessage
			if err := c.get(ctx, path, &body); err != nil {
				return err
			}
			var b bytes.Buffer
			if err := json.Indent(&b, body, "", "  "); err != nil {
				return err
			}
			files[name] = append(ids.apply(b.Bytes()), '\n')
			return ownsNothing(name, files[name], dir, key)
		}
		if takeErr = p.settle(); takeErr != nil {
			return
		}
		const last = "conversation-queued.json" // it leaves runs under way
		for _, name := range slices.Sorted(maps.Keys(fixtureTable)) {
			if fixtureTable[name].route != nil && name != last && takeErr == nil {
				takeErr = take(name)
			}
		}
		if takeErr == nil {
			p.playQueued()
			takeErr = take(last)
		}
	})
	return files, errors.Join(takeErr, runErr)
}

// played finds what the scenes left in /v1; the first error stays.
type played struct {
	ctx      context.Context
	c        client
	runs     []playedRun // logical runs, oldest first
	sessions []playedSession
	queued   string // the route of the session with a queued turn
	err      error
}

type playedRun struct {
	ID        string    `json:"id"`
	Agent     string    `json:"agent"`
	Status    string    `json:"status"`
	Settling  bool      `json:"settling"`
	Err       string    `json:"err"`
	LastSeen  time.Time `json:"last_seen"`
	SessionID string    `json:"session_id"`
	Prompt    string    `json:"prompt_preview"`
	Chain     struct {
		Runs []struct {
			ID string `json:"id"`
		} `json:"runs"`
	} `json:"chain"`
}

type playedSession struct {
	ID          string `json:"session_id"`
	Namespace   string `json:"namespace"`
	Agent       string `json:"agent"`
	Turns       int    `json:"turns"`
	FirstPrompt string `json:"first_prompt"`
}

// settle waits until no run is under way and nothing was ingested for
// two seconds (the builds send their traces up to a second late), then
// reads the runs and the sessions. A run lost with its worker sent no
// end: its cost reads as still running until it was silent for a while.
func (p *played) settle() error {
	ctx, cancel := context.WithTimeout(p.ctx, time.Minute)
	defer cancel()
	accepted, since := int64(-1), time.Now()
	for {
		var meta struct {
			Ingest struct {
				Accepted int64 `json:"accepted"`
			} `json:"ingest"`
		}
		var runs struct {
			Runs []playedRun `json:"runs"`
		}
		if err := errors.Join(p.c.get(ctx, "/v1/meta", &meta), p.c.get(ctx, "/v1/runs?limit=500", &runs)); err != nil {
			return fmt.Errorf("the runs did not settle: %w", err)
		}
		busy := slices.ContainsFunc(runs.Runs, func(r playedRun) bool {
			return r.Settling || r.Status == "running" || r.Status == "queued" ||
				strings.HasPrefix(r.Err, sessions.ErrWorkerLost) && time.Since(r.LastSeen) <= obsdb.InterruptedAfter
		})
		if meta.Ingest.Accepted != accepted || busy {
			accepted, since = meta.Ingest.Accepted, time.Now()
		}
		if time.Since(since) > 2*time.Second {
			p.runs = runs.Runs
			slices.Reverse(p.runs)
			break
		}
		pause(ctx, 1, 100*time.Millisecond)
	}
	var kept struct {
		Sessions []playedSession `json:"sessions"`
	}
	err := p.c.get(ctx, "/v1/sessions?limit=200", &kept)
	p.sessions = kept.Sessions
	return err
}

// find is the nth run outside a session that answered prompt.
func (p *played) find(agent, prompt string, nth int) playedRun {
	for _, r := range p.runs {
		if r.Agent == agent && r.Prompt == prompt && r.SessionID == "" {
			if nth == 0 {
				return r
			}
			nth--
		}
	}
	p.err = cmp.Or(p.err, fmt.Errorf("no run of %s answered %q", agent, prompt))
	return playedRun{}
}

func (p *played) run(agent, prompt string, nth int) string { return p.find(agent, prompt, nth).ID }

// resume is the run that went on after the decision.
func (p *played) resume(agent, prompt string) string {
	r := p.find(agent, prompt, 0)
	if len(r.Chain.Runs) < 2 {
		p.err = cmp.Or(p.err, fmt.Errorf("the run of %s that answered %q was not resumed", agent, prompt))
		return ""
	}
	return r.Chain.Runs[1].ID
}

// session is the route of the one session of agent that began with first
// and has so many turns.
func (p *played) session(agent, first string, turns int, sub string) string {
	var paths []string
	for _, s := range p.sessions {
		if s.Agent == agent && s.FirstPrompt == first && s.Turns == turns {
			path := "/v1/sessions/" + s.ID + sub
			if s.Namespace != "" {
				path += "?namespace=" + url.QueryEscape(s.Namespace)
			}
			paths = append(paths, path)
		}
	}
	if len(paths) != 1 {
		p.err = cmp.Or(p.err, fmt.Errorf("%d sessions of %s with %d turns began with %q, want one", len(paths), agent, turns, first))
		return ""
	}
	return paths[0]
}

// playQueued gives the reports session a turn that waits for a worker:
// reports takes one run at a time, and is at work on another.
func (p *played) playQueued() {
	p.queued = p.session("reports", shop.AskReport, 2, "/conversation")
	if p.err != nil {
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(p.queued, "/v1/sessions/"), "/conversation")
	ask := func(body map[string]any) (run runStatus) {
		body["agent"], body["input"] = "reports", map[string]any{"prompt": shop.AskReport}
		p.err = cmp.Or(p.err, p.c.post(p.ctx, "/v1/runs", body, &run))
		return run
	}
	first := ask(map[string]any{})
	if p.err == nil {
		_, p.err = p.c.wait(p.ctx, first.ID, "running")
	}
	ask(map[string]any{"session_id": id})
}

func diff(a, b string) string {
	return "/v1/diff?a=" + url.QueryEscape(a) + "&b=" + url.QueryEscape(b)
}

// ── Ids ──────────────────────────────────────────────────────────────

const (
	crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	hexDigits = "0123456789abcdef"
	base32Low = "abcdefghijklmnopqrstuvwxyz234567"
)

// idShapes are the ids of a take: what stays (the first group) and what
// is numbered (the second), in digits.
var idShapes = []struct {
	re     *regexp.Regexp
	digits string
}{
	{regexp.MustCompile(`\b([a-z]+_)([0-9A-HJKMNP-TV-Z]{26})\b`), crockford},               // Weftbase's: run_, agv_, key_, …
	{regexp.MustCompile(`\b(|[cg])([0-9a-f]{64}|[0-9a-f]{32}|[0-9a-f]{16})\b`), hexDigits}, // hashes, traces, spans, weft's children and grants
	{regexp.MustCompile(`\b(ses_)([a-z2-7]{16})\b`), base32Low},                            // the demo's sessions
	{regexp.MustCompile(`\b(pub_desk_)([a-z2-7]{8})\b`), base32Low},                        // threads.go
	{regexp.MustCompile(`\b(s_|[a-z]|)([a-z2-7]{26})\b`), base32Low},                       // weft's sessions, waits, entries and turns
}

// numbering replaces every id with a number of the same length, in the
// order the ids first appear.
type numbering struct {
	seen map[string]string
	next map[string]int // by prefix and length
}

func (n numbering) apply(b []byte) []byte {
	for _, shape := range idShapes {
		b = shape.re.ReplaceAllFunc(b, func(id []byte) []byte {
			if to, ok := n.seen[string(id)]; ok {
				return []byte(to)
			}
			m := shape.re.FindSubmatch(id)
			kind := fmt.Sprintf("%s%d", m[1], len(m[2]))
			n.next[kind]++
			num := bytes.Repeat([]byte{shape.digits[0]}, len(m[2]))
			for i, v := len(num)-1, n.next[kind]; v > 0; i, v = i-1, v/len(shape.digits) {
				num[i] = shape.digits[v%len(shape.digits)]
			}
			to := string(m[1]) + string(num)
			n.seen[string(id)], n.seen[to] = to, to
			return []byte(to)
		})
	}
	return b
}

// ownsNothing refuses a file that holds something of this machine or a
// secret of the node.
func ownsNothing(name string, b []byte, dir, key string) error {
	words := []string{key, "wb_sk_", "#signin=", "127.0.0.1", "localhost", dir, os.TempDir()}
	if host, err := os.Hostname(); err == nil {
		words = append(words, host)
	}
	if home, err := os.UserHomeDir(); err == nil {
		words = append(words, home)
	}
	if wd, err := os.Getwd(); err == nil {
		words = append(words, wd)
	}
	if u, err := user.Current(); err == nil {
		words = append(words, u.Username)
	}
	for _, w := range words {
		if w != "" && regexp.MustCompile(`(^|\W)`+regexp.QuoteMeta(w)).Match(b) {
			return fmt.Errorf("%s holds %q, which is this machine's", name, strings.TrimPrefix(w, key))
		}
	}
	return nil
}

// ── Writing and checking ─────────────────────────────────────────────

func writeFixtures(dir string, files map[string][]byte) error {
	if err := loose(dir); err != nil {
		return err
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// loose fails on a file of dir that has no source.
func loose(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := fixtureTable[e.Name()]; !ok {
			return fmt.Errorf("%s has no source in fixtureTable (examples/demo/fixtures.go): add one or delete the file", filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

func checkFixtures(dir string, files map[string][]byte) error {
	errs := []error{loose(dir)}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		have, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if fixtureTable[name].golden != "" {
			if !bytes.Equal(have, files[name]) {
				errs = append(errs, fmt.Errorf("%s is not its golden, %s", name, fixtureTable[name].golden))
			}
			continue
		}
		var a, b any
		if err := errors.Join(json.Unmarshal(have, &a), json.Unmarshal(files[name], &b)); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if at := difference(a, b, ""); at != "" {
			errs = append(errs, fmt.Errorf("%s%s", name, at))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the Console's fixtures are not what /v1 answers (make console-fixtures retakes them):\n%w", err)
	}
	return nil
}

var clock = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d(:|%3A)\d\d(:|%3A)\d\d(\.\d+)?Z`)

// difference is the first place where the file and the new take differ
// in more than a time or a duration ("" for none).
func difference(file, taken any, at string) string {
	switch f := file.(type) {
	case map[string]any:
		t, ok := taken.(map[string]any)
		if !ok {
			break
		}
		keys := maps.Clone(f)
		maps.Copy(keys, t)
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			fv, inFile := f[k]
			tv, inTaken := t[k]
			if !inFile || !inTaken {
				return fmt.Sprintf("%s.%s: in the file %t, in /v1 %t", at, k, inFile, inTaken)
			}
			if strings.HasSuffix(k, "_ms") && k != "bucket_ms" {
				fv, tv = duration(fv), duration(tv)
			}
			if d := difference(fv, tv, at+"."+k); d != "" {
				return d
			}
		}
		return ""
	case []any:
		t, ok := taken.([]any)
		if !ok {
			break
		}
		if len(f) != len(t) {
			return fmt.Sprintf("%s: %d in the file, %d in /v1", at, len(f), len(t))
		}
		for i := range f {
			if d := difference(f[i], t[i], fmt.Sprintf("%s[%d]", at, i)); d != "" {
				return d
			}
		}
		return ""
	case string:
		if t, ok := taken.(string); ok && clock.ReplaceAllString(f, "") == clock.ReplaceAllString(t, "") {
			return ""
		}
	default:
		if file == taken {
			return ""
		}
	}
	return fmt.Sprintf("%s: %.80v in the file, %.80v in /v1", at, file, taken)
}

// duration is a duration without its length: a number, or percentiles
// over n of them.
func duration(v any) any {
	switch d := v.(type) {
	case float64:
		return 0.0
	case map[string]any:
		out := map[string]any{}
		for k, x := range d {
			if out[k] = x; k != "n" {
				out[k] = duration(x)
			}
		}
		return out
	}
	return v
}
