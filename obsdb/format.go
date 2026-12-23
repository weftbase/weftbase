package obsdb

import (
	"fmt"
	"strconv"
)

// RecordFormat is the weft.record.v this build reads: the format of a
// weft producer's spans and records, a resource attribute (record
// contract §1). A producer that names none is read by the same names.
const RecordFormat = 2

const attrRecordFormat = "weft.record.v"

// Skipped is what Readable took out of a batch: one weft producer's
// rows of a format this build does not read.
type Skipped struct {
	Service, WeftVersion string
	// Older is false for a format newer than this build's (or one that
	// is no number).
	Older bool
	Rows  int64 // spans and records
}

// Readable is b without the weft spans and records of another format,
// and what it left out, one Skipped per producer and side, in order of
// first sight. Their names mean something else in this one (or nothing),
// so no row of theirs is stored; another producer's rows pass untouched,
// whatever their resource. Every backend's Write applies it, and the
// ClickHouse views state it for a stock collector's inserts.
func Readable(b Batch) (Batch, []Skipped) {
	var out []Skipped
	skip := func(service string, resource map[string]any) {
		v, isInt := formatOf(resource)
		k := Skipped{Service: service, WeftVersion: attr(resource, "weft.version"), Older: isInt && v < RecordFormat}
		for i := range out {
			if o := out[i]; o.Service == k.Service && o.WeftVersion == k.WeftVersion && o.Older == k.Older {
				out[i].Rows++
				return
			}
		}
		k.Rows = 1
		out = append(out, k)
	}
	kept := b
	kept.Spans, kept.Records = nil, nil
	for _, s := range b.Spans {
		if attr(s.Attrs, attrRunID) != "" && otherFormat(s.Resource) {
			skip(s.Service, s.Resource)
			continue
		}
		kept.Spans = append(kept.Spans, s)
	}
	for _, r := range b.Records {
		if attr(r.Attrs, attrRecord) != "" && otherFormat(r.Resource) {
			skip(r.Service, r.Resource)
			continue
		}
		kept.Records = append(kept.Records, r)
	}
	return kept, out
}

func otherFormat(resource map[string]any) bool {
	if _, ok := resource[attrRecordFormat]; !ok {
		return false
	}
	v, ok := formatOf(resource)
	return !ok || v != RecordFormat
}

func formatOf(resource map[string]any) (int64, bool) {
	n, err := strconv.ParseInt(fmt.Sprint(resource[attrRecordFormat]), 10, 64)
	return n, err == nil
}
