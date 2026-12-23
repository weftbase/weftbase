package v1

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/weftbase/weftbase/obsdb"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// The run export (plan A7):
//
//	GET /v1/runs/{id}/export?format=json|jsonl|otlp
//
// The whole run as one download, read from obsdb's tables and nothing
// else (decision 13: the export reads, never writes, and the server
// never runs your agent — an export is data). Three formats:
//
//   - json: one document — the run as /v1/runs/{id} serves it, every
//     event, the transcript batches, the compactions, the request
//     records with the prompts and catalogs they name (keyed by hash),
//     the spans, and the holes. A block the run does not have is
//     badged from ADR 0028 §11's closed table, never silently empty: a
//     run written before the request record reads not_recorded, a
//     content-off run's prompts and catalogs {hash, badge: stripped}.
//   - jsonl: the same records, one per line, in a stable order: the
//     run (with its holes), the block badges, then events by pos,
//     messages by index, compactions, requests by index, prompts,
//     catalogs, spans.
//   - otlp: the run's records and spans re-serialised as OTLP/JSON, the
//     two export requests side by side — {"logs":
//     ExportLogsServiceRequest, "traces": ExportTraceServiceRequest} —
//     each of which POST /otlp/v1/logs and /otlp/v1/traces (the ingest receiver) read
//     back into the same run. The records are rebuilt from what obsdb
//     reads (it keeps no raw log record): every record carries the
//     run's identity chain and metadata, a messages record the run's
//     start time (obsdb keeps none of its own), and one heartbeat at
//     the run's last-seen keeps the derived status.
//
// With &tree=1 (UX-A-31) json, jsonl and otlp export the delegation
// whole: the run, then every subagent run under it (breadth first, at
// most exportTreeCap), each its own export — json a "subagents" list
// beside "subagent_holes", jsonl each run's lines after its "run"
// record then "subagent_hole" lines, otlp every run in the same two
// requests — and the file is named <run id>.tree.<ext>.

// exportFormat is one ?format= value: its file extension and media type.
type exportFormat struct {
	ext, contentType string
}

var exportFormats = map[string]exportFormat{
	"json":  {ext: "json", contentType: "application/json; charset=utf-8"},
	"jsonl": {ext: "jsonl", contentType: "application/x-ndjson"},
	"otlp":  {ext: "otlp.json", contentType: "application/json; charset=utf-8"},
}

// exportVersion names the json and jsonl document shape.
const exportVersion = "weft.run.export/1"

// serveRunExport answers GET /v1/runs/{id}/export?format=.
func (s *Server) serveRunExport(w http.ResponseWriter, r *http.Request, id string) {
	name := r.URL.Query().Get("format")
	f, ok := exportFormats[name]
	if !ok {
		badRequest(w, r, "format must be json, jsonl or otlp")
		return
	}
	tree := false
	if v := r.URL.Query().Get("tree"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badRequest(w, r, "tree must be true or false (1 or 0)")
			return
		}
		tree = b
	}
	ctx := r.Context()
	x, err := s.collectExport(ctx, id)
	if err != nil {
		dbError(w, r, "run", id, err)
		return
	}
	var sub []*runExport
	var holes []treeHole
	if tree {
		if sub, holes, err = s.collectSubtree(r, x); err != nil {
			dbError(w, r, "subagent runs of run", id, err)
			return
		}
		f.ext = "tree." + f.ext
	}
	var body []byte
	switch {
	case name == "json" && tree:
		body, err = json.Marshal(treeDoc(x, sub, holes))
		body = append(body, '\n')
	case name == "json":
		body, err = json.Marshal(x.doc())
		body = append(body, '\n')
	case name == "jsonl":
		body, err = treeJSONL(append([]*runExport{x}, sub...), holes)
	case name == "otlp":
		body, err = otlpOf(append([]*runExport{x}, sub...))
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal", "export run "+id+": "+err.Error())
		return
	}
	writeDownload(w, r, id, f, body)
}

// exportTreeCap bounds the subagent runs one ?tree=1 export reads.
const exportTreeCap = 200

// collectSubtree reads every subagent run under x (UX-A-31: ?tree=1),
// breadth first by the run documents' children — each child's whole
// export, its own children queued after it — at most exportTreeCap of
// them, with the tree's holes: truncated (cause response_cap) past the
// cap. A child deleted between the reads is skipped. Never nil holes:
// [] when the tree is whole.
func (s *Server) collectSubtree(r *http.Request, x *runExport) ([]*runExport, []treeHole, error) {
	ctx := r.Context()
	queue := append([]obsdb.RunRow(nil), x.run.Children...)
	var out []*runExport
	truncated := false
	for len(queue) > 0 {
		kid := queue[0]
		queue = queue[1:]
		if len(out) >= exportTreeCap {
			truncated = true
			break
		}
		c, err := s.collectExport(ctx, kid.ID)
		if errors.Is(err, obsdb.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		out = append(out, c)
		queue = append(queue, c.run.Children...)
	}
	holes := []treeHole{}
	if truncated {
		holes = append(holes, treeHole{
			Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap),
			Reason: fmt.Sprintf("this export reads at most %d subagent runs and the tree holds more: the later ones were not exported, nothing was lost", exportTreeCap),
			Fix:    "export a subagent run's own tree (runs/{id}/export?tree=1 on the child)",
		})
	}
	return out, holes, nil
}

// exportTreeDoc is the json export with ?tree=1: the run's document,
// then every subagent run's own (breadth first; each run block names
// its parent_run_id) and the tree's holes — [] when the tree is whole.
type exportTreeDoc struct {
	exportDoc
	Subagents     []exportDoc `json:"subagents"`
	SubagentHoles []treeHole  `json:"subagent_holes"`
}

func treeDoc(x *runExport, sub []*runExport, holes []treeHole) exportTreeDoc {
	out := exportTreeDoc{exportDoc: x.doc(), Subagents: []exportDoc{}, SubagentHoles: holes}
	for _, c := range sub {
		out.Subagents = append(out.Subagents, c.doc())
	}
	return out
}

// treeJSONL is the jsonl export of several runs: each run's lines in
// turn (each begins with its own "run" record, so a reader groups the
// lines after it under that run), then one "subagent_hole" line per
// hole of the tree.
func treeJSONL(runs []*runExport, holes []treeHole) ([]byte, error) {
	var out []byte
	for _, x := range runs {
		b, err := x.jsonl()
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	for _, h := range holes {
		b, err := json.Marshal(h)
		if err != nil {
			return nil, err
		}
		out = append(out, `{"record":"subagent_hole",`...)
		out = append(out, b[1:]...)
		out = append(out, '\n')
	}
	return out, nil
}

// otlpOf renders runs as {"logs": ExportLogsServiceRequest, "traces":
// ExportTraceServiceRequest} in OTLP/JSON — ids as hex strings, as the
// OTLP/JSON encoding spells them (obsdb.FromOTLP… reads them back). One
// run is the plain export; several (?tree=1) put every run's resource
// logs and resource spans in the same two requests, which /otlp/v1/logs and
// /otlp/v1/traces read back into the whole tree. The tree's holes have no
// OTLP spelling: the json and jsonl exports carry them.
func otlpOf(runs []*runExport) ([]byte, error) {
	logs := &collogspb.ExportLogsServiceRequest{}
	traces := &coltracepb.ExportTraceServiceRequest{}
	for _, x := range runs {
		logs.ResourceLogs = append(logs.ResourceLogs, x.otlpLogs().ResourceLogs...)
		traces.ResourceSpans = append(traces.ResourceSpans, x.otlpTraces().ResourceSpans...)
	}
	lb, err := marshalOTLP(logs)
	if err != nil {
		return nil, err
	}
	tb, err := marshalOTLP(traces)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(struct {
		Logs   json.RawMessage `json:"logs"`
		Traces json.RawMessage `json:"traces"`
	}{lb, tb})
	return append(b, '\n'), err
}

// writeDownload sends an export as an attachment named <run id>.<ext>.
// The quoted filename is plain ASCII: a child run's slashes, a quote, a
// backslash, control and non-ASCII characters are spelled "_". An id
// with non-ASCII characters also gets RFC 6266's filename* — the UTF-8
// name, percent-encoded — which browsers prefer.
func writeDownload(w http.ResponseWriter, r *http.Request, id string, f exportFormat, body []byte) {
	w.Header().Set("Content-Type", f.contentType)
	w.Header().Set("Content-Disposition", contentDisposition(id, f))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// rfc5987 percent-encodes s as an RFC 5987 ext-value's value: every
// byte outside attr-char.
func rfc5987(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// conflict is a 409 in the error shape, with a badge when there is one.
func conflict(w http.ResponseWriter, r *http.Request, msg string, b badgeFields) {
	type errBody struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	writeJSON(w, r, http.StatusConflict, struct {
		Error errBody `json:"error"`
		badgeFields
	}{Error: errBody{"conflict", msg}, badgeFields: b})
}

func requestsStripped(reqs []obsdb.RequestRecord) bool {
	for _, rec := range reqs {
		if rec.Content == obsdb.HoleStripped {
			return true
		}
	}
	return false
}

// runExport is everything one run's export reads.
type runExport struct {
	run         obsdb.RunDetail
	events      []obsdb.PosEvent
	gaps        []int64
	batches     []obsdb.TranscriptBatch
	compactions []obsdb.Compaction
	reqHole     obsdb.Hole // not_recorded, or ""
	requests    []obsdb.RequestRecord
	prompts     []exportRef // in the order the requests first name them
	catalogs    []exportRef
	spans       []obsdb.Span
	runHoles    []stepHole // the run's own (runHoles), as /v1/runs/{id} serves them
	children    []runRow   // the run's children with their holes (childRows), as /v1/runs/{id} serves them
	row         runRow     // the run's own row with its cost, as /v1/runs/{id} serves it
	// stripped is whether any request record came through a content-off
	// chain.
	stripped bool
}

// exportRef is one prompt or catalog hash the requests name: the record
// when the run holds it, else the badge that says why not.
type exportRef struct {
	hash    string
	prompt  *obsdb.PromptRecord
	catalog *obsdb.ToolsRecord
	hole    obsdb.Hole
}

func (x exportRef) doc() any {
	switch {
	case x.prompt != nil:
		p := x.prompt
		return promptDoc{Hash: p.Hash, Text: p.Text, Segments: p.Segments, Content: string(p.Content), TruncatedBytes: p.TruncatedBytes}
	case x.catalog != nil:
		return catalogOf(*x.catalog)
	}
	return holeRef{Hash: x.hash, Badge: string(x.hole)}
}

// collectExport reads the run's every block.
func (s *Server) collectExport(ctx context.Context, id string) (*runExport, error) {
	det, err := s.db.Run(ctx, id)
	if err != nil {
		return nil, err
	}
	turn, err := s.turnOf(ctx, det.RunRow)
	if err != nil {
		return nil, err
	}
	return s.collectExportOf(ctx, s.coster(ctx), det, endsTurn(turn, id))
}

// collectExportOf is collectExport over a run already read — its row
// and its children — priced on c; last says it ends its turn
// (runCompactionsOf): the session export reads its turns'
// rows and children in batches and shares one coster across them.
func (s *Server) collectExportOf(ctx context.Context, c *coster, det obsdb.RunDetail, last bool) (_ *runExport, err error) {
	id := det.ID
	c.prime(det.ID, det.Children)
	c.primeTrees(c.kids[det.ID])
	det.Children = c.kids[det.ID]
	x := &runExport{run: det, row: c.row(det.RunRow), children: s.childRows(ctx, c, det.Children)}
	if x.runHoles, err = s.runHoles(ctx, det.RunRow); err != nil {
		return nil, err
	}
	if x.events, x.gaps, err = allEvents(ctx, s.db, id); err != nil {
		return nil, err
	}
	if x.batches, err = s.db.TranscriptBatches(ctx, id); err != nil {
		return nil, err
	}
	if x.compactions, err = s.runCompactionsOf(ctx, id, last); err != nil {
		return nil, err
	}
	if x.spans, err = s.db.RunSpans(ctx, id); err != nil {
		return nil, err
	}
	x.reqHole = det.RequestsHole()
	if x.reqHole == "" {
		if x.requests, err = allRequests(ctx, s.db, id); err != nil {
			return nil, err
		}
		x.stripped = requestsStripped(x.requests)
	}
	if x.reqHole != "" {
		return x, nil
	}
	cats, err := s.db.Catalogs(ctx, id)
	if err != nil {
		return nil, err
	}
	byCatalog := map[string]*obsdb.ToolsRecord{}
	for i := range cats {
		byCatalog[cats[i].Hash] = &cats[i]
	}
	seenP, seenC := map[string]bool{}, map[string]bool{}
	for _, rec := range x.requests {
		stripped := rec.Content == obsdb.HoleStripped
		if h := rec.SystemHash; h != "" && !seenP[h] {
			seenP[h] = true
			ref := exportRef{hash: h, hole: obsdb.HoleStripped}
			if !stripped {
				p, err := s.db.Prompt(ctx, id, h)
				switch {
				case err == nil:
					ref.prompt = &p
				case errors.Is(err, obsdb.ErrNotFound):
					ref.hole = missingHole(err)
				default:
					return nil, err
				}
			}
			x.prompts = append(x.prompts, ref)
		}
		if h := rec.CatalogHash; h != "" && !seenC[h] {
			seenC[h] = true
			ref := exportRef{hash: h, hole: obsdb.HoleStripped}
			if c, ok := byCatalog[h]; ok {
				ref.catalog = c
			} else if !stripped {
				t, err := s.db.Tools(ctx, id, h)
				switch {
				case err == nil:
					// Catalogs answered without it, Tools with it: a
					// backend race; Tools' read is the record.
					ref.catalog = &t
				case errors.Is(err, obsdb.ErrNotFound):
					ref.hole = missingHole(err)
				default:
					return nil, err
				}
			}
			x.catalogs = append(x.catalogs, ref)
		}
	}
	// A catalog no request names (a malformed producer) is still the
	// run's record: exported after the named ones.
	for i := range cats {
		if !seenC[cats[i].Hash] {
			seenC[cats[i].Hash] = true
			x.catalogs = append(x.catalogs, exportRef{hash: cats[i].Hash, catalog: &cats[i]})
		}
	}
	return x, nil
}

// ── json and jsonl ─────────────────────────────────────────────────

type exportDoc struct {
	Format      string             `json:"format"`
	Run         runDoc             `json:"run"`
	Events      exportEvents       `json:"events"`
	Transcript  exportTranscript   `json:"transcript"`
	Compactions []exportCompaction `json:"compactions"`
	Requests    exportRequests     `json:"requests"`
	Spans       []spanDTO          `json:"spans"`
	Holes       []stepHole         `json:"holes"`
}

// exportEvents is every stored event, in pos order, with the gaps
// below the high-water mark; badged gap when the run counts steps but
// no event of it arrived.
type exportEvents struct {
	Events []posEvent `json:"events"`
	Gaps   []int64    `json:"gaps"`
	badgeFields
}

// exportTranscript is every messages batch as /transcript serves it;
// badged when the run stored none (stripped, gap).
type exportTranscript struct {
	Batches []transcriptBatch `json:"batches"`
	badgeFields
}

// exportCompaction is one obsdb.Compaction: a run-scope view (index,
// step, the replaced range and the messages that stood in) or a
// session marker (reason, counts, token estimates; index and step -1).
type exportCompaction struct {
	Scope        string          `json:"scope"`
	Hash         string          `json:"hash"`
	Index        int64           `json:"index"`
	Step         int             `json:"step"`
	FromSeq      int64           `json:"from_seq"`
	ToSeq        int64           `json:"to_seq"`
	Messages     json.RawMessage `json:"messages"`
	Reason       string          `json:"reason"`
	Replaced     int             `json:"replaced"`
	Entries      int             `json:"entries"`
	TokensBefore int64           `json:"tokens_before"`
	TokensAfter  int64           `json:"tokens_after"`
	badgeFields
}

// exportRequests is the request block: every request record as the
// requests route serves it with refs=1 (hashes, no inline objects),
// and the prompts and catalogs those hashes name, keyed by hash — the
// record, or {hash, badge} when the run does not hold it. The whole
// block is {badge: not_recorded} for a run written before the record
// and {badge: hidden} for a read-scoped token.
type exportRequests struct {
	Requests []requestRow   `json:"requests"`
	Prompts  map[string]any `json:"prompts"`
	Catalogs map[string]any `json:"catalogs"`
	badgeFields
}

// exportBlock is one block's badge, for the jsonl stream.
type exportBlock struct {
	Block string `json:"block"`
	badgeFields
}

func (x *runExport) runDoc() runDoc {
	doc := runDoc{runRow: x.row, Children: x.children}
	if doc.Children == nil {
		doc.Children = []runRow{}
	}
	doc.Holes = x.runHoles
	return doc
}

func (x *runExport) eventsBlock() exportEvents {
	out := exportEvents{Events: make([]posEvent, 0, len(x.events)), Gaps: x.gaps}
	if out.Gaps == nil {
		out.Gaps = []int64{}
	}
	for _, pe := range x.events {
		out.Events = append(out.Events, posEventOf(pe))
	}
	switch {
	case len(x.events) == 0:
		// The run document's rule (lostEvents), word for word.
		if lost := lostEvents(x.run.RunRow, len(x.spans) > 0); len(lost) > 0 {
			out.badgeFields = lost[0]
		}

	case len(x.gaps) > 0 && x.run.Status != obsdb.StatusRunning:
		out.badgeFields = badgeOf(obsdb.HoleGap)
	}
	return out
}

func (x *runExport) transcriptBlock() exportTranscript {
	out := exportTranscript{Batches: make([]transcriptBatch, 0, len(x.batches))}
	for _, b := range x.batches {
		tb := transcriptBatch{Index: b.Index, Step: b.Step, Input: b.Input, Messages: rawOrNull(string(b.Messages))}
		switch {
		case b.Step < 0:
			tb.Step, tb.Badge = -1, string(obsdb.HoleNotRecorded)
		case b.InputDerived:
			tb.Badge = string(obsdb.HoleDerived)
		}
		out.Batches = append(out.Batches, tb)
	}
	if len(x.batches) == 0 {
		switch {
		case x.run.Derived:
			out.badgeFields = derivedBadge()
		case x.stripped:
			out.badgeFields = badgeOf(obsdb.HoleStripped)
		case x.run.Steps > 0 || x.run.RequestCount > 0:
			out.badgeFields = badgeOf(obsdb.HoleGap)
		}
	}
	return out
}

func (x *runExport) compactionsBlock() []exportCompaction {
	out := make([]exportCompaction, 0, len(x.compactions))
	for _, c := range x.compactions {
		msgs := c.Messages
		var badge badgeFields
		if len(msgs) == 0 {
			msgs = json.RawMessage("null")
		}
		out = append(out, exportCompaction{
			Scope: c.Scope, Hash: c.Hash, Index: c.Index, Step: c.Step, FromSeq: c.FromSeq, ToSeq: c.ToSeq,
			Messages: rawOrNull(string(msgs)), Reason: c.Reason, Replaced: c.Replaced, Entries: c.Entries,
			TokensBefore: c.TokensBefore, TokensAfter: c.TokensAfter, badgeFields: badge,
		})
	}
	return out
}

func (x *runExport) requestRows() []requestRow {
	out := make([]requestRow, 0, len(x.requests))
	for _, rec := range x.requests {
		row := requestRow{
			Index: rec.Index, Step: rec.Step, Attempt: rec.Attempt, Time: rec.Time,
			SystemHash: rec.SystemHash, CatalogHash: rec.CatalogHash,
			Content: string(rec.Content), TruncatedBytes: rec.TruncatedBytes, Body: rec.Body,
		}
		if row.Body.Tools.Names == nil {
			row.Body.Tools.Names = []string{}
		}
		out = append(out, row)
	}
	return out
}

func (x *runExport) requestsBlock() exportRequests {
	out := exportRequests{Requests: x.requestRows(), Prompts: map[string]any{}, Catalogs: map[string]any{}}
	out.badgeFields = x.reqBadge()
	for _, p := range x.prompts {
		out.Prompts[p.hash] = p.doc()
	}
	for _, c := range x.catalogs {
		out.Catalogs[c.hash] = c.doc()
	}
	return out
}

// holes lists every hole the export carries, once each, in ADR 0028
// §11's order.
func (x *runExport) holes(blocks []exportBlock) []stepHole {
	hs := holeSet{}
	for _, h := range x.runHoles {
		hs.add(obsdb.Hole(h.Hole), h.Reason, h.Fix)
	}
	for _, b := range blocks {
		if b.Badge != "" {
			hs.add(obsdb.Hole(b.Badge), b.Reason, b.Fix)
		}
	}
	if x.stripped {
		hs.note(obsdb.HoleStripped)
	}
	for _, refs := range [][]exportRef{x.prompts, x.catalogs} {
		for _, ref := range refs {
			switch {
			case ref.prompt != nil && ref.prompt.Content == obsdb.HoleTruncated,
				ref.catalog != nil && ref.catalog.Content == obsdb.HoleTruncated:
				hs.note(obsdb.HoleTruncated)
			case ref.prompt != nil && ref.prompt.Content == obsdb.HoleDerived,
				ref.catalog != nil && ref.catalog.Content == obsdb.HoleDerived:
				hs.note(obsdb.HoleDerived)
			case ref.prompt == nil && ref.catalog == nil && ref.hole == obsdb.HoleGap:
				hs.note(obsdb.HoleGap)
			}
		}
	}
	if x.run.StopReason == "max_tokens" {
		hs.note(obsdb.HoleMaxTokens)
	}
	// What the events say beyond the run's first: any event a
	// destination's cap cut or a content-off chain stripped, and any
	// step that finished on the output token limit (not only the last).
	for _, pe := range x.events {
		if pe.TruncatedBytes > 0 {
			hs.note(obsdb.HoleTruncated)
		}
		if pe.Content == "stripped" || pe.Content == "none" {
			hs.note(obsdb.HoleStripped)
		}
		var h struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(pe.Event, &h) == nil && h.Type == "step_finish" && h.Reason == "max_tokens" {
			hs.note(obsdb.HoleMaxTokens)
		}
	}

	if x.run.Status == obsdb.StatusInterrupted {
		hs.note(obsdb.HoleInterrupted)
	}
	for _, b := range x.batches {
		switch {
		case b.Step < 0:
			hs.note(obsdb.HoleNotRecorded)
		case b.InputDerived:
			hs.note(obsdb.HoleDerived)
		}
	}
	for _, c := range x.compactions {
		if c.Scope == obsdb.CompactionRun {
			hs.note(obsdb.HoleCompacted)
			break
		}
	}
	return hs.list()
}

// blocks are the per-block badges, in document order.
func (x *runExport) blocks() []exportBlock {
	return []exportBlock{
		{Block: "events", badgeFields: x.eventsBlock().badgeFields},
		{Block: "transcript", badgeFields: x.transcriptBlock().badgeFields},
		{Block: "requests", badgeFields: x.reqBadge()},
	}
}

// reqBadge is the requests block's badge: reqHole's, in its cause's
// words (requestsBadge: a derived run's stock_spans, a spans-only run's
// no_logger) when it is the run's own reading table, not hidden.
func (x *runExport) reqBadge() badgeFields {
	if h, _ := x.run.RequestsHoleCause(); h != "" && h == x.reqHole {
		return requestsBadge(x.run.RunRow)
	}
	return badgeOf(x.reqHole)
}

func (x *runExport) doc() exportDoc {
	return exportDoc{
		Format:      exportVersion,
		Run:         x.runDoc(),
		Events:      x.eventsBlock(),
		Transcript:  x.transcriptBlock(),
		Compactions: x.compactionsBlock(),
		Requests:    x.requestsBlock(),
		Spans:       spans(x.spans).Spans,
		Holes:       x.holes(x.blocks()),
	}
}

// jsonl renders the export one record per line: {"record": …, …fields}
// ("record" names the line's kind: a span DTO has a "kind" of its own).
func (x *runExport) jsonl() ([]byte, error) {
	var buf bytes.Buffer
	line := func(kind string, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.WriteString(`{"record":`)
		buf.WriteString(strconv.Quote(kind))
		if len(b) > 2 {
			buf.WriteByte(',')
			buf.Write(b[1:])
		} else {
			buf.WriteByte('}')
		}
		buf.WriteByte('\n')
		return nil
	}
	blocks := x.blocks()
	if err := line("run", struct {
		Format string     `json:"format"`
		Run    runDoc     `json:"run"`
		Holes  []stepHole `json:"holes"`
	}{exportVersion, x.runDoc(), x.holes(blocks)}); err != nil {
		return nil, err
	}
	for _, b := range blocks {
		if b.Badge == "" {
			continue
		}
		if err := line("badge", b); err != nil {
			return nil, err
		}
	}
	ev := x.eventsBlock()
	for _, e := range ev.Events {
		if err := line("event", e); err != nil {
			return nil, err
		}
	}
	for _, g := range ev.Gaps {
		if err := line("gap", struct {
			Pos int64 `json:"pos"`
		}{g}); err != nil {
			return nil, err
		}
	}
	for _, b := range x.transcriptBlock().Batches {
		if err := line("messages", b); err != nil {
			return nil, err
		}
	}
	for _, c := range x.compactionsBlock() {
		if err := line("compaction", c); err != nil {
			return nil, err
		}
	}
	for _, rq := range x.requestRows() {
		if err := line("request", rq); err != nil {
			return nil, err
		}
	}
	for _, p := range x.prompts {
		if err := line("prompt", p.doc()); err != nil {
			return nil, err
		}
	}
	for _, c := range x.catalogs {
		if err := line("tools", c.doc()); err != nil {
			return nil, err
		}
	}
	for _, sp := range spans(x.spans).Spans {
		if err := line("span", sp); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// ── otlp ───────────────────────────────────────────────────────────

// otlpScope is the instrumentation scope the export's records and
// spans name: the records are rebuilt, not the producer's own.
const otlpScope = "github.com/weftbase/weftbase/weftbase/export"

// marshalOTLP is protojson, compacted: protojson's whitespace is
// deliberately unstable, and an export is the same bytes every time.
func marshalOTLP(m proto.Message) (json.RawMessage, error) {
	b, err := protojson.Marshal(m)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// identityAttrs are the attributes every rebuilt record carries: the
// run id, the identity chain obsdb derives the run row from, and the
// caller metadata (the core stamps its metadata on every record).
func (x *runExport) identityAttrs() map[string]any {
	r := x.run.RunRow
	m := map[string]any{"weft.run.id": r.ID}
	for k, v := range r.Meta {
		m[k] = v
	}
	set := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	set("gen_ai.agent.name", r.Agent)
	set("weft.session.id", r.SessionID)
	set("weft.session.namespace", r.Namespace)
	set("weft.session.public_id", r.PublicID)
	set("weft.forked_from", r.ForkedFrom)
	set("weft.resumed_from", r.ResumedFrom)
	if r.Turn != 0 {
		m["weft.turn"] = strconv.Itoa(r.Turn)
	}
	return m
}

func (x *runExport) record(t time.Time, eventName, body string, attrs map[string]any) *logspb.LogRecord {
	all := x.identityAttrs()
	for k, v := range attrs {
		all[k] = v
	}
	return &logspb.LogRecord{
		TimeUnixNano:         unixNanos(t),
		ObservedTimeUnixNano: unixNanos(t),
		SeverityNumber:       logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
		EventName:            eventName,
		Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}},
		Attributes:           keyValues(all),
		TraceId:              otlpID(x.run.TraceID),
	}
}

// eventAttrs rebuilds the attributes the core stamps on an event
// record from its body (recordEvent): the type and pos, the step of a
// step or steer event, a tool event's seq and call, and run_start's
// lineage, manifest, instructions and version.
func (x *runExport) eventAttrs(pe obsdb.PosEvent) (map[string]any, bool) {
	var h struct {
		Type   string `json:"type"`
		Index  *int   `json:"index"`
		Step   *int   `json:"step"`
		Seq    *int64 `json:"seq"`
		CallID string `json:"call_id"`
		Name   string `json:"name"`
		Error  bool   `json:"is_error"`
	}
	_ = json.Unmarshal(pe.Event, &h)
	a := map[string]any{"weft.record": "event", "weft.event.type": h.Type, "weft.event.pos": pe.Pos}
	// The chain's content marks, as obsdb stored them: a re-ingested
	// copy badges the same events stripped or truncated.
	if pe.Content != "" {
		a["weft.content"] = pe.Content
	}
	if pe.TruncatedBytes > 0 {
		a["weft.content.truncated_bytes"] = pe.TruncatedBytes
	}
	switch h.Type {
	case "step_start", "step_finish":
		if h.Index != nil {
			a["weft.step.index"] = int64(*h.Index)
		}
	case "steered":
		if h.Step != nil {
			a["weft.step.index"] = int64(*h.Step)
		}
	case "tool_start", "tool_finish":
		if h.Seq != nil {
			a["weft.tool.seq"] = *h.Seq
		}
		a["gen_ai.tool.call.id"], a["gen_ai.tool.name"] = h.CallID, h.Name
	case "run_start":
		r := x.run.RunRow
		set := func(k, v string) {
			if v != "" {
				a[k] = v
			}
		}
		set("weft.parent.run.id", r.ParentRunID)
		set("weft.parent.call.id", r.ParentCallID)
		set("weft.caller.run.id", r.CallerRunID)
		set("weft.caller.call.id", r.CallerCallID)
		set("weft.manifest.hash", r.ManifestHash)
		set("weft.instructions.hash", r.InstructionsHash)
		set("weft.version", r.WeftVersion)
	}
	return a, h.Type == "tool_finish" && h.Error
}

func (x *runExport) otlpLogs() *collogspb.ExportLogsServiceRequest {
	var recs []*logspb.LogRecord
	for _, pe := range x.events {
		attrs, warn := x.eventAttrs(pe)
		rec := x.record(pe.Time, "weft.event", string(pe.Event), attrs)
		if warn {
			rec.SeverityNumber = logspb.SeverityNumber_SEVERITY_NUMBER_WARN
		}
		recs = append(recs, rec)
	}
	start := x.run.Started
	for _, b := range x.batches {
		var count []json.RawMessage
		_ = json.Unmarshal(b.Messages, &count)
		a := map[string]any{
			"weft.record": "messages", "weft.messages.index": b.Index,
			"weft.messages.count": int64(len(count)), "weft.content": "full",
		}
		if b.Step >= 0 {
			a["weft.step.index"] = int64(b.Step)
		}
		// An input flag the backend inferred (InputDerived) is not
		// stamped: the copy infers it again and reads derived, as the
		// source does.
		if b.Input && !b.InputDerived {
			a["weft.messages.input"] = true
		}
		recs = append(recs, x.record(start, "weft.messages", string(b.Messages), a))
	}
	for _, c := range x.compactions {
		if c.Scope == obsdb.CompactionRun {
			a := map[string]any{
				"weft.record": "messages", "weft.messages.index": c.Index,
				"weft.messages.count": int64(c.Entries), "weft.content": "full",
				"weft.messages.reason":   obsdb.ReasonCompacted,
				"weft.messages.from_seq": c.FromSeq, "weft.messages.to_seq": c.ToSeq,
				"weft.compaction.scope": c.Scope, "weft.compaction.hash": c.Hash,
			}
			if c.Step >= 0 {
				a["weft.step.index"] = int64(c.Step)
			}
			recs = append(recs, x.record(start, "weft.messages", string(c.Messages), a))
			continue
		}
		body, _ := json.Marshal(map[string]any{
			"scope": c.Scope, "hash": c.Hash, "reason": c.Reason, "replaced": c.Replaced,
			"entries": c.Entries, "tokens_before": c.TokensBefore, "tokens_after": c.TokensAfter,
		})
		recs = append(recs, x.record(start, "weft.compaction", string(body), map[string]any{
			"weft.record": obsdb.RecordCompaction, "weft.compaction.scope": c.Scope, "weft.compaction.hash": c.Hash,
		}))
	}
	for _, rq := range x.requests {
		a := map[string]any{"weft.record": "request", "weft.request.index": rq.Index, "weft.content": "full"}
		if rq.Step >= 0 {
			a["weft.step.index"] = int64(rq.Step)
		}
		if rq.Content == obsdb.HoleStripped {
			a["weft.content"] = "stripped"
		}
		if rq.TruncatedBytes > 0 {
			a["weft.content.truncated_bytes"] = rq.TruncatedBytes
		}
		if rq.SystemHash != "" {
			a["weft.system.hash"] = rq.SystemHash
		}
		if rq.CatalogHash != "" {
			a["weft.catalog.hash"] = rq.CatalogHash
		}
		if rq.Attempt > 0 {
			a["weft.attempt.index"] = rq.Attempt
		}
		recs = append(recs, x.record(rq.Time, "weft.request", string(rq.Raw), a))
	}
	for _, ref := range x.prompts {
		if p := ref.prompt; p != nil {
			body, _ := json.Marshal(struct {
				Hash     string                `json:"hash"`
				Text     string                `json:"text"`
				Segments []obsdb.PromptSegment `json:"segments,omitempty"`
			}{p.Hash, p.Text, p.Segments})
			if p.Content == obsdb.HoleDerived {
				body = nil // see derivedBody
			}
			a := map[string]any{"weft.record": "prompt", "weft.prompt.index": p.Index, "weft.system.hash": p.Hash, "weft.content": "full"}
			if p.TruncatedBytes > 0 {
				a["weft.content.truncated_bytes"] = p.TruncatedBytes
			}
			recs = append(recs, x.record(p.Time, "weft.prompt", string(body), a))
		}
	}
	for _, ref := range x.catalogs {
		if c := ref.catalog; c != nil {
			body, _ := json.Marshal(struct {
				Hash  string            `json:"hash"`
				Tools []obsdb.ToolEntry `json:"tools"`
			}{c.Hash, catalogOf(*c).Tools})
			if c.Content == obsdb.HoleDerived {
				body = nil // see derivedBody
			}
			a := map[string]any{"weft.record": "tools", "weft.tools.index": c.Index, "weft.catalog.hash": c.Hash, "weft.content": "full"}
			if c.TruncatedBytes > 0 {
				a["weft.content.truncated_bytes"] = c.TruncatedBytes
			}
			recs = append(recs, x.record(c.Time, "weft.tools", string(body), a))
		}
	}
	// derivedBody: a prompt or tools record stored derived (a malformed
	// producer: its body did not parse) is exported with its hash
	// attribute and an empty body, which reads back derived again. The
	// malformed body itself is lost: obsdb's reader keeps only the hash
	// it fell back to (PromptRecordOf, ToolsRecordOf).

	// The run's last-seen: heartbeats are never stored, so the newest
	// one is what the row's last_seen remembers of them.
	if !x.run.LastSeen.IsZero() {
		recs = append(recs, x.record(x.run.LastSeen, "weft.heartbeat", "", map[string]any{"weft.record": "heartbeat"}))
	}
	var res map[string]any
	if x.run.Service != "" {
		res = map[string]any{"service.name": x.run.Service}
	}
	return &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  &resourcepb.Resource{Attributes: keyValues(res)},
		ScopeLogs: []*logspb.ScopeLogs{{Scope: &commonpb.InstrumentationScope{Name: otlpScope}, LogRecords: recs}},
	}}}
}

// otlpTraces is the run's spans verbatim, grouped by their resource.
func (x *runExport) otlpTraces() *coltracepb.ExportTraceServiceRequest {
	out := &coltracepb.ExportTraceServiceRequest{}
	groups := map[string]*tracepb.ScopeSpans{}
	for _, s := range x.spans {
		res := s.Resource
		if res == nil && s.Service != "" {
			res = map[string]any{"service.name": s.Service}
		}
		key, _ := json.Marshal(res)
		ss, ok := groups[string(key)]
		if !ok {
			ss = &tracepb.ScopeSpans{Scope: &commonpb.InstrumentationScope{Name: otlpScope}}
			groups[string(key)] = ss
			out.ResourceSpans = append(out.ResourceSpans, &tracepb.ResourceSpans{
				Resource: &resourcepb.Resource{Attributes: keyValues(res)}, ScopeSpans: []*tracepb.ScopeSpans{ss},
			})
		}
		sp := &tracepb.Span{
			TraceId: otlpID(s.TraceID), SpanId: otlpID(s.SpanID), ParentSpanId: otlpID(s.ParentSpanID),
			Name: s.Name, Kind: tracepb.Span_SpanKind(s.Kind),
			StartTimeUnixNano: unixNanos(s.Start), EndTimeUnixNano: unixNanos(s.End),
			Attributes: keyValues(s.Attrs),
			Status:     &tracepb.Status{Code: tracepb.Status_StatusCode(s.StatusCode), Message: s.StatusMessage},
		}
		for _, ev := range s.Events {
			sp.Events = append(sp.Events, &tracepb.Span_Event{TimeUnixNano: unixNanos(ev.Time), Name: ev.Name, Attributes: keyValues(ev.Attrs)})
		}
		ss.Spans = append(ss.Spans, sp)
	}
	return out
}

// otlpID is a hex id as OTLP/JSON spells it: the hex string itself.
// protojson writes a bytes field as base64, and lowercase hex is valid
// base64 — so the bytes the hex decodes to as base64 marshal back to
// the hex string exactly, the spelling obsdb.FromOTLP… (idHex) reads.
// An id that is not hex of a whole number of base64 quanta is sent as
// its raw bytes.
func otlpID(id string) []byte {
	if id == "" {
		return nil
	}
	if b, err := base64.StdEncoding.DecodeString(id); err == nil && len(id)%4 == 0 && base64.StdEncoding.EncodeToString(b) == id {
		return b
	}
	return []byte(id)
}

func unixNanos(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}

// keyValues renders an attribute map as OTLP attributes, keys sorted.
func keyValues(m map[string]any) []*commonpb.KeyValue {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*commonpb.KeyValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, &commonpb.KeyValue{Key: k, Value: anyValueOf(m[k])})
	}
	return out
}

// anyValueOf is the attribute value shapes of obsdb's model (string,
// bool, int64, float64, []any, map[string]any) as OTLP AnyValues.
func anyValueOf(v any) *commonpb.AnyValue {
	switch x := v.(type) {
	case string:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: x}}
	case bool:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: x}}
	case int64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: x}}
	case int:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(x)}}
	case float64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: x}}
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return anyValueOf(i)
		}
		f, _ := x.Float64()
		return anyValueOf(f)
	case []any:
		arr := &commonpb.ArrayValue{}
		for _, e := range x {
			arr.Values = append(arr.Values, anyValueOf(e))
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: arr}}
	case map[string]any:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: keyValues(x)}}}
	case nil:
		return &commonpb.AnyValue{}
	}
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprint(v)}}
}
