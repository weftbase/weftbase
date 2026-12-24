package obsdb_test

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	otellog "go.opentelemetry.io/otel/log"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/mw"
	"github.com/weftbase/weft/core/seam"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/mcp"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/otel/platform"
	"github.com/weftbase/weftbase/internal/weftsrc"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/clickhouse"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/obsdb/sqlite"
	"github.com/weftbase/weftbase/observe/local"
)

// The record contract's conformance set (weft's record contract):
// testdata/contract/<case>/ holds an OTLP/JSON export (traces.json,
// logs.json — the request bodies the server's /otlp/v1/traces and /otlp/v1/logs
// accept) and expect.json, the run rows any conforming store derives
// from it. Every case is ingested through the path the OTLP receiver
// takes (protojson → obsdb.FromOTLPTraces/FromOTLPLogs → DB.Write)
// into a fresh SQLite memory database, and into a fresh ClickHouse
// database when WEFT_CLICKHOUSE_DSN names a server.
//
// The inputs are what the pipeline really emits: `go test ./obsdb -run
// TestContract -update-contract` regenerates them from real runs (a
// wefttest.Script agent, or a weft/thread session of one, under
// exporter.Start, exporting OTLP/HTTP to a loopback receiver), normalised
// so a regeneration with no code change is byte-identical (normaliseCase:
// ids renumbered in first-seen order, times ranked onto a fixed epoch,
// measured durations and the framework version fixed). Only the stock-GenAI
// cases are hand-typed.
//
// expect.json is written by hand, from the record contract and from the
// rules below, never from a store's answer. A section the stores do not
// answer yet names, under "pending", the plan item that will: it is
// compared all the same, and the test fails when it starts to hold, so
// the mark goes with the item.
//
// The rules a session's sections follow:
//
//   - a session is a namespace and an id; a turn of it is one trace (a
//     weft/thread session), or the run that started it and its resumes (a
//     session the app or Weftbase's ledger numbers itself), or, with no
//     turn number, one root run;
//   - a turn's runs are its model steps, a retried step's canceled attempt
//     included; a Subagent child and a Generate inside a tool are runs of
//     their own, not of the turn. A tool call belongs to the run of the
//     step that asked for it, and makes no run;
//   - a turn's status is its last step's outcome, or waiting (a call waits
//     for a person), running, unknown (the last step asked for calls and
//     nothing came after), ended (a later message ended it) or dropped (it
//     never started). A session's status is its newest turn's;
//   - usage is what the turn's steps and their Subagent children spent, a
//     canceled attempt included; delegated usage is what the subagents' child
//     sessions spent. A Generate inside a tool is in neither.

const contractDir = "testdata/contract"

// updateContract regenerates the generated cases. It is this file's own
// flag, not wefttest's shared -update (README's `go test ./... -update`
// for weft.json): regenerating the conformance set is a deliberate act,
// and its output is deterministic (normaliseCase), so a run with no code
// change leaves `git diff` empty.
var updateContract = flag.Bool("update-contract", false, "regenerate obsdb/testdata/contract from real pipeline runs")

// expectDoc is expect.json.
type expectDoc struct {
	Case        string `json:"case"`
	Description string `json:"description"`
	// Comment says why an answer that is not obvious is right.
	Comment string        `json:"comment,omitempty"`
	Runs    []contractRun `json:"runs"`
	// Sessions, Turns and Waits are the case's sessions (by namespace and
	// id), their turns (in the order they began) and the calls that waited
	// for a person (in the order they were asked). Omitted for a case with
	// no session.
	Sessions []contractSession `json:"sessions,omitempty"`
	Turns    []contractTurn    `json:"turns,omitempty"`
	Waits    []contractWait    `json:"waits,omitempty"`
	// Traces is each trace the case's spans make, by trace id (weft's record contract
	// §9): "<trace id> runs <run id>,…" — the trace list's
	// run_ids, the weft runs its spans name and the runs derived from
	// them — or, making none, "<trace id> not a run: <reason>"
	// (obsdb.StockNotRun on the trace's spans). Omitted: not asserted
	// (the generated cases pin their runs through runs).
	Traces []string `json:"traces,omitempty"`
}

// contractSession is one session row as the contract states it.
type contractSession struct {
	Namespace   string           `json:"namespace,omitempty"`
	ID          string           `json:"id"`
	PublicID    string           `json:"public_id,omitempty"`
	Agent       string           `json:"agent,omitempty"`
	Turns       int              `json:"turns"`
	Runs        int              `json:"runs"`
	Status      obsdb.TurnStatus `json:"status"`
	Title       string           `json:"title,omitempty"`
	FirstPrompt string           `json:"first_prompt,omitempty"`
	ContentOff  bool             `json:"content_off,omitempty"`
	// ParentSession / ParentCall are a subagent's child session's lineage:
	// the session that delegated it and the step of the call it answers.
	ParentSession string `json:"parent_session,omitempty"`
	ParentCall    string `json:"parent_call,omitempty"`
	// Waiting is the calls of the newest turn that wait for a person.
	Waiting *contractWaiting `json:"waiting,omitempty"`
	// Usage and DelegatedUsage follow the rules above; SummarizerUsage,
	// apart from both, is what the session's compactions spent (their
	// markers' summarizer_usage), split by model in SummarizerModels.
	Usage            contractUsage        `json:"usage"`
	DelegatedUsage   *contractUsage       `json:"delegated_usage,omitempty"`
	SummarizerUsage  *contractUsage       `json:"summarizer_usage,omitempty"`
	SummarizerModels []contractModelUsage `json:"summarizer_models,omitempty"`
	// The turn facts (weft's record contract §6): each omitted
	// when zero but the outcome strip, the newest turns' statuses.
	FailedTurns int                `json:"failed_turns,omitempty"`
	EndedTurns  int                `json:"ended_turns,omitempty"`
	Cancelled   int                `json:"cancelled_turns,omitempty"`
	Outcomes    []obsdb.TurnStatus `json:"outcomes"`
	ForkedFrom  string             `json:"forked_from,omitempty"`
}

// contractWaiting is what a waiting session waits for.
type contractWaiting struct {
	Count   int    `json:"count"`
	Oldest  string `json:"oldest"`
	Expires string `json:"expires"`
}

// contractTurn is one turn of a session, its runs in order.
type contractTurn struct {
	Namespace      string            `json:"namespace,omitempty"`
	Session        string            `json:"session"`
	Turn           int               `json:"turn"` // 0: the app numbers none
	Status         string            `json:"status"`
	Steps          int               `json:"steps"`
	Runs           []contractTurnRun `json:"runs"`
	Usage          contractUsage     `json:"usage"`
	DelegatedUsage *contractUsage    `json:"delegated_usage,omitempty"`
}

type contractTurnRun struct {
	ID          string `json:"id"`
	FirstStep   int    `json:"first_step"`
	Steps       int    `json:"steps"`
	StoppedBy   string `json:"stopped_by,omitempty"`
	ResumedFrom string `json:"resumed_from,omitempty"`
}

// contractWait is one call that waited for a person and how that ended:
// open, approved, denied, edited, resolved, resolve_error, expired,
// no_decision (past its expiry, nothing recorded) or ended (the turn was
// interrupted, or a later turn began).
type contractWait struct {
	Namespace string `json:"namespace,omitempty"`
	Session   string `json:"session"`
	Turn      int    `json:"turn"`
	Step      int    `json:"step"`
	WaitID    string `json:"wait_id"`
	CallID    string `json:"call_id"`
	Tool      string `json:"tool"`
	State     string `json:"state"`
}

// contractModelUsage is one model's part of a usage figure.
type contractModelUsage struct {
	Provider string        `json:"provider,omitempty"`
	Model    string        `json:"model,omitempty"`
	Usage    contractUsage `json:"usage"`
}

// contractUsage is a usage figure as the contract states it.
type contractUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// contractRun is one run row as the contract states it: the run row's
// identity, timing, status and totals, the run's model calls (its chat
// spans, the waterfall's steps) and tool calls (its execute_tool
// spans), and the run-level badges (weft's ADR 0028 §11's words).
type contractRun struct {
	ID string `json:"id"`
	// Derived is weft's record contract §9's mark: the reader built the row
	// from stock spans (obsdb.RunRow.Derived); omitted for every weft run.
	Derived bool `json:"derived,omitempty"`
	// ParentRunID is the run whose step asked for this Subagent child; a
	// nested run's CallerRunID is the run whose step asked for its tool.
	ParentRunID  string `json:"parent_run_id,omitempty"`
	ParentCallID string `json:"parent_call_id,omitempty"`
	TraceID      string `json:"trace_id,omitempty"`
	Service      string `json:"service,omitempty"`
	Agent        string `json:"agent,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	Namespace    string `json:"namespace,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	PublicID     string `json:"public_id,omitempty"`
	Turn         int    `json:"turn,omitempty"`
	ForkedFrom   string `json:"forked_from,omitempty"`
	// ResumedFrom / ResumedBy are the approval link (weft's record contract §6): the
	// run a resume names (weft.resumed_from) and, on the parked run,
	// the run that resumed it (read time).
	ResumedFrom string `json:"resumed_from,omitempty"`
	ResumedBy   string `json:"resumed_by,omitempty"`
	// CallerRunID / CallerCallID are the caller link (weft's record contract §2): the
	// tool call a run that is no Subagent child was started from (a
	// Generate inside a handler).
	CallerRunID      string            `json:"caller_run_id,omitempty"`
	CallerCallID     string            `json:"caller_call_id,omitempty"`
	ManifestHash     string            `json:"manifest_hash,omitempty"`
	WeftVersion      string            `json:"weft_version,omitempty"`
	Meta             map[string]string `json:"meta,omitempty"`
	Started          string            `json:"started"`
	Finished         string            `json:"finished,omitempty"`
	LastSeen         string            `json:"last_seen"`
	Status           obsdb.Status      `json:"status"`
	Error            string            `json:"error,omitempty"`
	Steps            int               `json:"steps"`
	Pending          int               `json:"pending,omitempty"`
	StopReason       string            `json:"stop_reason,omitempty"`
	StoppedBy        string            `json:"stopped_by,omitempty"`
	CancelCause      string            `json:"cancel_cause,omitempty"`
	Usage            core.Usage        `json:"usage"`
	EventCount       int64             `json:"event_count"`
	MessageCount     int64             `json:"message_count"`
	DeltaCount       int64             `json:"delta_count"`
	InstructionsHash string            `json:"instructions_hash,omitempty"`
	CatalogHash      string            `json:"catalog_hash,omitempty"`
	RequestCount     int64             `json:"request_count"`
	// EventsEmitted / MessagesEmitted are the root span's weft.run.events
	// / weft.run.messages (weft's record contract §3, §6): 0 where it carried none.
	EventsEmitted   int64 `json:"events_emitted"`
	MessagesEmitted int64 `json:"messages_emitted"`
	// ErrorType is a failed run's kind (weft's record contract §6): the root's
	// error.type, the context errors read as cancelled; Problems its problem
	// counters, omitted when every one is 0.
	ErrorType string            `json:"error_type,omitempty"`
	Problems  *contractProblems `json:"problems,omitempty"`
	Chat      []contractLLM     `json:"chat"`
	Tools     []contractRPC     `json:"tools"`
	// Tree is the run's descendants as its run tree reads them (weft's record
	// contract §6: obsdb.TreeReader.RunTreeSpans), "<run id> child of <parent run
	// id>: <n> spans" per run in first-span order, then "<run id> child
	// of <parent>: no span (missing)" per RunTree.Missing; omitted for a run
	// with no descendant (the tree holds its own spans alone — their
	// count is chat + tools + the root).
	Tree []string `json:"tree,omitempty"`
	// Logs are the run's app log records as DB.OtherLogs attributes them
	// (weft's record contract §4's app log records): "<SEVERITY> <body> · <span
	// name>" per line, the span its trace and span ids name, then its attribute
	// keys sorted in brackets; omitted for a run with none.
	Logs []string `json:"logs,omitempty"`
	// Layers are the run's development detail layer spans (weft's record contract §3:
	// otel.DevDetail), "<kind> <index> <name> under <parent span name>
	// <status>[ <error.type>]", sorted; Repairs its chat spans'
	// weft.repair events, "<call id> <kind> <bytes before>→<bytes
	// after>[ original <text>]", and its weft.panic events, "panic on
	// <span name>: stack <text>". Each omitted when none.
	Layers []string `json:"layers,omitempty"`
	// Wire is the run's request records' wire facts (weft's record contract §4),
	// "<server> keys=<k,…> headers=<h,…>" per distinct record body
	// value, sorted; omitted when none carries one.
	Wire    []string `json:"wire,omitempty"`
	Repairs []string `json:"repairs,omitempty"`
	// Parallelism is the run's request records' Parallelism dials (weft's
	// record contract §4), distinct values ascending; omitted when none carries one.
	Parallelism []int `json:"parallelism,omitempty"`
	// Attempts are the run's attempt spans (weft's record contract §3): "step <s>
	// attempt <n> <status>[ <error.type>][ giveup <reason>]" in step and
	// attempt order; omitted when the chain reported none.
	Attempts []string `json:"attempts,omitempty"`
	// OutputType is the root's weft.output.type (weft's record contract §3).
	OutputType string `json:"output_type,omitempty"`
	// Sources are the run's tools records' origins in parts (weft's record contract
	// §4), as obsdb.ToolsRecordOf reads them: "<tool> <source>
	// server=<s> transport=<t> prefix=<p> remote=<r>" per tool carrying
	// a source_detail, then "skipped <name> from <source>: <reason>",
	// distinct lines sorted; omitted when none.
	Sources []string     `json:"sources,omitempty"`
	Holes   []obsdb.Hole `json:"holes"`
	// HoleCauses names the cause of each run-level hole the row's rules
	// decide (weft's record contract §7: LostRecordsHole, TailLostHole),
	// "<hole>:<cause>".
	HoleCauses []string `json:"hole_causes,omitempty"`
}

// contractProblems is obsdb.Problems' ingest-time counters (weft's record
// contract §6); the log counters are read time, on the run document, so not here.
type contractProblems struct {
	AttemptsRetried int64 `json:"attempts_retried,omitempty"`
	Fallbacks       int64 `json:"fallbacks,omitempty"`
	ToolErrors      int64 `json:"tool_errors,omitempty"`
	Denied          int64 `json:"denied,omitempty"`
	Truncated       int64 `json:"truncated,omitempty"`
	Repaired        int64 `json:"repaired,omitempty"`
	// TapPanics and MetadataDropped are the root's weft.tap.panics and
	// weft.metadata.dropped (weft's record contract §6).
	TapPanics       int64 `json:"tap_panics,omitempty"`
	MetadataDropped int64 `json:"metadata_dropped,omitempty"`
}

// contractLLM is one chat span: one model call.
type contractLLM struct {
	Step          int    `json:"step"`
	Model         string `json:"model,omitempty"`
	ResponseModel string `json:"response_model,omitempty"`
	FinishReason  string `json:"finish_reason,omitempty"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	Status        string `json:"status"`
}

// contractRPC is one execute_tool span: one tool call.
type contractRPC struct {
	Name   string `json:"name"`
	CallID string `json:"call_id,omitempty"`
	Step   int    `json:"step"`
	Seq    int64  `json:"seq"`
	Status string `json:"status"`
	// The failure's kind and the attributes beside it (weft's record contract §3).
	ErrorType      string `json:"error_type,omitempty"`
	PanicLayer     string `json:"panic_layer,omitempty"`
	InputError     string `json:"input_error,omitempty"`
	TruncatedBytes int64  `json:"truncated_bytes,omitempty"`
	// A counted RETRY's place in its budget (weft's record contract §3).
	Retry       int64 `json:"retry,omitempty"`
	RetryBudget int64 `json:"retry_budget,omitempty"`
	// The approval marks (weft's record contract §3): a call resumed by
	// Approve, and a resume's denied call's zero-length span.
	Approved   bool   `json:"approved,omitempty"`
	Denied     bool   `json:"denied,omitempty"`
	DeniedKind string `json:"denied_kind,omitempty"`
	// The card facts (weft's record contract §3): why a call parked, the
	// deadline it ran under, a parked Subagent child's calls.
	PendingSource   string `json:"pending_source,omitempty"`
	TimeoutMS       int64  `json:"timeout_ms,omitempty"`
	SubagentPending string `json:"subagent_pending,omitempty"`
	// What a tool layer decided (weft's record contract §3): the refusing layer, the
	// error kind a layer hid, arguments a model middleware repaired.
	DeniedBy     string `json:"denied_by,omitempty"`
	ErrorMasked  string `json:"error_masked,omitempty"`
	ArgsRepaired bool   `json:"args_repaired,omitempty"`
	// The tool's Origin when it is not local (weft's record contract §3).
	Origin string `json:"origin,omitempty"`
}

func TestContract(t *testing.T) {
	if *updateContract {
		generateContract(t)
	}
	runContract(t, "sqlite", openFreshSQLite)
}

func openFreshSQLite(t *testing.T) obsdb.DB {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestContractClickHouse(t *testing.T) {
	if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
		t.Skip("WEFT_CLICKHOUSE_DSN not set: the record-contract fixtures run against ClickHouse only with a server (obsdb/clickhouse/README.md has the one-line container recipe)")
	}
	runContract(t, "clickhouse", openFreshClickHouse)
}

// runContract checks every case against a fresh database from open.
func runContract(t *testing.T, backend string, open func(*testing.T) obsdb.DB) {
	dirs, err := os.ReadDir(contractDir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		n++
		dir := filepath.Join(contractDir, d.Name())
		t.Run(d.Name(), func(t *testing.T) {
			want := readExpect(t, dir)
			db := open(t)
			ingestCase(t, db, dir)
			if want.Case != d.Name() {
				t.Fatalf("expect.json names case %q, directory is %q", want.Case, d.Name())
			}
			t.Run("runs", func(t *testing.T) { diffJSON(t, backend, dir, observeRuns(t, db), want.Runs) })
			t.Run("sessions", func(t *testing.T) { diffJSON(t, backend, dir, observeSessions(t, db), want.Sessions) })
			if want.Sessions != nil {
				t.Run("turns", func(t *testing.T) { diffJSON(t, backend, dir, observeTurns(t, db), want.Turns) })
				t.Run("waits", func(t *testing.T) { diffJSON(t, backend, dir, observeWaits(t, db), want.Waits) })
			}
			if want.Traces != nil {
				t.Run("traces", func(t *testing.T) { diffJSON(t, backend, dir, observeTraces(t, db), want.Traces) })
			}
			// The session records as the backend stored them, read back per
			// session: what the case's logs.json carries.
			t.Run("events", func(t *testing.T) { checkSessionEvents(t, backend, dir, db, threadRecordsOf(t, dir)) })
			// A step's records against the whole run's.
			t.Run("steps", func(t *testing.T) { obsdbtest.CheckStepRecords(t, db) })
			// Every read of a session against its turns.
			t.Run("filters", func(t *testing.T) { obsdbtest.CheckTurnFactFilters(t, db) })
		})
	}
	if n < 10 {
		t.Fatalf("%d contract cases in %s, want at least 10", n, contractDir)
	}
}

// diffJSON fails t unless got and want encode alike.
func diffJSON(t testing.TB, backend, dir string, got, want any) {
	t.Helper()
	g, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(g, w) {
		t.Errorf("%s: differs from %s/expect.json\n got: %s\nwant: %s", backend, dir, g, w)
	}
}

// observeTurns reads every session's turns back, in the order they began.
func observeTurns(t testing.TB, db obsdb.DB) []contractTurn {
	t.Helper()
	out := []contractTurn{}
	for _, tn := range storedTurns(t, db) {
		c := contractTurn{Namespace: tn.Session.Namespace, Session: tn.Session.ID, Turn: tn.Number, Status: string(tn.Status),
			Steps: tn.Steps, Runs: []contractTurnRun{}, Usage: usageOf(tn.Usage), DelegatedUsage: usageIfAny(tn.DelegatedUsage)}
		for _, r := range tn.Runs {
			c.Runs = append(c.Runs, contractTurnRun{ID: r.ID, FirstStep: r.FirstStep, Steps: r.Steps, StoppedBy: r.StoppedBy, ResumedFrom: r.ResumedFrom})
		}
		out = append(out, c)
	}
	return out
}

// storedTurns are every session's turns, the session begun first first.
func storedTurns(t testing.TB, db obsdb.DB) []obsdb.Turn {
	t.Helper()
	ctx := context.Background()
	page, err := db.Sessions(ctx, obsdb.SessionQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var pages [][]obsdb.Turn
	for _, s := range page.Sessions {
		p, err := db.Turns(ctx, obsdb.TurnQuery{Session: s.Key(), Limit: 500})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, p.Turns)
	}
	slices.SortFunc(pages, func(a, b []obsdb.Turn) int { return a[0].Started.Compare(b[0].Started) })
	return slices.Concat(pages...)
}

func usageOf(u core.Usage) contractUsage {
	return contractUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
}

func usageIfAny(u core.Usage) *contractUsage {
	if u == (core.Usage{}) {
		return nil
	}
	c := usageOf(u)
	return &c
}

// observeWaits reads every session's own approvals that had a request.
func observeWaits(t testing.TB, db obsdb.DB) (out []contractWait) {
	t.Helper()
	for _, turn := range storedTurns(t, db) {
		for _, a := range turn.Approvals {
			if a.ID == "" || a.Subagent != "" {
				continue
			}
			state := string(a.State)
			if a.State == obsdb.ApprovalWaiting {
				state = "open"
			}
			out = append(out, contractWait{Namespace: turn.Session.Namespace, Session: turn.Session.ID, Turn: turn.Number, Step: a.Step,
				WaitID: a.ID, CallID: a.CallID, Tool: a.Tool, State: state})
		}
	}
	return out
}

// readExpect decodes expect.json strictly: a field the contract struct
// does not know fails, so an expectation is never silently ignored.
func readExpect(t *testing.T, dir string) expectDoc {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "expect.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc expectDoc
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s/expect.json: %v", dir, err)
	}
	if (doc.Sessions == nil) != (doc.Turns == nil) {
		t.Fatalf("%s/expect.json: %d sessions and %d turns: a session and its turns come together", dir, len(doc.Sessions), len(doc.Turns))
	}
	return doc
}

// ingestCase feeds a case's OTLP/JSON files to db the way the OTLP
// receiver does: protojson into the collector request, the obsdb
// mapping, one Write per request.
func ingestCase(t *testing.T, db obsdb.DB, dir string) {
	t.Helper()
	b := readCase(t, dir)
	for _, part := range []obsdb.Batch{{Spans: b.Spans}, {Records: b.Records}} {
		if err := db.Write(context.Background(), part); err != nil {
			t.Fatal(err)
		}
	}
}

// readCase is a case's input as the receiver maps it.
func readCase(t testing.TB, dir string) (out obsdb.Batch) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(dir, "traces.json")); err == nil {
		var req coltracepb.ExportTraceServiceRequest
		if err := protojson.Unmarshal(b, &req); err != nil {
			t.Fatalf("%s/traces.json: %v", dir, err)
		}
		out.Spans = obsdb.FromOTLPTraces(&req)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "logs.json")); err == nil {
		var req collogspb.ExportLogsServiceRequest
		if err := protojson.Unmarshal(b, &req); err != nil {
			t.Fatalf("%s/logs.json: %v", dir, err)
		}
		out.Records = obsdb.FromOTLPLogs(&req)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

// observeRuns reads every run back (children included), oldest first,
// as the contract states them.
func observeRuns(t testing.TB, db obsdb.DB) []contractRun {
	t.Helper()
	ctx := context.Background()
	page, err := db.Runs(ctx, obsdb.RunQuery{ParentRunID: "*", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	rows := page.Runs
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].Started.Equal(rows[j].Started) {
			return rows[i].Started.Before(rows[j].Started)
		}
		return rows[i].ID < rows[j].ID
	})
	out := make([]contractRun, 0, len(rows))
	for _, r := range rows {
		c := contractRun{
			ID: r.ID, Derived: r.Derived, ParentRunID: r.ParentRunID, ParentCallID: r.ParentCallID,
			TraceID: r.TraceID, Service: r.Service,
			Agent: r.Agent, Provider: r.Provider, Model: r.Model,
			SessionID: r.SessionID, Namespace: r.Namespace, PublicID: r.PublicID, Turn: r.Turn,
			ForkedFrom:  r.ForkedFrom,
			ResumedFrom: r.ResumedFrom, ResumedBy: r.ResumedBy,
			CallerRunID: r.CallerRunID, CallerCallID: r.CallerCallID,
			ManifestHash: r.ManifestHash, WeftVersion: r.WeftVersion, Meta: r.Meta,
			Started: stamp(r.Started), LastSeen: stamp(r.LastSeen), Status: r.Status, Error: r.Err,
			Steps: r.Steps, Pending: r.Pending, StopReason: r.StopReason,
			StoppedBy: r.StoppedBy, CancelCause: r.CancelCause,
			Usage: r.Usage, EventCount: r.EventCount, MessageCount: r.MessageCount, DeltaCount: r.DeltaCount,
			InstructionsHash: r.InstructionsHash, CatalogHash: r.CatalogHash,
			RequestCount:  r.RequestCount,
			EventsEmitted: r.EventsEmitted, MessagesEmitted: r.MessagesEmitted,
			ErrorType: r.ErrorType,
			Chat:      []contractLLM{}, Tools: []contractRPC{},
		}
		if p := r.Problems; p.Any() {
			c.Problems = &contractProblems{AttemptsRetried: p.AttemptsRetried, Fallbacks: p.Fallbacks,
				ToolErrors: p.ToolErrors, Denied: p.Denied, Truncated: p.Truncated, Repaired: p.Repaired,
				TapPanics: p.TapPanics, MetadataDropped: p.MetadataDropped}
		}
		if r.Finished != nil {
			c.Finished = stamp(*r.Finished)
		}
		spans, err := db.RunSpans(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		c.Chat, c.Tools = spanSteps(spans)
		c.Layers, c.Repairs = onionOf(spans)
		c.Wire = wireOf(t, db, r.ID)
		c.Parallelism = parallelismOf(t, db, r.ID)
		c.Attempts, c.OutputType = attemptsOf(spans, r.ID)
		c.Sources = sourcesOf(t, db, r.ID)
		c.Tree = treeOf(t, db, r.ID, len(spans))
		c.Logs = logsOf(t, db, r.ID, spans)
		c.Holes, c.HoleCauses = runHoles(t, db, r, len(spans) > 0)
		out = append(out, c)
	}
	return out
}

// observeTraces is expectDoc.Traces as the backend answers it: its
// trace list's run ids, else why the trace's spans make no run.
func observeTraces(t testing.TB, db obsdb.DB) []string {
	t.Helper()
	ctx := context.Background()
	page, err := db.Traces(ctx, obsdb.TraceQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tr := range page.Traces {
		if len(tr.RunIDs) > 0 {
			out = append(out, tr.TraceID+" runs "+strings.Join(tr.RunIDs, ","))
			continue
		}
		spans, err := db.Trace(ctx, tr.TraceID)
		if err != nil {
			t.Fatal(err)
		}
		reason, _ := obsdb.StockNotRun(spans)
		out = append(out, tr.TraceID+" not a run: "+reason)
	}
	slices.Sort(out)
	return out
}

// logsOf is a run's app log lines (contractRun.Logs); none for a run
// with no span to attribute them through.
func logsOf(t testing.TB, db obsdb.DB, id string, spans []obsdb.Span) []string {
	t.Helper()
	page, err := db.OtherLogs(context.Background(), id, obsdb.LogQuery{Limit: 1000})
	var he *obsdb.HoleError
	if errors.As(err, &he) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, s := range spans {
		names[s.SpanID] = s.Name
	}
	var out []string
	for _, l := range page.Logs {
		keys := make([]string, 0, len(l.Attrs))
		for k := range l.Attrs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out = append(out, fmt.Sprintf("%s %s · %s [%s]", obsdb.SeverityText(l.Severity), l.Body, names[l.SpanID], strings.Join(keys, " ")))
	}
	return out
}

// treeOf is a run's descendants in its run tree (contractRun.Tree):
// nil when the tree holds the run's own spans alone — which must be
// exactly RunSpans' own count.
func treeOf(t testing.TB, db obsdb.DB, id string, own int) []string {
	t.Helper()
	tr, ok := db.(obsdb.TreeReader)
	if !ok {
		t.Fatalf("%T implements no obsdb.TreeReader", db)
	}
	tree, err := tr.RunTreeSpans(context.Background(), obsdb.TreeQuery{RunID: id})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	count, parent := map[string]int{}, map[string]string{}
	if tree.Truncated {
		t.Errorf("run %s: its tree reads truncated", id)
	}
	for _, s := range tree.Spans {
		if count[s.RunID] == 0 {
			order = append(order, s.RunID)
		}
		count[s.RunID]++
		parent[s.RunID] = s.ParentRunID
	}
	if count[id] != own {
		t.Errorf("run %s: its tree holds %d of its own spans, RunSpans %d", id, count[id], own)
	}
	var out []string
	for _, r := range order {
		if r != id {
			out = append(out, fmt.Sprintf("%s child of %s: %d spans", r, parent[r], count[r]))
		}
	}
	for _, m := range tree.Missing {
		out = append(out, fmt.Sprintf("%s child of %s: no span (missing)", m.ID, m.ParentRunID))
	}
	return out
}

// observeSessions reads every session row back, by namespace and id; nil when the
// case has none.
func observeSessions(t testing.TB, db obsdb.DB) []contractSession {
	t.Helper()
	page, err := db.Sessions(context.Background(), obsdb.SessionQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var out []contractSession
	for _, s := range page.Sessions {
		cs := contractSession{Namespace: s.Namespace, ID: s.ID, PublicID: s.PublicID, Agent: s.Agent, Turns: s.Turns, Runs: s.Runs, Status: s.Status,
			Usage: usageOf(s.Usage), DelegatedUsage: usageIfAny(s.DelegatedUsage), SummarizerUsage: usageIfAny(s.SummarizerUsage),
			Title: s.Title, FirstPrompt: s.FirstPrompt, ContentOff: s.ContentOff,
			ParentSession: s.ParentSession, ParentCall: s.ParentCall,
			FailedTurns: s.FailedTurns, EndedTurns: s.EndedTurns, Cancelled: s.CancelledTurns,
			Outcomes: s.Outcomes, ForkedFrom: s.ForkedFrom}
		if w := s.Waiting; w != nil {
			cs.Waiting = &contractWaiting{Count: w.Count, Oldest: stamp(w.Oldest), Expires: stamp(w.Expires)}
		}
		for _, m := range s.SummarizerModels {
			cs.SummarizerModels = append(cs.SummarizerModels, contractModelUsage{Provider: m.Provider, Model: m.Model,
				Usage: usageOf(m.Usage)})
		}
		out = append(out, cs)
	}
	slices.SortFunc(out, func(a, b contractSession) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// spanSteps reads a run's chat spans (in step order) and execute_tool
// spans (in weft.tool.seq order).
func spanSteps(spans []obsdb.Span) ([]contractLLM, []contractRPC) {
	chat, tools := []contractLLM{}, []contractRPC{}
	for _, s := range spans {
		switch op, _ := s.Attrs["gen_ai.operation.name"].(string); op {
		case "chat":
			l := contractLLM{
				Step:          int(intAttr(s.Attrs, "weft.step.index", -1)),
				Model:         strAttr(s.Attrs, "gen_ai.request.model"),
				ResponseModel: strAttr(s.Attrs, "gen_ai.response.model"),
				InputTokens:   intAttr(s.Attrs, "gen_ai.usage.input_tokens", 0),
				OutputTokens:  intAttr(s.Attrs, "gen_ai.usage.output_tokens", 0),
				Status:        statusWord(s.StatusCode),
			}
			if rs, ok := s.Attrs["gen_ai.response.finish_reasons"].([]any); ok && len(rs) > 0 {
				l.FinishReason, _ = rs[0].(string)
			}
			chat = append(chat, l)
		case "execute_tool":
			tools = append(tools, contractRPC{
				Name:   strAttr(s.Attrs, "gen_ai.tool.name"),
				CallID: strAttr(s.Attrs, "gen_ai.tool.call.id"),
				Step:   int(intAttr(s.Attrs, "weft.step.index", -1)),
				Seq:    intAttr(s.Attrs, "weft.tool.seq", -1),
				Status: statusWord(s.StatusCode),

				ErrorType:      strAttr(s.Attrs, "error.type"),
				PanicLayer:     strAttr(s.Attrs, "weft.panic.layer"),
				InputError:     strAttr(s.Attrs, "weft.tool.input_error"),
				TruncatedBytes: intAttr(s.Attrs, "weft.tool.truncated_bytes", 0),
				Retry:          intAttr(s.Attrs, "weft.tool.retry", 0),
				RetryBudget:    intAttr(s.Attrs, "weft.tool.retry_budget", 0),
				Approved:       boolAttr(s.Attrs, "weft.tool.approved"),
				Denied:         boolAttr(s.Attrs, "weft.tool.denied"),
				DeniedKind:     strAttr(s.Attrs, "weft.tool.denied_kind"),

				PendingSource:   strAttr(s.Attrs, "weft.tool.pending.source"),
				TimeoutMS:       intAttr(s.Attrs, "weft.tool.timeout_ms", 0),
				SubagentPending: strAttr(s.Attrs, "weft.subagent.pending"),

				DeniedBy:     strAttr(s.Attrs, "weft.tool.denied_by"),
				ErrorMasked:  strAttr(s.Attrs, "weft.tool.error_masked"),
				ArgsRepaired: boolAttr(s.Attrs, "weft.tool.args_repaired"),
				Origin:       strAttr(s.Attrs, "weft.tool.origin"),
			})
		}
	}
	sort.SliceStable(chat, func(i, j int) bool { return chat[i].Step < chat[j].Step })
	// By seq, then call id: a resume's denied calls have no seq (-1),
	// and the backends store spans in no order a reader can rely on.
	sort.SliceStable(tools, func(i, j int) bool {
		if tools[i].Seq != tools[j].Seq {
			return tools[i].Seq < tools[j].Seq
		}
		return tools[i].CallID < tools[j].CallID
	})
	return chat, tools
}

// parallelismOf reads a run's request records' Parallelism dials
// (contractRun.Parallelism).
func parallelismOf(t testing.TB, db obsdb.DB, id string) []int {
	t.Helper()
	reqs, err := db.Requests(context.Background(), id, obsdb.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, r := range reqs {
		if n := r.Body.Parallelism; n > 0 && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// attemptsOf reads a run's own attempt spans and its root's
// weft.output.type (contractRun.Attempts, OutputType).
func attemptsOf(spans []obsdb.Span, id string) ([]string, string) {
	type row struct {
		step, n int64
		line    string
	}
	var rows []row
	var outType string
	for _, sp := range spans {
		if sp.Attrs["weft.run.id"] != id {
			continue
		}
		if sp.Attrs["gen_ai.operation.name"] == "invoke_agent" {
			outType, _ = sp.Attrs["weft.output.type"].(string)
		}
		if sp.Name != "attempt" {
			continue
		}
		step, _ := sp.Attrs["weft.step.index"].(int64)
		n, _ := sp.Attrs["weft.attempt.index"].(int64)
		line := fmt.Sprintf("step %d attempt %d %s", step, n, map[int]string{0: "unset", 1: "ok", 2: "error"}[int(sp.StatusCode)])
		if e, _ := sp.Attrs["error.type"].(string); e != "" {
			line += " " + e
		}
		if g, _ := sp.Attrs["weft.attempt.giveup_reason"].(string); g != "" {
			line += " giveup " + g
		}
		rows = append(rows, row{step, n, line})
	}
	slices.SortFunc(rows, func(a, b row) int {
		if a.step != b.step {
			return int(a.step - b.step)
		}
		return int(a.n - b.n)
	})
	var out []string
	for _, r := range rows {
		out = append(out, r.line)
	}
	return out, outType
}

// wireOf reads a run's request records' wire facts (contractRun.Wire).
func wireOf(t testing.TB, db obsdb.DB, id string) []string {
	t.Helper()
	reqs, err := db.Requests(context.Background(), id, obsdb.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range reqs {
		w := r.Body.Wire
		if w == nil {
			continue
		}
		line := fmt.Sprintf("%s keys=%s headers=%s", w.ServerAddress, strings.Join(w.ExtraBodyKeys, ","), strings.Join(w.ExtraHeaders, ","))
		if w.Dropped > 0 {
			line += fmt.Sprintf(" dropped=%d", w.Dropped)
		}
		if !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

// sourcesOf reads a run's tools records' origins in parts
// (contractRun.Sources).
func sourcesOf(t testing.TB, db obsdb.DB, id string) []string {
	t.Helper()
	cats, err := db.Catalogs(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var out []string
	add := func(l string) {
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	for _, c := range cats {
		for _, e := range c.Tools {
			if d := e.SourceDetail; d != nil {
				add(fmt.Sprintf("%s %s server=%s transport=%s prefix=%s remote=%s", e.Name, e.Source, d.Server, d.Transport, d.Prefix, d.RemoteName))
			}
		}
		for _, k := range c.Skipped {
			add(fmt.Sprintf("skipped %s from %s: %s", k.Name, k.Source, k.Reason))
		}
		if c.SkippedMore > 0 {
			add(fmt.Sprintf("skipped %d more", c.SkippedMore))
		}
	}
	slices.Sort(out)
	return out
}

// onionOf reads a run's layer spans and repair events (contractRun's
// Layers and Repairs).
func onionOf(spans []obsdb.Span) (layers, repairs []string) {
	names := map[string]string{}
	for _, s := range spans {
		names[s.SpanID] = s.Name
	}
	for _, s := range spans {
		if strings.HasPrefix(s.Name, "layer ") && strAttr(s.Attrs, "weft.layer.name") != "" {
			l := fmt.Sprintf("%s %d %s under %s %s", strAttr(s.Attrs, "weft.layer.kind"), intAttr(s.Attrs, "weft.layer.index", -1),
				strAttr(s.Attrs, "weft.layer.name"), names[s.ParentSpanID], statusWord(s.StatusCode))
			if et := strAttr(s.Attrs, "error.type"); et != "" {
				l += " " + et
			}
			layers = append(layers, l)
		}
		for _, ev := range s.Events {
			if ev.Name != "weft.repair" {
				continue
			}
			r := fmt.Sprintf("%v %v %v→%v", ev.Attrs["gen_ai.tool.call.id"], ev.Attrs["weft.repair.kind"],
				ev.Attrs["weft.repair.bytes_before"], ev.Attrs["weft.repair.bytes_after"])
			if o, ok := ev.Attrs["weft.repair.original"]; ok {
				r += fmt.Sprintf(" original %q", fmt.Sprint(o))
			}
			repairs = append(repairs, r)
		}
		for _, ev := range s.Events {
			if ev.Name == "weft.panic" {
				repairs = append(repairs, fmt.Sprintf("panic on %s: stack %q", s.Name, fmt.Sprint(ev.Attrs["weft.panic.stack"])))
			}
		}
	}
	slices.Sort(layers)
	slices.Sort(repairs)
	return layers, repairs
}

func statusWord(code int) string {
	switch code {
	case 1:
		return "ok"
	case 2:
		return "error"
	}
	return "unset"
}

func strAttr(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// boolAttr reads a boolean attribute as either backend returns it: a
// bool, or ClickHouse's stringified "true".
func boolAttr(m map[string]any, k string) bool {
	switch v := m[k].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

func intAttr(m map[string]any, k string, def int64) int64 {
	switch v := m[k].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return def
}

// runHoles is the run-level badge set a reader shows (weft's ADR 0028 §11),
// sorted: not_recorded from the run row's reading table
// (RunRow.RequestsHole) or a spans-only run (LostRecordsHole), gap from
// a dropped record tail (TailLostHole) or transcript batch
// (MessagesLostHole), derived from the row's mark (weft's record contract §9),
// interrupted from the derived status,
// max_tokens from the stop reason, stripped and truncated from the
// events' content marks, gap from the event counter's holes, compacted
// from a run-scope view.
func runHoles(t testing.TB, db obsdb.DB, r obsdb.RunRow, hasSpans bool) ([]obsdb.Hole, []string) {
	t.Helper()
	ctx := context.Background()
	set := map[obsdb.Hole]bool{}
	var causes []string
	if h, cause := obsdb.LostRecordsHole(r, hasSpans); h != "" {
		// not_recorded, cause no_logger: spans stored, no record, nothing
		// emitted; gap, cause events_lost: the root says some were (weft's
		// record contract §7)
		set[h] = true
		causes = append(causes, string(h)+":"+string(cause))
	}
	if h, cause := obsdb.TailLostHole(r); h != "" {
		// gap, cause events_lost: fewer stored than the root's
		// weft.run.events; tail_lost before the count (weft's record contract §7)
		set[h] = true
		causes = append(causes, string(h)+":"+string(cause))
	}
	if h, cause := obsdb.MessagesLostHole(r); h != "" {
		// gap, cause messages_lost: some growth messages records stored,
		// fewer than the root's weft.run.messages (weft's record contract §7)
		set[h] = true
		causes = append(causes, string(h)+":"+string(cause))
	}
	if h := r.RequestsHole(); h != "" {
		set[h] = true // derived for a derived run, in place of not_recorded (weft's record contract §9)
	}
	if r.Derived {
		set[obsdb.HoleDerived] = true
	}
	if r.Status == obsdb.StatusInterrupted {
		set[obsdb.HoleInterrupted] = true
	}
	if r.StopReason == string(core.StopMaxTokens) {
		set[obsdb.HoleMaxTokens] = true
	}
	if r.Problems.MetadataDropped > 0 {
		// truncated, cause metadata_cap: the core's metadata limits
		// dropped pairs (weft's record contract §7)
		set[obsdb.HoleTruncated] = true
		causes = append(causes, string(obsdb.HoleTruncated)+":"+string(obsdb.CauseMetadataCap))
	}
	for after := int64(-1); ; {
		page, err := db.Events(ctx, r.ID, after, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range page.Events {
			switch {
			case ev.Content == "stripped" || ev.Content == "none":
				set[obsdb.HoleStripped] = true
			case ev.TruncatedBytes > 0:
				set[obsdb.HoleTruncated] = true
			}
		}
		if len(page.Gaps) > 0 {
			set[obsdb.HoleGap] = true
		}
		if page.NextAfter == nil {
			break
		}
		after = *page.NextAfter
	}
	cs, err := db.Compactions(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Scope == obsdb.CompactionRun {
			set[obsdb.HoleCompacted] = true
		}
	}
	out := []obsdb.Hole{}
	for _, h := range obsdb.Holes() {
		if set[h] {
			out = append(out, h)
		}
	}
	return out, slices.Compact(causes)
}

// openFreshClickHouse opens the ClickHouse backend on a brand-new
// database derived from WEFT_CLICKHOUSE_DSN and drops it when the test
// ends — obsdb/clickhouse's conformance helper, copied (that one lives
// in another test package). It opens with a 30-year TTL on both
// classes: the fixtures are dated 2026-10-01 (fixtureEpoch), and the
// default windows (30 days of content, 90 of runs, cut at read time,
// deleted at insert and merge time) would expire them on the calendar.
// 30 years keeps LastSeen plus the window under DateTime's 2106 ceiling.
func openFreshClickHouse(t *testing.T) obsdb.DB {
	db, _ := freshClickHouse(t)
	return db
}

// freshClickHouse is openFreshClickHouse with a connection of its own to
// the new database, for a test that reads the tables themselves.
func freshClickHouse(t testing.TB) (obsdb.DB, driver.Conn) {
	t.Helper()
	base := os.Getenv("WEFT_CLICKHOUSE_DSN")
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("dsn: %v", err)
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "weft_" + hex.EncodeToString(suffix)
	opts, err := ch.ParseDSN(base)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	admin, err := ch.Open(opts)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := admin.Exec(context.Background(), fmt.Sprintf("CREATE DATABASE `%s`", name)); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u.Path = "/" + name
	const testTTL = 30 * 365 * 24 * time.Hour
	db, err := clickhouse.Open(u.String(), clickhouse.TTL(testTTL, testTTL))
	if err != nil {
		_ = admin.Exec(context.Background(), fmt.Sprintf("DROP DATABASE `%s`", name))
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		if err := admin.Exec(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name)); err != nil {
			t.Logf("drop database %s: %v", name, err)
		}
		_ = admin.Close()
	})
	own := *opts
	own.Auth.Database = name
	conn, err := ch.Open(&own)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return db, conn
}

// --- the doc pin ---

// TestRecordContractDocNames pins weft's record contract to the code
// both ways: every weft.* and gen_ai.* name the doc spells in
// backticks is a string the emitters or the readers spell or build
// (weft's core, otel, thread and internal, builtNames; obsdb, and the read server api/http/v1, where the step 3 move
// left read logic such as weft.replay.view's; every package under them —
// non-test sources), and every attribute name obsdb/model.go spells is
// in the doc. Names are matched in any case and with hyphens, so a
// misspelt `weft.forked-from` is caught, not skipped. A `weft.x.*`
// family needs one name under it. notEmitted is the known
// differences, each with its reason; an entry that no longer holds fails.
func TestRecordContractDocNames(t *testing.T) {
	doc, err := os.ReadFile(weftsrc.Path(t, "docs/record-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	code := map[string]bool{}
	lit := regexp.MustCompile(`"((?:weft|gen_ai)\.[A-Za-z0-9_.-]+)"`)
	for _, root := range []string{weftsrc.Path(t, "core"), weftsrc.Path(t, "otel"), weftsrc.Path(t, "thread"), weftsrc.Path(t, "internal"), ".", "../api/http/v1"} {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != root && (d.Name() == "testdata" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range lit.FindAllSubmatch(b, -1) {
				code[string(m[1])] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The gen_ai.* keys the core writes through semconv constants
	// (go.opentelemetry.io/otel/semconv/v1.41.0), not literals: the
	// readers spell them, except the two mirrors below.
	code["session.id"], code["user.id"] = true, true
	for _, k := range builtNames(t) {
		code[k] = true
	}

	inDoc := docAttrNames(doc)
	for s := range inDoc {
		if fam, ok := strings.CutSuffix(s, ".*"); ok {
			found := false
			for k := range code {
				if strings.HasPrefix(k, fam+".") {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("doc names family `%s`, no name under it is in the code", s)
			}
			continue
		}
		if !code[s] && notEmitted[s] == "" && !retiredRow(doc, "`"+s+"`") {
			t.Errorf("doc names `%s`, which no emitter or reader spells", s)
		}
	}
	for s, why := range notEmitted {
		if code[s] || !inDoc[s] {
			t.Errorf("notEmitted lists %q (%s): spelt by code %v, in the doc %v; drop it", s, why, code[s], inDoc[s])
		}
	}
	model, err := os.ReadFile("model.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range lit.FindAllSubmatch(model, -1) {
		if k := string(m[1]); !inDoc[k] {
			t.Errorf("obsdb/model.go spells %q, docs/record-contract.md does not name it", k)
		}
	}
	if len(inDoc) < 60 {
		t.Errorf("the doc names %d attributes; the parse found too few to trust", len(inDoc))
	}
}

// notEmitted are the names the doc keeps for data stored by an older weft.
var notEmitted = map[string]string{
	"weft.thread.approval.refused": "session format 7 and before; now evidence on weft.thread.approval.decision",
	"weft.public_id":               "session format 7 and before; now weft.session.public_id",
	"weft.turn.parent":             "session format 7 and before",
	"weft.session.branch":          "session format 7 and before",
	"weft.thread.helper.call":      "before weft 0.29; now weft.thread.subagent.call",
	"weft.thread.helper.result":    "before weft 0.29; now weft.thread.subagent.result",
	"weft.thread.pool.delegate":    "before weft 0.27; now weft.thread.subagent.call",
	"weft.thread.pool.retire":      "before weft 0.27; now weft.thread.subagent.result",
}

// builtNames are the names weft's session engine puts together instead of
// writing out: weft.thread.<kind> for each record kind, and the metadata
// keys under core's reserved prefix.
func builtNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, k := range threadKinds(t) {
		names = append(names, "weft.thread."+k)
	}
	b, err := os.ReadFile(weftsrc.Path(t, "internal/engine/tree.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`ReservedMetaPrefix \+ "([a-z_.]+)"`).FindAllSubmatch(b, -1) {
		names = append(names, "weft."+string(m[1]))
	}
	return names
}

// threadKinds are the session record kinds weft's engine declares
// (internal/engine/observe.go's rec constants).
func threadKinds(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(weftsrc.Path(t, "internal/engine/observe.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"weft.thread."+r.kind`)) {
		t.Fatal("weft's internal/engine/observe.go no longer builds weft.thread.<kind>: read the kinds from where it does")
	}
	var kinds []string
	for _, m := range regexp.MustCompile(`(?m)^\trec[A-Z]\w* += "([a-z.]+)"`).FindAllSubmatch(b, -1) {
		kinds = append(kinds, string(m[1]))
	}
	if len(kinds) < 10 {
		t.Fatalf("found %d session record kinds in weft's observe.go, too few to trust: %v", len(kinds), kinds)
	}
	return kinds
}

// docAttrNames is every weft.* and gen_ai.* name weft's record contract
// spells in backticks (a `weft.x.*` family as written; the first word
// of `weft.content = stripped`).
func docAttrNames(doc []byte) map[string]bool {
	tick := regexp.MustCompile("`([^`\n]+)`")
	name := regexp.MustCompile(`^(?:weft|gen_ai)\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*(\.\*)?$`)
	inDoc := map[string]bool{}
	for _, m := range tick.FindAllSubmatch(doc, -1) {
		s := strings.TrimSpace(string(m[1]))
		s, _, _ = strings.Cut(s, " ")
		if name.MatchString(s) {
			inDoc[s] = true
		}
	}
	return inDoc
}

// TestRecordContractMigrationNames pins the stores' schemas to
// docs/record-contract.md: every weft.* or gen_ai.* attribute
// name a SQLite or ClickHouse migration spells in a string literal —
// a materialised column, a backfill, a view's filter — is a name the doc
// gives in backticks. A prefix (a LIKE 'weft.thread.%' pattern,
// spelt with its trailing dot) is not a name and is skipped.
func TestRecordContractMigrationNames(t *testing.T) {
	doc, err := os.ReadFile(weftsrc.Path(t, "docs/record-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	inDoc := docAttrNames(doc)
	lit := regexp.MustCompile(`['"]((?:weft|gen_ai)\.[A-Za-z0-9_.-]*[A-Za-z0-9_-])['"]`)
	seen := map[string]bool{}
	for _, dir := range []string{"sqlite/migrations", "clickhouse/migrations"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no migrations under obsdb/%s", dir)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range lit.FindAllSubmatch(b, -1) {
				k := string(m[1])
				seen[k] = true
				if !inDoc[k] {
					t.Errorf("obsdb/%s spells %q, which docs/record-contract.md does not name", f, k)
				}
			}
		}
	}
	if len(seen) < 60 {
		t.Errorf("the migrations spell %d attribute names; the parse found too few to trust", len(seen))
	}
}

// retiredPackages are the weftbase packages the rebuild deleted (the
// runtime link and the request scope). weft's docs/record-contract.md
// still has rows whose names only they emitted, and §10 rows whose
// fixtures only they drove; until the doc drops those rows, a row whose
// text names one of these is not pinned to code or fixture.
var retiredPackages = []string{"`weftbase/runtime`", "`weftbase/scope`", "`scope.WithFlow`"}

// retiredRow reports whether doc's table row led by cell (a backticked
// name) names a retired package.
func retiredRow(doc []byte, cell string) bool {
	for _, line := range strings.Split(string(doc), "\n") {
		if !strings.HasPrefix(line, "| "+cell+" |") {
			continue
		}
		for _, p := range retiredPackages {
			if strings.Contains(line, p) {
				return true
			}
		}
	}
	return false
}

// --- the generator (-update-contract) ---

// genCase is one real-pipeline case: run drives agents under the
// pipeline and returns the core run ids it made (nil: a session, whose
// runs weft names), which the capture must name; edit, when set, rewrites
// the captured export (what a lossy destination would have done to it).
// What the case is and what a store must answer are written by hand in
// its expect.json: the generator never reads a store.
type genCase struct {
	name string
	// session marks a case of weft/thread sessions.
	session bool
	dest    []otel.DestOption
	// firstParty marks the OTLP destination otel.FirstParty (content
	// on, raw bodies eligible), and start adds pipeline options: the
	// development detail level reaches a first-party destination
	// alone.
	firstParty bool
	start      []otel.Option
	run        func(t *testing.T, ctx context.Context, p *otel.Pipeline, c *otlpCapture) []string
	edit       func(tr *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest)
}

// fixtureEpoch is where every generated case's clock starts:
// 2026-10-01T09:00:00Z plus the case's minute.
var fixtureEpoch = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

func generateContract(t *testing.T) {
	t.Setenv("WEFT_MODEL_REQUESTS", "deny")
	for i, gc := range genCases() {
		t.Run("generate/"+gc.name, func(t *testing.T) { // a Worker stops with its case
			captureCase(t, gc, fixtureEpoch.Add(time.Duration(i)*time.Minute), filepath.Join(contractDir, gc.name))
		})
	}
}

// captureCase runs one case under a pipeline exporting OTLP/HTTP to a
// loopback receiver and writes what arrived as the case's OTLP/JSON.
func captureCase(t *testing.T, gc genCase, epoch time.Time, dir string) {
	t.Helper()
	ctx := context.Background()
	c := &otlpCapture{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	c.url = srv.URL
	dest := otel.OTLP(srv.URL, gc.dest...)
	if gc.firstParty {
		dest = otel.OTLP(srv.URL, append([]otel.DestOption{otel.FirstParty()}, gc.dest...)...)
	}
	opts := append([]otel.Option{otel.NoGlobal(), otel.NoEnv(), otel.Heartbeat(time.Hour),
		otel.Service("contract-app"), dest}, gc.start...)
	p, err := local.Start(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	ids := gc.run(t, ctx, p, c)
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	tr, lg := c.merged()
	if gc.edit != nil {
		gc.edit(tr, lg)
	}
	for _, id := range ids {
		if !strings.Contains(tr.String(), id) {
			t.Fatalf("%s: no span names run %s", gc.name, id)
		}
	}
	normaliseCase(tr, lg, epoch, gc.session)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeOTLP(t, filepath.Join(dir, "traces.json"), tr)
	if len(lg.ResourceLogs) > 0 {
		writeOTLP(t, filepath.Join(dir, "logs.json"), lg)
	}
}

// otlpCapture is the loopback OTLP/HTTP receiver: it keeps every
// export request until frozen (the interrupted case's "process died
// here"), answering every post 200.
type otlpCapture struct {
	url    string
	mu     sync.Mutex
	frozen bool
	traces []*coltracepb.ExportTraceServiceRequest
	logs   []*collogspb.ExportLogsServiceRequest
}

func (c *otlpCapture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = zr
	}
	b, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var resp proto.Message
	c.mu.Lock()
	switch r.URL.Path {
	case "/v1/traces":
		req := new(coltracepb.ExportTraceServiceRequest)
		err = proto.Unmarshal(b, req)
		if err == nil && !c.frozen {
			c.traces = append(c.traces, req)
		}
		resp = new(coltracepb.ExportTraceServiceResponse)
	case "/v1/logs":
		req := new(collogspb.ExportLogsServiceRequest)
		err = proto.Unmarshal(b, req)
		if err == nil && !c.frozen {
			c.logs = append(c.logs, req)
		}
		resp = new(collogspb.ExportLogsServiceResponse)
	default:
		err = fmt.Errorf("unexpected path %s", r.URL.Path)
	}
	c.mu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, _ := proto.Marshal(resp)
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(out)
}

func (c *otlpCapture) freeze() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frozen = true
}

// merged is every captured request folded into one per signal, in
// arrival order.
func (c *otlpCapture) merged() (*coltracepb.ExportTraceServiceRequest, *collogspb.ExportLogsServiceRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tr, lg := new(coltracepb.ExportTraceServiceRequest), new(collogspb.ExportLogsServiceRequest)
	for _, r := range c.traces {
		tr.ResourceSpans = append(tr.ResourceSpans, r.ResourceSpans...)
	}
	for _, r := range c.logs {
		lg.ResourceLogs = append(lg.ResourceLogs, r.ResourceLogs...)
	}
	return tr, lg
}

// normaliseCase makes a capture byte-stable across regenerations, so
// `-update-contract` with no code change leaves `git diff` empty:
//
//   - the export is folded to one ResourceSpans/ResourceLogs per
//     (resource, scope) — batch boundaries and arrival order vary;
//   - every timestamp is replaced by its position in its signal's
//     construction order (rankTimes): records by arrival, spans
//     depth-first in structural order, 1 ms apart from epoch — no raw
//     time decides a position, so no clock's resolution or race shows;
//   - the measured durations the core writes as numbers (weft.ttft_ms,
//     weft.latency_ms, step_finish's latency_ms/ttft_ms) become 1 when
//     set — ceilMS's floor, so presence is kept;
//   - the framework version (resource and record weft.version, the
//     instrumentation scope's version) becomes fixtureVersion;
//   - ids are renumbered in first-seen order (spans first, then
//     records): trace ids 7ace…<n> (32 hex), span ids 5ba0…<n> (16 hex),
//     weft's 32-hex run ids a110…<n> — the shapes kept, so a derived id
//     (<parent>/<step>/<call>) keeps its form; and
//     weft.manifest.hash values (which embed tool definitions' file:line,
//     so they move with this file) become 3a21f…<n> (64 hex), and so do
//     compaction hashes, which cover random record ids;
//   - the ids weft draws at random for a session's records, steps, waits
//     and grants, and the child session ids made from them, are numbered
//     in first-seen order, their first letter kept (sessionID).
//
// A turn's id and trace id stay (session): they come from fixed keys
// (obsdbtest.Threads), and a reader must be able to work out the trace id
// from the session and the turn id. A child session's id is drawn at
// random, and its turns' ids are made from it: a turn that wrote a record
// is numbered too, and its trace id worked out again from both numbers.
func normaliseCase(tr *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest, epoch time.Time, session bool) {
	foldTraces(tr)
	foldLogs(lg)
	rankTimes(tr, lg, epoch, session)

	traceIDs, spanIDs := map[string][]byte{}, map[string][]byte{}
	for _, rs := range tr.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				if session && kvString(s.Attributes, "weft.turn") != "" && kvString(s.Attributes, "weft.session.parent") == "" {
					traceIDs[string(s.TraceId)] = s.TraceId
				}
			}
		}
	}
	drawn, nDrawn := map[string]string{}, map[string]int{}
	own := func(id string) string {
		if !session {
			return id
		}
		if drawn[id] == "" {
			nDrawn[id[:1]]++
			drawn[id] = fmt.Sprintf("%s%0*d", id[:1], len(id)-1, nDrawn[id[:1]])
		}
		return drawn[id]
	}
	var pairs []string
	childTurns := map[string]bool{}
	for _, rl := range lg.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, r := range sl.GetLogRecords() {
				id := kvString(r.Attributes, "weft.run.id")
				if !session || kvString(r.Attributes, "weft.record") != "thread" || kvString(r.Attributes, "weft.session.parent") == "" || childTurns[id] {
					continue
				}
				childTurns[id] = true
				child, turn := kvString(r.Attributes, "weft.session.id"), fmt.Sprintf("t:%032x", len(childTurns))
				pairs = append(pairs, id, turn)
				was, err := hex.DecodeString(obsdb.TurnTrace(obsdb.SessionKey{ID: child}, id))
				now, err2 := hex.DecodeString(obsdb.TurnTrace(obsdb.SessionKey{ID: own(child)}, turn))
				if err != nil || err2 != nil {
					panic("obsdb.TurnTrace is not hex")
				}
				traceIDs[string(was)] = now
			}
		}
	}
	next := map[string]int{}
	mapID := func(m map[string][]byte, id []byte, prefix string, width int) []byte {
		if len(id) == 0 {
			return id
		}
		if v, ok := m[string(id)]; ok {
			return v
		}
		next[prefix]++
		h := fmt.Sprintf("%s%0*x", prefix, width-len(prefix), next[prefix])
		v, _ := hex.DecodeString(h)
		m[string(id)] = v
		return v
	}
	seen := map[string]bool{}
	runHex := regexp.MustCompile(`^[0-9a-f]{32}$`)
	nRun, nManifest := 0, 0
	addRun := func(id string) {
		base, _, _ := strings.Cut(id, "/")
		if !seen[base] && runHex.MatchString(base) {
			nRun++
			seen[base] = true
			pairs = append(pairs, base, fmt.Sprintf("a110%028x", nRun))
		}
	}
	idAttrs := func(kvs []*commonpb.KeyValue) {
		for _, kv := range kvs {
			switch kv.GetKey() {
			case "weft.run.id", "weft.parent.run.id":
				addRun(kv.GetValue().GetStringValue())
			case "weft.manifest.hash", "weft.compaction.hash":
				// The manifest names each tool's definition file:line
				// (core/manifest.go toolSource), so it moves with this
				// file's line numbers: renumbered like an id.
				if h := kv.GetValue().GetStringValue(); h != "" && !seen[h] {
					nManifest++
					seen[h] = true
					pairs = append(pairs, h, fmt.Sprintf("3a21f%059x", nManifest))
				}
			}
		}
	}
	for _, rs := range tr.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				s.TraceId = mapID(traceIDs, s.TraceId, "7ace", 32)
				s.SpanId = mapID(spanIDs, s.SpanId, "5ba0", 16)
				idAttrs(s.Attributes)
			}
			for _, s := range ss.GetSpans() {
				s.ParentSpanId = mapID(spanIDs, s.ParentSpanId, "5ba0", 16)
			}
		}
	}
	// A span's links (a remote caller's) name spans of
	// another trace the capture may hold: renumbered after every span.
	for _, rs := range tr.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				for _, l := range s.GetLinks() {
					l.TraceId = mapID(traceIDs, l.TraceId, "7ace", 32)
					l.SpanId = mapID(spanIDs, l.SpanId, "5ba0", 16)
				}
			}
		}
	}
	for _, rl := range lg.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, r := range sl.GetLogRecords() {
				r.TraceId = mapID(traceIDs, r.TraceId, "7ace", 32)
				r.SpanId = mapID(spanIDs, r.SpanId, "5ba0", 16)
				idAttrs(r.Attributes)
			}
		}
	}
	ren := strings.NewReplacer(pairs...)

	duration := regexp.MustCompile(`"(latency_ms|ttft_ms)":[1-9][0-9]*`)
	var fix func(v *commonpb.AnyValue)
	fix = func(v *commonpb.AnyValue) {
		switch x := v.GetValue().(type) {
		case *commonpb.AnyValue_StringValue:
			x.StringValue = sessionID.ReplaceAllStringFunc(duration.ReplaceAllString(ren.Replace(x.StringValue), `"$1":1`), own)
		case *commonpb.AnyValue_ArrayValue:
			for _, e := range x.ArrayValue.GetValues() {
				fix(e)
			}
		case *commonpb.AnyValue_KvlistValue:
			for _, kv := range x.KvlistValue.GetValues() {
				fix(kv.GetValue())
			}
		}
	}
	fixAttrs := func(kvs []*commonpb.KeyValue) {
		for _, kv := range kvs {
			switch kv.GetKey() {
			case "weft.version":
				kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fixtureVersion}}
			case "weft.ttft_ms", "weft.latency_ms", "weft.attempt.wait_ms", "weft.tool.queue_ms":
				if kv.GetValue().GetIntValue() > 0 {
					kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 1}}
				}
			default:
				fix(kv.GetValue())
			}
		}
	}
	for _, rs := range tr.GetResourceSpans() {
		fixAttrs(rs.GetResource().GetAttributes())
		for _, ss := range rs.GetScopeSpans() {
			if ss.GetScope().GetVersion() != "" {
				ss.Scope.Version = fixtureVersion
			}
			for _, s := range ss.GetSpans() {
				fixAttrs(s.Attributes)
				for _, e := range s.GetEvents() {
					fixAttrs(e.Attributes)
				}
				if s.GetStatus() != nil {
					s.Status.Message = ren.Replace(s.Status.Message)
				}
			}
		}
	}
	for _, rl := range lg.GetResourceLogs() {
		fixAttrs(rl.GetResource().GetAttributes())
		for _, sl := range rl.GetScopeLogs() {
			if sl.GetScope().GetVersion() != "" {
				sl.Scope.Version = fixtureVersion
			}
			for _, r := range sl.GetLogRecords() {
				fixAttrs(r.Attributes)
				if r.Body != nil {
					fix(r.Body)
				}
			}
		}
	}
}

// sessionID matches the ids normaliseCase numbers in a session case: a
// letter and 26 base32 characters (records, steps, waits), or a grant's
// or a child session's letter and 32 hex.
var sessionID = regexp.MustCompile(`\b(?:[a-z][a-z2-7]{26}|[cg][0-9a-f]{32})\b`)

// fixtureVersion is the framework version the generated cases carry:
// a release changes the real one, never the fixtures.
const fixtureVersion = "v0.0.0-contract"

// foldTraces merges every ResourceSpans/ScopeSpans sharing a resource
// and scope into one, in first-seen order.
func foldTraces(tr *coltracepb.ExportTraceServiceRequest) {
	type group struct {
		rs *tracepb.ResourceSpans
		ss map[string]*tracepb.ScopeSpans
	}
	var out []*tracepb.ResourceSpans
	groups := map[string]*group{}
	for _, rs := range tr.GetResourceSpans() {
		rk := protoKey(rs.GetResource())
		g, ok := groups[rk]
		if !ok {
			g = &group{rs: &tracepb.ResourceSpans{Resource: rs.GetResource(), SchemaUrl: rs.GetSchemaUrl()}, ss: map[string]*tracepb.ScopeSpans{}}
			groups[rk] = g
			out = append(out, g.rs)
		}
		for _, ss := range rs.GetScopeSpans() {
			sk := protoKey(ss.GetScope()) + "\x00" + ss.GetSchemaUrl()
			dst, ok := g.ss[sk]
			if !ok {
				dst = &tracepb.ScopeSpans{Scope: ss.GetScope(), SchemaUrl: ss.GetSchemaUrl()}
				g.ss[sk] = dst
				g.rs.ScopeSpans = append(g.rs.ScopeSpans, dst)
			}
			dst.Spans = append(dst.Spans, ss.GetSpans()...)
		}
	}
	tr.ResourceSpans = out
}

// foldLogs is foldTraces for log records.
func foldLogs(lg *collogspb.ExportLogsServiceRequest) {
	type group struct {
		rl *logspb.ResourceLogs
		sl map[string]*logspb.ScopeLogs
	}
	var out []*logspb.ResourceLogs
	groups := map[string]*group{}
	for _, rl := range lg.GetResourceLogs() {
		rk := protoKey(rl.GetResource())
		g, ok := groups[rk]
		if !ok {
			g = &group{rl: &logspb.ResourceLogs{Resource: rl.GetResource(), SchemaUrl: rl.GetSchemaUrl()}, sl: map[string]*logspb.ScopeLogs{}}
			groups[rk] = g
			out = append(out, g.rl)
		}
		for _, sl := range rl.GetScopeLogs() {
			sk := protoKey(sl.GetScope()) + "\x00" + sl.GetSchemaUrl()
			dst, ok := g.sl[sk]
			if !ok {
				dst = &logspb.ScopeLogs{Scope: sl.GetScope(), SchemaUrl: sl.GetSchemaUrl()}
				g.sl[sk] = dst
				g.rl.ScopeLogs = append(g.rl.ScopeLogs, dst)
			}
			dst.LogRecords = append(dst.LogRecords, sl.GetLogRecords()...)
		}
	}
	lg.ResourceLogs = out
}

// rankTimes replaces every timestamp by a position that no clock
// decides. A span and a record emitted on different goroutines (a tool's
// execute_tool end and the loop's tool_finish record) race, so any rank
// taken from raw times — distinct values or slots with a tiebreak — flips
// between regenerations on a coarse clock (macOS ticks in µs), and the
// order of a tie cannot be told from the data. So each signal keeps the
// order it has by construction:
//
//   - records keep their arrival order — the logs pipeline exports them
//     first in, first out, in emission order — and the j-th gets epoch +
//     j ms as its time and its observed time; a session's own records
//     (another scope) are merged in where they were emitted, which
//     orderedLogs makes the same every time;
//   - spans are walked depth-first from the roots (a span whose parent was
//     not exported is a root), the roots trace by trace (a session's as
//     they began: its worker runs one thing at a time), siblings in
//     structural order (spanOrder: run id shape, step, chat before
//     execute_tool, attempt, tool seq, name — no raw time unless all of
//     those tie), each span's start, its events, its children, then its
//     end taking the next slot, the i-th slot epoch + i ms; a child that
//     began after its parent ended (a session's tool call, under the
//     model step that asked for it) comes after that end; the spans are
//     then listed by start.
//
// Within a signal every ordering is the run's own; across the two
// signals the times are not comparable (a span's start and a record's
// time may coincide), which no run-row rule the fixtures pin depends on
// beyond min/max — started, finished, last_seen — and those are stable.
func rankTimes(tr *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest, epoch time.Time, session bool) {
	at := func(i int) uint64 { return uint64(epoch.Add(time.Duration(i) * time.Millisecond).UnixNano()) }
	for _, rl := range lg.GetResourceLogs() {
		var recs []*logspb.LogRecord
		slices.SortStableFunc(rl.ScopeLogs, func(a, b *logspb.ScopeLogs) int { return cmp.Compare(a.GetScope().GetName(), b.GetScope().GetName()) })
		for _, sl := range rl.GetScopeLogs() {
			i := 0
			for _, r := range sl.GetLogRecords() { // a merge: each scope's own order stays
				for i < len(recs) && recs[i].ObservedTimeUnixNano <= r.ObservedTimeUnixNano {
					i++
				}
				recs = slices.Insert(recs, i, r)
				i++
			}
		}
		for j, r := range recs {
			r.TimeUnixNano, r.ObservedTimeUnixNano = at(j), at(j)
		}
	}
	for _, rs := range tr.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			byID, began := map[string]*tracepb.Span{}, map[string]uint64{}
			for _, s := range ss.GetSpans() {
				byID[string(s.SpanId)] = s
				if t, ok := began[string(s.TraceId)]; !ok || s.StartTimeUnixNano < t {
					began[string(s.TraceId)] = s.StartTimeUnixNano
				}
			}
			children := map[string][]*tracepb.Span{}
			var roots []*tracepb.Span
			for _, s := range ss.GetSpans() {
				if _, ok := byID[string(s.ParentSpanId)]; ok && len(s.ParentSpanId) > 0 {
					children[string(s.ParentSpanId)] = append(children[string(s.ParentSpanId)], s)
				} else {
					roots = append(roots, s)
				}
			}
			i := 0
			var walk func([]*tracepb.Span)
			walk = func(level []*tracepb.Span) {
				for _, s := range level {
					inside, after := []*tracepb.Span{}, []*tracepb.Span{}
					for _, c := range children[string(s.SpanId)] {
						if c.StartTimeUnixNano >= s.EndTimeUnixNano {
							after = append(after, c)
						} else {
							inside = append(inside, c)
						}
					}
					s.StartTimeUnixNano = at(i)
					i++
					for _, e := range s.GetEvents() {
						e.TimeUnixNano = at(i)
						i++
					}
					slices.SortStableFunc(inside, spanOrder)
					slices.SortStableFunc(after, spanOrder)
					walk(inside)
					s.EndTimeUnixNano = at(i)
					i++
					walk(after)
				}
			}
			if session { // turns, their steps and calls: one after the other
				slices.SortStableFunc(roots, func(a, b *tracepb.Span) int { return cmp.Compare(a.StartTimeUnixNano, b.StartTimeUnixNano) })
				walk(roots)
				roots = nil
			}
			for len(roots) > 0 { // trace by trace, as they began
				first := slices.MinFunc(roots, func(a, b *tracepb.Span) int {
					return cmp.Compare(began[string(a.TraceId)], began[string(b.TraceId)])
				}).TraceId
				var level, rest []*tracepb.Span
				for _, s := range roots {
					if bytes.Equal(s.TraceId, first) {
						level = append(level, s)
					} else {
						rest = append(rest, s)
					}
				}
				slices.SortStableFunc(level, spanOrder)
				walk(level)
				roots = rest
			}
			slices.SortStableFunc(ss.Spans, func(a, b *tracepb.Span) int {
				return cmp.Compare(a.StartTimeUnixNano, b.StartTimeUnixNano)
			})
		}
	}
}

// orderedLogs is the pipeline's logger provider for a case: a session
// writes its own records on a goroutine of its own, so one could land
// before or after the next run's first record. Each run_start waits a
// moment first, and what the session recorded before the run arrives
// before it on every regeneration.
type orderedLogs struct{ otellog.LoggerProvider }

func (o orderedLogs) Logger(name string, opts ...otellog.LoggerOption) otellog.Logger {
	return orderedLogger{o.LoggerProvider.Logger(name, opts...)}
}

// Unwrap leads the core to the pipeline's own markers (DevDetail).
func (o orderedLogs) Unwrap() otellog.LoggerProvider { return o.LoggerProvider }

type orderedLogger struct{ otellog.Logger }

func (o orderedLogger) Emit(ctx context.Context, r otellog.Record) {
	for kv := range r.WalkAttributes {
		if kv.Key == "weft.event.type" && kv.Value.AsString() == "run_start" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	o.Logger.Emit(ctx, r)
}

// spanOrder orders sibling spans by what they are, never by when a
// clock said they happened unless nothing else separates them: the run
// id's shape (a Subagent child's, "" for any other), the step, the operation
// (an agent run, then a model call, then a tool call — a step's chat
// span precedes its execute_tool spans), the attempt, the tool seq, the
// name, and only then the raw start.
func spanOrder(a, b *tracepb.Span) int {
	op := func(s *tracepb.Span) int {
		switch {
		case strings.HasPrefix(s.GetName(), "invoke_agent"):
			return 0
		case strings.HasPrefix(s.GetName(), "chat"):
			return 1
		case s.GetName() == "attempt":
			return 2
		case strings.HasPrefix(s.GetName(), "execute_tool"):
			return 3
		}
		return 4
	}
	num := func(s *tracepb.Span, k string) int64 {
		var n int64 = -1
		_, _ = fmt.Sscan(kvText(s.Attributes, k), &n)
		return n
	}
	if c := strings.Compare(runShape(kvText(a.Attributes, "weft.run.id")), runShape(kvText(b.Attributes, "weft.run.id"))); c != 0 {
		return c
	}
	for _, k := range []string{"weft.step.index"} {
		if c := cmp.Compare(num(a, k), num(b, k)); c != 0 {
			return c
		}
	}
	if c := op(a) - op(b); c != 0 {
		return c
	}
	for _, k := range []string{"weft.attempt.index", "weft.tool.seq"} {
		if c := cmp.Compare(num(a, k), num(b, k)); c != 0 {
			return c
		}
	}
	if c := strings.Compare(a.GetName(), b.GetName()); c != 0 {
		return c
	}
	return cmp.Compare(a.StartTimeUnixNano, b.StartTimeUnixNano)
}

// runShape is a run id with its random part removed — "" for a plain
// run, "/0/call_1" for a Subagent child — a tiebreak that is the same
// on every regeneration.
func runShape(id string) string {
	if i := strings.Index(id, "/"); i >= 0 {
		return id[i:]
	}
	return ""
}

// kvText is an attribute's value as text: a string as itself, an int
// in decimal, "" when absent.
func kvText(kvs []*commonpb.KeyValue, key string) string {
	for _, kv := range kvs {
		if kv.GetKey() != key {
			continue
		}
		switch v := kv.GetValue().GetValue().(type) {
		case *commonpb.AnyValue_StringValue:
			return v.StringValue
		case *commonpb.AnyValue_IntValue:
			return fmt.Sprint(v.IntValue)
		case *commonpb.AnyValue_BoolValue:
			return fmt.Sprint(v.BoolValue)
		}
	}
	return ""
}

// protoKey is a message's deterministic encoding, a grouping key.
func protoKey(m proto.Message) string {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	return string(b)
}

// writeOTLP writes a request as OTLP/JSON: protojson, then re-indented
// through encoding/json (protojson's whitespace is deliberately
// unstable) with the trace and span ids rewritten from protojson's
// base64 to the lowercase hex OTLP/JSON specifies.
func writeOTLP(t *testing.T, path string, m proto.Message) {
	t.Helper()
	b, err := protojson.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	hexIDs(v)
	writeJSON(t, path, v)
}

func hexIDs(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			switch k {
			case "traceId", "spanId", "parentSpanId":
				if s, ok := e.(string); ok {
					if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
						x[k] = hex.EncodeToString(raw)
					}
				}
			default:
				hexIDs(e)
			}
		}
	case []any:
		for _, e := range x {
			hexIDs(e)
		}
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// pipelineAgent builds a named agent reporting through p.
func pipelineAgent(p *otel.Pipeline, name string, m core.Model, opts ...core.Option) *core.Agent {
	all := []core.Option{core.Name(name), core.TracerProvider(p.TracerProvider()), core.LoggerProvider(orderedLogs{p.LoggerProvider()})}
	return core.New(m, append(all, opts...)...)
}

type lookupIn struct {
	OrderID string `json:"order_id" jsonschema:"the order to look up"`
}

func lookupTool() *core.ToolDef {
	return core.Tool("lookup_order", "Look up an order by ID.", func(_ context.Context, in lookupIn) (string, error) {
		return "order " + in.OrderID + ": shipped", nil
	}, core.NoApproval())
}

func mustRun(t *testing.T, ctx context.Context, agt *core.Agent, opts ...core.RunOption) *core.RunResult {
	t.Helper()
	res, err := agt.Generate(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func genCases() []genCase {
	content := []otel.DestOption{otel.Content(otel.ContentConfig{})}
	plain := func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
		agt := pipelineAgent(p, "support", wefttest.Script(wefttest.Say("Hello! How can I help?")),
			core.Instructions("You are a support agent."))
		return []string{mustRun(t, ctx, agt, core.Prompt("hi")).ID}
	}
	cases := []genCase{
		{
			name: "plain",
			dest: content,
			run:  plain,
		},
		{
			name: "tool_calls",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool())
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?"), core.Metadata(map[string]string{
					"tenant":           "acme",
					"enduser.id":       "user_42",
					"weft.forked_from": "a1100000000000000000000000000099#1",
				})).ID}
			},
		},
		{
			name: "subagent",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				child := pipelineAgent(p, "researcher", wefttest.Script(wefttest.Say("Order 1234 left the warehouse on Monday.")),
					core.Instructions("You research orders."))
				parent := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "research", Args: `{"prompt":"When did order 1234 ship?"}`}),
					wefttest.Say("It shipped on Monday.")),
					core.Instructions("You are a support agent."),
					core.Subagent("research", "Research a topic in depth.", child, core.NoApproval()))
				res := mustRun(t, ctx, parent, core.Prompt("When did order 1234 ship?"))
				return []string{res.ID, res.ID + "/0/call_1"}
			},
		},
		{
			name: "compacted",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				summarize := core.PrepareStep(func(_ context.Context, step int, req core.ModelRequest) (core.ModelRequest, error) {
					if step == 1 && len(req.Messages) == 3 {
						req.Messages = []core.Message{req.Messages[0], core.User("(summary: order 1234 has shipped)")}
					}
					return req, nil
				})
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool(), summarize)
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
		},
		{
			name: "content_off",
			dest: nil,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool())
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
		},
		{
			name: "max_tokens",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(wefttest.Truncated("Order 1234 has")),
					core.Instructions("You are a support agent."))
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
		},
		{
			name: "interrupted",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, c *otlpCapture) []string {
				entered, release := make(chan struct{}), make(chan struct{})
				slow := core.Tool("lookup_order", "Look up an order by ID.", func(_ context.Context, in lookupIn) (string, error) {
					close(entered)
					<-release
					return "order " + in.OrderID + ": shipped", nil
				}, core.NoApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), slow)
				done := make(chan *core.RunResult, 1)
				go func() {
					res, _ := agt.Generate(ctx, core.Prompt("Where is order 1234?"))
					done <- res
				}()
				<-entered
				if err := p.ForceFlush(ctx); err != nil {
					t.Fatal(err)
				}
				c.freeze() // the process dies here: nothing later arrives
				close(release)
				return []string{(<-done).ID}
			},
		},
		{
			name: "failed",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool(), core.MaxSteps(1))
				_, err := agt.Generate(ctx, core.Prompt("Where is order 1234?"))
				var re *core.RunError
				if !errors.As(err, &re) || !errors.Is(err, core.ErrMaxSteps) {
					t.Fatalf("want a max-steps *RunError, got %v", err)
				}
				return []string{re.Result.ID}
			},
		},
		{
			name: "parked",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				refund := core.Tool("refund_order", "Refund an order.", func(_ context.Context, in lookupIn) (string, error) {
					return "refunded " + in.OrderID, nil
				}, core.RequireApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "refund_order", Args: `{"order_id":"1234"}`})),
					core.Instructions("You are a support agent."), refund)
				res := mustRun(t, ctx, agt, core.Prompt("Refund order 1234."))
				if len(res.ToolApprovals) != 1 {
					t.Fatalf("want one pending call, got %d", len(res.ToolApprovals))
				}
				return []string{res.ID}
			},
		},
		{
			name: "tracer_only",
			dest: content,
			run:  tracerOnly(false),
			edit: dropLogs,
		},
		{
			name: "tracer_only_failed",
			dest: content,
			run:  tracerOnly(true),
			edit: dropLogs,
		},
		{
			name: "tail_lost",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool())
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
			edit: func(_ *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest) {
				// The records in arrival order; everything after the last
				// tool_finish is the lost tail.
				last, n := -1, 0
				for _, rl := range lg.GetResourceLogs() {
					for _, sl := range rl.GetScopeLogs() {
						for _, r := range sl.GetLogRecords() {
							if kvString(r.Attributes, "weft.event.type") == "tool_finish" {
								last = n
							}
							n++
						}
					}
				}
				if last < 0 {
					panic("tail_lost: the run emitted no tool_finish record")
				}
				n = 0
				for _, rl := range lg.GetResourceLogs() {
					for _, sl := range rl.GetScopeLogs() {
						kept := sl.LogRecords[:0]
						for _, r := range sl.GetLogRecords() {
							if n <= last {
								kept = append(kept, r)
							}
							n++
						}
						sl.LogRecords = kept
					}
				}
			},
		},
		{
			name: "stopped_by",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				submit := core.Tool("submit_ticket", "File a support ticket.", func(_ context.Context, in lookupIn) (string, error) {
					return "ticket filed for " + in.OrderID, nil
				}, core.NoApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "submit_ticket", Args: `{"order_id":"1234"}`})),
					core.Instructions("You are a support agent."), submit, core.StopWhen(core.HasToolCall("submit_ticket")))
				return []string{mustRun(t, ctx, agt, core.Prompt("Order 1234 never arrived.")).ID}
			},
		},
		{
			name: "canceled",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				rctx, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)
				slow := core.Tool("lookup_order", "Look up an order.", func(ctx context.Context, _ lookupIn) (string, error) {
					cancel(core.CancelCause("app.cancel"))
					<-ctx.Done()
					return "", ctx.Err()
				}, core.NoApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), slow)
				_, err := agt.Generate(rctx, core.Prompt("Where is order 1234?"))
				var re *core.RunError
				if !errors.As(err, &re) || !errors.Is(err, context.Canceled) {
					t.Fatalf("want a canceled *RunError, got %v", err)
				}
				return []string{re.Result.ID}
			},
		},
		{
			name: "tool_problems",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				boom := core.Tool("charge_card", "Charge a card.", func(context.Context, lookupIn) (string, error) {
					panic("card service exploded")
				}, core.NoApproval())
				strict := core.Tool("lookup_order", "Look up an order by ID.", func(_ context.Context, in lookupIn) (string, error) {
					return "order " + in.OrderID + ": shipped", nil
				}, core.StrictInput(), core.NoApproval())
				big := core.Tool("order_history", "An order's history.", func(context.Context, lookupIn) (string, error) {
					return strings.Repeat("event; ", 15), nil
				}, core.MaxResultBytes(15), core.NoApproval())
				rm := core.Tool("delete_order", "Delete an order.", func(context.Context, lookupIn) (string, error) {
					return "deleted", nil
				}, core.ApprovalRule(func(context.Context, core.ToolCallPart) core.Verdict {
					return core.AutoDeny("orders are never deleted")
				}))
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "charge_card", Args: `{"order_id":"1234"}`}),
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234","verbose":true}`}),
					wefttest.ToolCalls(wefttest.Call{Name: "order_history", Args: `{"order_id":"1234"}`}),
					wefttest.ToolCalls(wefttest.Call{Name: "delete_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("I could not finish that.")),
					core.Instructions("You are a support agent."), core.MaxSteps(5), boom, strict, big, rm)
				return []string{mustRun(t, ctx, agt, core.Prompt("Charge, check and clean up order 1234.")).ID}
			},
		},
		{
			name: "retry_fallback",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				flaky := wefttest.Script(wefttest.Fail(core.ErrStreamIdle), wefttest.Fail(core.ErrStreamIdle),
					wefttest.Say("Hello! How can I help?"))
				retried := pipelineAgent(p, "support", flaky, core.Instructions("You are a support agent."),
					core.WrapModel(mw.Retry(mw.MaxRetries(2), mw.BaseDelay(time.Millisecond))))
				down := wefttest.Script(wefttest.Fail(core.ErrStreamIdle))
				backup := namedModel{wefttest.Script(wefttest.Say("Hello from the backup.")), core.ModelInfo{Provider: "wefttest", Name: "backup"}}
				fell := pipelineAgent(p, "support", down, core.Instructions("You are a support agent."),
					core.WrapModel(mw.Fallback(backup)))
				ids := []string{
					mustRun(t, ctx, retried, core.Prompt("hi")).ID,
					mustRun(t, ctx, fell, core.Prompt("hi")).ID,
				}
				dead := wefttest.Script(wefttest.Fail(core.ErrStreamIdle), wefttest.Fail(core.ErrStreamIdle), wefttest.Fail(core.ErrStreamIdle))
				exhausted := pipelineAgent(p, "support", dead, core.Instructions("You are a support agent."),
					core.WrapModel(mw.Retry(mw.MaxRetries(2), mw.BaseDelay(time.Millisecond))))
				_, err := exhausted.Generate(ctx, core.Prompt("hi"))
				var re *core.RunError
				if !errors.As(err, &re) {
					t.Fatalf("want the exhausted run to fail, got %v", err)
				}
				twin := namedModel{wefttest.Script(wefttest.Say("Hello from the twin.")), core.ModelInfo{Provider: "other", Name: "script"}}
				sameName := pipelineAgent(p, "support", wefttest.Script(wefttest.Fail(core.ErrStreamIdle)),
					core.Instructions("You are a support agent."), core.WrapModel(mw.Fallback(twin)))
				ids = append(ids, re.Result.ID, mustRun(t, ctx, sameName, core.Prompt("hi")).ID)
				// A backup under its own Retry, failing once —
				// both its requests read fallback, and the answer counts.
				shaky := namedModel{wefttest.Script(wefttest.Fail(core.ErrStreamIdle), wefttest.Say("Hello from the retried backup.")),
					core.ModelInfo{Provider: "wefttest", Name: "backup"}}
				retriedBackup := pipelineAgent(p, "support", wefttest.Script(wefttest.Fail(core.ErrStreamIdle)),
					core.Instructions("You are a support agent."),
					core.WrapModel(mw.Fallback(mw.Retry(mw.MaxRetries(2), mw.BaseDelay(time.Millisecond))(shaky))))
				return append(ids, mustRun(t, ctx, retriedBackup, core.Prompt("hi")).ID)
			},
		},
		{
			name: "approval_denied",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				refund := core.Tool("refund_order", "Refund an order.", func(_ context.Context, in lookupIn) (string, error) {
					return "refunded " + in.OrderID, nil
				}, core.RequireApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "refund_order", Args: `{"order_id":"1234"}`},
						wefttest.Call{Name: "refund_order", Args: `{"order_id":"5678"}`}),
					wefttest.Say("The refunds were declined.")),
					core.Instructions("You are a support agent."), refund)
				first := mustRun(t, ctx, agt, core.Prompt("Refund orders 1234 and 5678."))
				if len(first.ToolApprovals) != 2 {
					t.Fatalf("want two pending calls, got %d", len(first.ToolApprovals))
				}
				second := mustRun(t, ctx, agt, first.Resume(
					core.DenyToolCall(first.ToolApprovals[0].Call.ID, "over the limit"),
					core.DenyToolCall(first.ToolApprovals[1].Call.ID, "")))
				return []string{first.ID, second.ID}
			},
		},
		{
			name: "retries_taps",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				flaky := core.Tool("flaky", "A flaky lookup.", func(context.Context, lookupIn) (string, error) {
					return "", core.ModelRetry("the order service is warming up: try again")
				}, core.PromptSnippet("Call flaky for orders; it may ask you to retry."), core.NoApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "flaky", Args: `{"order_id":"1234"}`}),
					wefttest.ToolCalls(wefttest.Call{Name: "flaky", Args: `{"order_id":"1234"}`}),
					wefttest.Say("never reached")),
					core.Instructions("You are a support agent."), flaky, core.MaxModelRetries(1),
					core.Tap(func(_ context.Context, ev core.Event) {
						if _, ok := ev.(core.RunStart); ok {
							panic("the app's tap exploded")
						}
					}))
				md := map[string]string{}
				for i := range 65 {
					md[fmt.Sprintf("k%02d", i)] = "v"
				}
				_, err := agt.Generate(ctx, core.Prompt("Where is order 1234?"), core.Metadata(md))
				var re *core.RunError
				if !errors.As(err, &re) || !errors.Is(err, core.ErrModelRetriesExceeded) {
					t.Fatalf("want a model-retries *RunError, got %v", err)
				}
				return []string{re.Result.ID}
			},
		},
		{
			name: "resumed",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				type verdict struct {
					Refunded bool `json:"refunded"`
				}
				refund := core.Tool("issue_refund", "Refund an order.", func(_ context.Context, in lookupIn) (string, error) {
					return "refunded " + in.OrderID, nil
				}, core.RequireApproval())
				note := core.Tool("add_note", "Note the ticket.", func(_ context.Context, in lookupIn) (string, error) {
					return "noted " + in.OrderID, nil
				}, core.RequireApproval())
				agt := pipelineAgent(p, "support-desk", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "issue_refund", Args: `{"order_id":"1234"}`},
						wefttest.Call{Name: "add_note", Args: `{"order_id":"1234"}`}),
					wefttest.ToolCalls(wefttest.Call{Name: "submit_output", Args: `{"refunded":true}`})),
					core.Instructions("You are a support agent."), core.Output[verdict](), refund, note)
				first := mustRun(t, ctx, agt, core.Prompt("Refund order 1234."))
				if len(first.ToolApprovals) != 2 {
					t.Fatalf("want two pending calls, got %d", len(first.ToolApprovals))
				}
				v, second, err := core.GenerateAs[verdict](ctx, agt, first.Resume(
					core.ApproveToolCall(first.ToolApprovals[0].Call.ID), core.ResolveToolCall(first.ToolApprovals[1].Call.ID, "noted by hand")),
					core.Metadata(map[string]string{"weft.approval.actor": "op_42"}))
				if err != nil || !v.Refunded {
					t.Fatalf("resume: verdict %+v, err %v", v, err)
				}
				return []string{first.ID, second.ID}
			},
		},
		{
			name: "records_dropped",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool())
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
			edit: func(_ *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest) {
				n := 0
				for _, rl := range lg.GetResourceLogs() {
					for _, sl := range rl.GetScopeLogs() {
						for _, r := range sl.GetLogRecords() {
							switch kvString(r.Attributes, "weft.event.type") {
							case "run_start", "run_finish":
								r.Attributes = append(r.Attributes, &commonpb.KeyValue{
									Key:   "weft.records.dropped",
									Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 3}},
								})
								n++
							}
						}
					}
				}
				if n != 2 {
					panic(fmt.Sprintf("records_dropped: stamped %d records, want run_start and run_finish", n))
				}
			},
		},
		{
			name: "messages_lost",
			dest: content,
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), lookupTool())
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
			edit: func(_ *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest) {
				dropped := false
				for _, rl := range lg.GetResourceLogs() {
					for _, sl := range rl.GetScopeLogs() {
						kept := sl.LogRecords[:0]
						for _, r := range sl.GetLogRecords() {
							if kvString(r.Attributes, "weft.record") == "messages" && kvInt(r.Attributes, "weft.messages.index") == 1 {
								dropped = true
								continue
							}
							kept = append(kept, r)
						}
						sl.LogRecords = kept
					}
				}
				if !dropped {
					panic("messages_lost: the run emitted no messages record at index 1")
				}
			},
		},
		{
			name: "slog_bridged",
			dest: append(append([]otel.DestOption{}, content...), otel.AppLogs(true)),
			run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
				logger := slog.New(p.SlogHandler(nil))
				logger.InfoContext(ctx, "outside any span") // no span context: never bridged
				lookup := core.Tool("lookup_order", "Look up an order by ID.", func(ctx context.Context, in lookupIn) (string, error) {
					logger.WarnContext(ctx, "slow lookup", "order_id", in.OrderID, slog.Group("db", "table", "orders"))
					return "order " + in.OrderID + ": shipped", nil
				}, core.NoApproval())
				agt := pipelineAgent(p, "support", wefttest.Script(
					wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
					wefttest.Say("Order 1234 has shipped.")),
					core.Instructions("You are a support agent."), core.WrapModel(mw.Log(logger)), lookup)
				return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
			},
			edit: func(_ *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest) {
				for _, rl := range lg.GetResourceLogs() {
					for _, sl := range rl.GetScopeLogs() {
						for _, r := range sl.GetLogRecords() {
							for _, kv := range r.Attributes {
								if kv.GetKey() == "dur" {
									kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "1ms"}}
								}
							}
						}
					}
				}
			},
		},
		{
			name: "run_cards",
			dest: content,
			run:  runCards,
		},
		{
			name: "bridge_overrides",
			dest: []otel.DestOption{otel.Content(otel.ContentConfig{Redact: redactCards}), otel.AppLogs(true)},
			run:  runBridgeOverrides,
		},
		{
			name: "bridge_stripped",
			dest: []otel.DestOption{otel.NoContent(), otel.AppLogs(true)},
			run:  runBridgeStripped,
		},
	}
	// Last: the fixtures' clock is shared, so a case added before
	// another shifts its times.
	onion := genCase{
		name:       "onion",
		dest:       content,
		firstParty: true,
		start:      []otel.Option{otel.DevMode(), platform.DevDetail()},
		// A stack names addresses, goroutine ids and this machine's
		// paths: the event is kept, its text fixed.
		edit: func(tr *coltracepb.ExportTraceServiceRequest, _ *collogspb.ExportLogsServiceRequest) {
			for _, rs := range tr.GetResourceSpans() {
				for _, ss := range rs.GetScopeSpans() {
					for _, sp := range ss.GetSpans() {
						for _, e := range sp.GetEvents() {
							if e.GetName() != "weft.panic" {
								continue
							}
							e.Attributes = dropAttr(e.GetAttributes(), "weft.panic.stack_cut")
							for _, kv := range e.GetAttributes() {
								if kv.GetKey() == "weft.panic.stack" {
									kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "goroutine 1 [running]:\n(stack fixed by the generator)"}}
								}
							}
						}
					}
				}
			}
		},
		run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			lookup := core.Tool("lookup_order", "Look up an order by ID.", func(_ context.Context, in lookupIn) (string, error) {
				return "order " + in.OrderID + ": shipped", nil
			}, core.NoApproval())
			del := core.Tool("delete_order", "Delete an order.", func(context.Context, lookupIn) (string, error) {
				return "deleted", nil
			}, core.ApprovalRule(func(context.Context, core.ToolCallPart) core.Verdict {
				return core.AutoDeny("orders are never deleted")
			}))
			flaky := core.Tool("refund_order", "Refund an order.", func(context.Context, lookupIn) (string, error) {
				return "", io.EOF
			}, core.NoApproval())
			boom := core.Tool("charge_card", "Charge a card.", func(context.Context, lookupIn) (string, error) {
				panic("card service exploded")
			}, core.NoApproval())
			agt := pipelineAgent(p, "support", gatewayModel{wefttest.Script(
				wefttest.Fail(statusErr{StatusCode: 503}),
				wefttest.ToolCalls(
					wefttest.Call{Name: "lookup_order", Args: "```json\n{\"order_id\":\"1234\"}\n```"},
					wefttest.Call{Name: "delete_order", Args: `{"order_id":"1234"}`},
					wefttest.Call{Name: "refund_order", Args: `{"order_id":"1234"}`},
					wefttest.Call{Name: "charge_card", Args: `{"order_id":"1234"}`}),
				wefttest.Say("Order 1234 is shipped; I could not delete, refund or charge it."))},
				core.Instructions("You are a support agent."), core.Parallelism(1), lookup, del, flaky, boom,
				core.WrapModel(mw.Log(quiet), mw.Retry(mw.MaxRetries(2), mw.BaseDelay(time.Millisecond)), mw.RepairJSON()),
				core.WrapTools(mw.Audit(quiet), mw.MapErrors(nil)))
			return []string{mustRun(t, ctx, agt, core.Prompt("Look up, delete and refund order 1234.")).ID}
		},
	}
	// After onion, for the same reason.
	mcpMesh := genCase{
		name: "mcp_mesh",
		dest: content,
		run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
			ok := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "INV-9: 120 EUR, due 2026-10-01, unpaid"}}}, nil
			}
			schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)
			srv := sdk.NewServer(&sdk.Implementation{Name: "billing-service", Version: "1"}, nil)
			srv.AddTool(&sdk.Tool{Name: "get_invoice", Description: "Status of an invoice.", InputSchema: schema}, ok)
			srv.AddTool(&sdk.Tool{Name: "legacy_ledger", Description: "Ledger balance (legacy).", InputSchema: schema},
				func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
					return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "ledger offline: maintenance window until 18:00"}}}, nil
				})
			srv.AddTool(&sdk.Tool{Name: "export_statement", Description: "Export a statement.", InputSchema: schema},
				func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
					return nil, errors.New("statement service unreachable")
				})
			odd := &sdk.Tool{Name: "odd_report", Description: "A tool whose schema root is not an object.", InputSchema: json.RawMessage(`{"type":"object"}`)}
			srv.AddTool(odd, ok)
			odd.InputSchema = json.RawMessage(`{"type":["object","null"]}`)
			st, ct := sdk.NewInMemoryTransports()
			runCtx, stop := context.WithCancel(ctx)
			defer stop()
			go func() { _ = srv.Run(runCtx, st) }()
			sess, err := sdk.NewClient(&sdk.Implementation{Name: "front-desk", Version: "1"}, nil).Connect(ctx, ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sess.Close() }()
			imported, err := mcp.Tools(ctx, sess, mcp.Server("billing"), mcp.Transport("memory"), mcp.Prefix("svc_"), mcp.Policy(core.NoApproval()))
			var ie *mcp.ImportError
			if !errors.As(err, &ie) || len(imported) != 3 {
				t.Fatalf("import: %d tools, %v; want three and odd_report skipped", len(imported), err)
			}
			profile := core.Tool("customer_profile", "Profile of a customer.", func(_ context.Context, in lookupIn) (string, error) {
				return "customer " + in.OrderID + ": Acme SARL", nil
			}, core.NoApproval())
			// The billing archive: a second session to the billing
			// service, closed before the run — its call never completes
			// (mcp_transport).
			archive := sdk.NewServer(&sdk.Implementation{Name: "billing-archive", Version: "1"}, nil)
			archive.AddTool(&sdk.Tool{Name: "archive_statement", Description: "Archive a statement.", InputSchema: schema}, ok)
			ast, act := sdk.NewInMemoryTransports()
			go func() { _ = archive.Run(runCtx, ast) }()
			asess, err := sdk.NewClient(&sdk.Implementation{Name: "front-desk", Version: "1"}, nil).Connect(ctx, act, nil)
			if err != nil {
				t.Fatal(err)
			}
			archived, err := mcp.Tools(ctx, asess, mcp.Server("billing"), mcp.Transport("memory"), mcp.Prefix("svc_"), mcp.Policy(core.NoApproval()))
			if err != nil || len(archived) != 1 {
				t.Fatalf("archive import: %d tools, %v", len(archived), err)
			}
			_ = asess.Close()
			opts := []core.Option{core.Parallelism(1), profile}
			for _, td := range append(imported, archived...) {
				opts = append(opts, td)
			}
			agt := pipelineAgent(p, "front-desk", wefttest.Script(
				wefttest.ToolCalls(
					wefttest.Call{Name: "customer_profile", Args: `{"order_id":"42"}`},
					wefttest.Call{Name: "svc_get_invoice", Args: `{"id":"INV-9"}`},
					wefttest.Call{Name: "svc_legacy_ledger", Args: `{"id":"42"}`},
					wefttest.Call{Name: "svc_export_statement", Args: `{"id":"42"}`},
					wefttest.Call{Name: "svc_archive_statement", Args: `{"id":"42"}`}),
				wefttest.Say("INV-9 (120 EUR) is unpaid; the ledger and the statement export are down.")), opts...)
			return []string{mustRun(t, ctx, agt, core.Prompt("Customer 42 asks about invoice INV-9.")).ID}
		},
	}
	// Last, after mcp_mesh, for the same reason.
	remoteCaller := genCase{
		name: "remote_caller",
		dest: content,
		run: func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
			var served string
			helper := pipelineAgent(p, "helper", wefttest.Script(wefttest.Say("ACME closed at 41.2.")),
				core.Instructions("You look up quotes."),
				core.OnRunEnd(func(_ context.Context, res *core.RunResult, _ error) {
					if res != nil {
						served = res.ID
					}
				}))
			srv := sdk.NewServer(&sdk.Implementation{Name: "quotes", Version: "1"}, nil)
			mcp.AddAgent(srv, helper, "Look up a stock quote.")
			st, ct := sdk.NewInMemoryTransports()
			runCtx, stop := context.WithCancel(ctx)
			defer stop()
			go func() { _ = srv.Run(runCtx, st) }()
			sess, err := sdk.NewClient(&sdk.Implementation{Name: "lead", Version: "1"}, nil).Connect(ctx, ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sess.Close() }()
			imported, err := mcp.Tools(ctx, sess, mcp.Server("quotes"), mcp.Transport("memory"), mcp.CallerMeta(), mcp.Policy(core.NoApproval()))
			if err != nil {
				t.Fatal(err)
			}
			var opts []core.Option
			for _, td := range imported {
				opts = append(opts, td)
			}
			lead := pipelineAgent(p, "lead", wefttest.Script(
				wefttest.ToolCalls(wefttest.Call{Name: "helper", ID: "d1", Args: `{"prompt":"Quote ACME"}`}),
				wefttest.Say("ACME: 41.2.")), opts...)
			res := mustRun(t, ctx, lead, core.Prompt("What did ACME close at?"))
			if served == "" {
				t.Fatal("the served run never ended")
			}
			return []string{res.ID, served}
		},
	}
	return append(append(cases, sessionGenCases()...), onion, mcpMesh, remoteCaller)
}

// gatewayModel is the onion case's model declaring its wire facts (the
// WireFacts convention the first-party adapters implement): a gateway
// endpoint with credentials in its URL, ExtraBody keys and
// ExtraHeaders names — the record keeps the host and the names alone.
type gatewayModel struct{ core.Model }

func (m gatewayModel) Unwrap() core.Model { return m.Model }
func (gatewayModel) WireFacts() (string, []string, []string) {
	return "https://key:secret@gateway.example:8443/v1?token=x", []string{"provider", "metadata"},
		[]string{"X-Gateway-Route", "Authorization"}
}

// redactCards is bridge_overrides' Redact: a bridged line's "4111…"
// card number reads [redacted]; every other kind passes as it came.
func redactCards(k core.ContentKind, s string) string {
	if k != otel.ContentLog {
		return s
	}
	return strings.ReplaceAll(s, "4111-1111", "[redacted]")
}

// runBridgeOverrides drives bridge_overrides: a run with replaced
// Params and a forced ToolChoice, its tool logging one wide line.
func runBridgeOverrides(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	logger := slog.New(p.SlogHandler(nil))
	lookup := core.Tool("lookup_order", "Look up an order by ID.", func(ctx context.Context, in lookupIn) (string, error) {
		args := make([]any, 0, 2*125)
		for i := range 125 {
			args = append(args, fmt.Sprintf("k%03d", i), i)
		}
		logger.WarnContext(ctx, "card 4111-1111", args...)
		return "order " + in.OrderID + ": shipped", nil
	}, core.NoApproval())
	t02, t04, p09 := 0.2, 0.4, 0.9
	agt := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
		wefttest.Say("Order 1234 has shipped.")),
		core.Instructions("You are a support agent."), lookup,
		core.Params(core.RequestParams{Temperature: &t02, TopP: &p09}))
	return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?"),
		core.Params(core.RequestParams{Temperature: &t04}),
		core.ToolChoice(core.ToolChoiceConfig{Mode: core.ToolChoiceAny})).ID}
}

// runBridgeStripped drives bridge_stripped: one bridged line on a
// content-off destination.
func runBridgeStripped(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	logger := slog.New(p.SlogHandler(nil))
	lookup := core.Tool("lookup_order", "Look up an order by ID.", func(ctx context.Context, in lookupIn) (string, error) {
		logger.WarnContext(ctx, "slow lookup for alice@example.com", "order_id", in.OrderID, "attempt", 2)
		return "order " + in.OrderID + ": shipped", nil
	}, core.NoApproval())
	agt := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
		wefttest.Say("Order 1234 has shipped.")),
		core.Instructions("You are a support agent."), lookup)
	return []string{mustRun(t, ctx, agt, core.Prompt("Where is order 1234?")).ID}
}

// namedModel gives a scripted model its own identity: the fallback's
// backup must answer under a name other than the primary's.
type namedModel struct {
	core.Model
	info core.ModelInfo
}

func (m namedModel) Info() core.ModelInfo { return m.info }

// tracerOnly runs the tool_calls run (failing at MaxSteps(1) when
// failed) on an agent wired to the pipeline's tracer and no logger:
// core.LoggerProvider is not passed (the global one, a no-op under
// otel.NoGlobal), so the core emits no record — dropLogs makes that
// exact whatever the global holds.
func tracerOnly(failed bool) func(*testing.T, context.Context, *otel.Pipeline, *otlpCapture) []string {
	return func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
		opts := []core.Option{core.Name("support"), core.TracerProvider(p.TracerProvider()),
			core.Instructions("You are a support agent."), lookupTool()}
		if failed {
			opts = append(opts, core.MaxSteps(1))
		}
		agt := core.New(wefttest.Script(
			wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"1234"}`}),
			wefttest.Say("Order 1234 has shipped.")), opts...)
		res, err := agt.Generate(ctx, core.Prompt("Where is order 1234?"))
		if !failed {
			if err != nil {
				t.Fatal(err)
			}
			return []string{res.ID}
		}
		var re *core.RunError
		if !errors.As(err, &re) || !errors.Is(err, core.ErrMaxSteps) {
			t.Fatalf("want a max-steps *RunError, got %v", err)
		}
		return []string{re.Result.ID}
	}
}

// dropLogs removes every log record: what a tracer-only app exports.
func dropLogs(_ *coltracepb.ExportTraceServiceRequest, lg *collogspb.ExportLogsServiceRequest) {
	lg.ResourceLogs = nil
}

func dropAttr(kvs []*commonpb.KeyValue, key string) []*commonpb.KeyValue {
	return slices.DeleteFunc(kvs, func(kv *commonpb.KeyValue) bool { return kv.GetKey() == key })
}

func kvString(kvs []*commonpb.KeyValue, key string) string {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

func kvInt(kvs []*commonpb.KeyValue, key string) int64 {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			return kv.GetValue().GetIntValue()
		}
	}
	return -1
}

// onlyHere and onlyInWeft are the differences between our fixtures and the
// table in weft's docs/record-contract.md §10, which still lists the cases
// of weft 0.25: a case we have and it does not, and a row whose case weft
// 0.29 cannot produce.
var (
	onlyHere = map[string]string{
		"call_resolved":           "a person's answer to a call whose outcome was unknown",
		"subagent_child":          "replaces pool_child and thread_pool: a subagent's child session",
		"ledger_turn":             "a session Weftbase's own ledger keeps",
		"session_forked":          "a fork's own turns",
		"session_namespaces":      "one session id in two namespaces",
		"session_nested":          "a Subagent and a Generate inside a turn",
		"session_restarted":       "a session deleted and started again",
		"step_retried":            "a model step cut off and made again",
		"stock_session":           "a session under the app's own OpenTelemetry SDK, no turn number",
		"wait_canceled":           "waits that end with their turn",
		"wait_closed":             "replaces thread_approvals: every way a wait closes",
		"wait_closed_content_off": "replaces thread_content_off",
		"wait_open":               "a wait still open, and one that ran out unrecorded",
		"wait_quorum":             "a call two people must approve",
	}
	onlyInWeft = map[string]string{
		"pool_child":         "thread/pool is gone: subagent_child",
		"pre_upgrade":        "a run of a weft before record version 2, which the store does not read",
		"thread_approvals":   "written by the 0.25 thread runtime (approval.refused): wait_closed",
		"thread_branches":    "weft.turn.parent and weft.session.branch are no longer sent; the branch record is in thread_compaction",
		"thread_content_off": "written by the 0.25 thread runtime: wait_closed_content_off",
		"thread_pool":        "thread/pool is gone: subagent_child",
		"thread_summarizer":  "a summary call makes no span any more; its spend is in the marker: thread_compaction",
	}
)

// TestContractTableMatchesFixtures: weft's docs/record-contract.md §10
// names every fixture directory under testdata/contract and nothing else,
// but for the two lists above; an entry there that is no longer a
// difference fails too.
func TestContractTableMatchesFixtures(t *testing.T) {
	doc, err := os.ReadFile(weftsrc.Path(t, "docs/record-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, sec, ok := strings.Cut(string(doc), "\n## 10. ")
	if !ok {
		t.Fatal("docs/record-contract.md has no §10")
	}
	if i := strings.Index(sec, "\n## "); i >= 0 {
		sec = sec[:i]
	}
	row := regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\|")
	inDoc := map[string]bool{}
	for _, m := range row.FindAllStringSubmatch(sec, -1) {
		if inDoc[m[1]] {
			t.Errorf("§10 lists %q twice", m[1])
		}
		inDoc[m[1]] = true
	}
	entries, err := os.ReadDir(contractDir)
	if err != nil {
		t.Fatal(err)
	}
	onDisk := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() {
			onDisk[e.Name()] = true
			if inDoc[e.Name()] != (onlyHere[e.Name()] == "") {
				t.Errorf("fixture %s/%s: a row in docs/record-contract.md §10 %v, in onlyHere %v", contractDir, e.Name(), inDoc[e.Name()], onlyHere[e.Name()] != "")
			}
		}
	}
	for name := range inDoc {
		if onDisk[name] != (onlyInWeft[name] == "") && !retiredRow([]byte(sec), "`"+name+"`") {
			t.Errorf("docs/record-contract.md §10 lists %q: a fixture under %s %v, in onlyInWeft %v", name, contractDir, onDisk[name], onlyInWeft[name] != "")
		}
	}
	for name := range onlyHere {
		if !onDisk[name] {
			t.Errorf("onlyHere lists %q, which has no fixture: drop it", name)
		}
	}
	for name := range onlyInWeft {
		if !inDoc[name] {
			t.Errorf("onlyInWeft lists %q, which §10 no longer has: drop it", name)
		}
	}
	if len(onDisk) == 0 {
		t.Fatalf("no fixtures under %s", contractDir)
	}
}

// runCards drives the run_cards case: one agent per card fact, each
// step at most one tool call (the generator's determinism rule).
func runCards(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	type verdict struct {
		Label string `json:"label" jsonschema:"the verdict"`
	}
	var ids []string
	repaired := pipelineAgent(p, "grader", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "submit_output", Args: `{"label":7}`}),
		wefttest.ToolCalls(wefttest.Call{Name: "submit_output", Args: `{"label":"pass"}`}),
	), core.Output[verdict]())
	ids = append(ids, mustRun(t, ctx, repaired, core.Prompt("Grade it.")).ID)
	chatty := pipelineAgent(p, "grader", wefttest.Script(wefttest.Say("It passes.")), core.Output[verdict]())
	ids = append(ids, mustRun(t, ctx, chatty, core.Prompt("Grade it.")).ID)

	refund := core.Tool("refund_order", "Refund an order.", func(_ context.Context, in lookupIn) (string, error) {
		return "refunded " + in.OrderID, nil
	}, core.NoApproval())
	parkOn := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "refund_order", Args: `{"order_id":"1"}`})), refund)
	ids = append(ids, mustRun(t, ctx, parkOn, core.Prompt("Refund order 1."), seam.ParkOn("refund_order")).ID)
	sourced := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"2"}`})), lookupTool(),
		seam.ParkSource(func(context.Context) []string { return []string{"lookup_order"} }))
	ids = append(ids, mustRun(t, ctx, sourced, core.Prompt("Where is order 2?")).ID)

	slow := core.Tool("slow_lookup", "A lookup that hangs.", func(ctx context.Context, _ lookupIn) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}, core.Timeout(5*time.Millisecond), core.NoApproval())
	timed := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "slow_lookup", Args: `{"order_id":"3"}`}),
		wefttest.Say("The lookup timed out."),
	), slow)
	ids = append(ids, mustRun(t, ctx, timed, core.Prompt("Look up order 3.")).ID)

	gated := core.Tool("refund_order", "Refund an order.", func(_ context.Context, in lookupIn) (string, error) {
		return "refunded " + in.OrderID, nil
	}, core.RequireApproval())
	child := pipelineAgent(p, "refunds", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "refund_order", Args: `{"order_id":"4"}`})), gated)
	parent := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "refunds", Args: `{"prompt":"refund order 4"}`}),
		wefttest.Say("The refund awaits approval."),
	), core.Subagent("refunds", "Refund orders.", child, core.NoApproval()))
	pid := mustRun(t, ctx, parent, core.Prompt("Refund order 4.")).ID
	ids = append(ids, pid, pid+"/0/call_1")

	cold := 0.0
	prepared := pipelineAgent(p, "classifier", wiredModel{wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"order_id":"5"}`}),
		wefttest.Say("Order 5 shipped."),
	)}, lookupTool(), core.Instructions("You classify orders."),
		core.Thinking(core.ThinkingConfig{Level: core.ThinkLow}),
		core.PrepareStep(func(_ context.Context, step int, req core.ModelRequest) (core.ModelRequest, error) {
			if step == 0 {
				req.System += " Step 0: look the order up first."
				req.ToolChoice = core.ToolChoiceConfig{Mode: core.ToolChoiceNamed, Name: "lookup_order"}
				req.Params.Temperature = &cold
			}
			return req, nil
		}))
	ids = append(ids, mustRun(t, ctx, prepared, core.Prompt("Classify order 5.")).ID)

	overloaded := wefttest.Script(wefttest.Fail(statusErr{503}), wefttest.Say("Hello after a retry."))
	retried := pipelineAgent(p, "support", overloaded,
		core.WrapModel(mw.Retry(mw.MaxRetries(2), mw.BaseDelay(time.Millisecond), mw.Classifier(func(error) bool { return true }))))
	return append(ids, mustRun(t, ctx, retried, core.Prompt("hi")).ID)
}

// wiredModel is a scripted model that declares its thinking wire form
// (the optional ThinkingWire method an adapter implements).
type wiredModel struct{ core.Model }

func (wiredModel) ThinkingWire(core.ThinkingConfig) string { return "reasoning_effort" }

// statusErr is a provider error carrying an HTTP status the way the
// vendor SDKs' errors do (mw.HTTPStatus's StatusCode field).
type statusErr struct{ StatusCode int }

func (e statusErr) Error() string { return "503 Service Unavailable: overloaded" }
