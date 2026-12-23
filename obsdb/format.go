package obsdb

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

// RecordFormat is the weft.record.v this build reads: the format of a
// weft producer's spans and records, a resource attribute (record
// contract §1). A producer that names none is read by the same names.
const RecordFormat = 2

const attrRecordFormat = "weft.record.v"

// Skipped is what Readable took out of a batch: one producer's rows,
// for one reason.
type Skipped struct {
	Service, WeftVersion string
	Reason               string // SkipOlder, SkipNewer or SkipBounds
	Rows                 int64  // spans and records
}

// Why a row is not stored.
const (
	SkipOlder = "older format"
	// SkipNewer is a format newer than this build's, or one that is no
	// number.
	SkipNewer = "newer format"
	// SkipBounds is an identity attribute longer, or a count larger,
	// than a weft producer writes (outOfBounds).
	SkipBounds = "out of bounds"
)

// What an attribute may hold. The ClickHouse views state the same
// numbers (bounds_test.go).
const (
	// MaxSessionIDBytes caps weft.session.id and weft.session.namespace:
	// weft's own caps (journal.MaxSessionIDBytes, MaxNamespaceBytes).
	MaxSessionIDBytes = 128
	// MaxIDBytes caps every other identity attribute: a run id may be
	// the caller's own text, and a Subagent child's grows with its
	// depth. It is weft's cap of a metadata value, the longest text it
	// puts in an attribute of its own accord.
	MaxIDBytes = 1024
	// MaxSteps caps a run's step count and step index: a weft session
	// holds at most journal.MaxSegmentRecords records, and each step is
	// at least one. Readers list a run's steps, so the count sizes what
	// they build.
	MaxSteps = 50_000
	// maxCount caps the other numbers a row is placed by (turn, tool
	// seq, pending): what a stored column holds.
	maxCount = math.MaxInt32
)

var (
	sessionAttrs = []string{attrSessionID, attrNamespace}
	idAttrs      = []string{attrRunID, attrParentRunID, attrParentCallID, attrCallerRunID, attrCallerCallID,
		attrForkedFrom, attrResumedFrom, attrPublicID, "weft.session.parent"}
	stepAttrs  = []string{attrStepIndex, "weft.run.steps"}
	countAttrs = []string{attrTurn, attrToolSeq, "weft.run.pending"}
)

// Readable is b without the rows this build cannot store as what they
// say, and what it left out, one Skipped per producer and reason, in
// order of first sight: the weft spans and records of another format,
// whose names mean something else in this one (or nothing), and the rows
// out of bounds. Such a row is refused whole, never cut: two ids cut
// could become one, and a count cut would be a wrong number. Every
// backend's Write applies it, and the ClickHouse views state it for a
// stock collector's inserts.
func Readable(b Batch) (Batch, []Skipped) {
	var out []Skipped
	skip := func(why, service string, resource map[string]any) bool {
		if why == "" {
			return false
		}
		k := Skipped{Service: service, WeftVersion: attr(resource, "weft.version"), Reason: why}
		for i := range out {
			if o := out[i]; o.Service == k.Service && o.WeftVersion == k.WeftVersion && o.Reason == k.Reason {
				out[i].Rows++
				return true
			}
		}
		k.Rows = 1
		out = append(out, k)
		return true
	}
	kept := b
	kept.Spans, kept.Records = nil, nil
	for _, s := range b.Spans {
		if skip(refused(s.Attrs, attr(s.Attrs, attrRunID) != "", "", s.Resource), s.Service, s.Resource) {
			continue
		}
		kept.Spans = append(kept.Spans, s)
	}
	for _, r := range b.Records {
		body := ""
		if attr(r.Attrs, attrEventType) == "run_finish" {
			body = r.Body
		}
		if skip(refused(r.Attrs, attr(r.Attrs, attrRecord) != "", body, r.Resource), r.Service, r.Resource) {
			continue
		}
		kept.Records = append(kept.Records, r)
	}
	return kept, out
}

// refused is why a row is not stored, "" when it is. finish is a
// run_finish event's body.
func refused(attrs map[string]any, weft bool, finish string, resource map[string]any) string {
	if v, ok := resource[attrRecordFormat]; ok && weft {
		n, err := strconv.ParseInt(attrText(v), 10, 64)
		switch {
		case err != nil || n > RecordFormat:
			return SkipNewer
		case n < RecordFormat:
			return SkipOlder
		}
	}
	if outOfBounds(attrs, finish) {
		return SkipBounds
	}
	return ""
}

func outOfBounds(attrs map[string]any, finish string) bool {
	for _, k := range sessionAttrs {
		if len(attr(attrs, k)) > MaxSessionIDBytes {
			return true
		}
	}
	for _, k := range idAttrs {
		if len(attr(attrs, k)) > MaxIDBytes {
			return true
		}
	}
	for _, k := range stepAttrs {
		if !countWithin(attr(attrs, k), MaxSteps) {
			return true
		}
	}
	for _, k := range countAttrs {
		if !countWithin(attr(attrs, k), maxCount) {
			return true
		}
	}
	if finish == "" {
		return false
	}
	var body struct {
		Steps json.RawMessage `json:"steps"`
	}
	return json.Unmarshal([]byte(finish), &body) == nil && !countWithin(strings.Trim(string(body.Steps), `"`), MaxSteps)
}

// countWithin reports whether text, when it is a number, is a count of
// at most limit. Text that is none reads as absent everywhere.
func countWithin(text string, limit float64) bool {
	n, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return true
	}
	return n >= 0 && n <= limit && n == math.Trunc(n)
}
