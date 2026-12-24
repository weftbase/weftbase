package obsdbtest

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/weftbase/weftbase/obsdb"
)

// Stored is a database's worth of records for the test of a migration:
// weft's contract fixtures under dir, the ids of each its own,
// AskedShapes, and a run that died in its second step.
func Stored(tb testing.TB, dir string) []obsdb.Batch {
	tb.Helper()
	files, err := filepath.Glob(dir + "/*/traces.json")
	if err != nil || len(files) == 0 {
		tb.Fatal("no fixtures under ", dir, err)
	}
	var out []obsdb.Batch
	for i, f := range files {
		n := fmt.Sprintf("%02x", 0x20+i)
		ids := strings.NewReplacer(`"a11000`, `"a`+n+`000`, `"7ace00`, `"7`+n+`e00`, `"m00000`, `"m`+n+`000`, `"5ba000`, `"5`+n+`000`)
		read := func(name string) []byte {
			b, err := os.ReadFile(filepath.Join(filepath.Dir(f), name))
			if os.IsNotExist(err) {
				return []byte("{}")
			}
			if err != nil {
				tb.Fatal(err)
			}
			return []byte(strings.ReplaceAll(ids.Replace(string(b)), `\"a11000`, `\"a`+n+`000`))
		}
		var traces coltracepb.ExportTraceServiceRequest
		var logs collogspb.ExportLogsServiceRequest
		if err := protojson.Unmarshal(read("traces.json"), &traces); err != nil {
			tb.Fatal(f, err)
		}
		if err := protojson.Unmarshal(read("logs.json"), &logs); err != nil {
			tb.Fatal(f, err)
		}
		out = append(out, obsdb.Batch{Spans: obsdb.FromOTLPTraces(&traces), Records: obsdb.FromOTLPLogs(&logs)})
	}
	asked := AskedShapes(time.Now().UTC().Truncate(time.Second))
	for _, name := range slices.Sorted(maps.Keys(asked)) {
		out = append(out, asked[name])
	}
	var cut obsdb.Batch
	for i, body := range []string{`{"type":"run_start","id":"cut"}`, `{"type":"step_start","index":0}`,
		`{"type":"step_finish","index":0,"reason":"tool_calls","usage":{"input_tokens":10,"output_tokens":5}}`, `{"type":"step_start","index":1}`} {
		typ, _, _ := strings.Cut(strings.TrimPrefix(body, `{"type":"`), `"`)
		r := record("cut", "event", typ, int64(i), body, nil)
		if i > 0 {
			r.Attrs["weft.step.index"] = int64(i / 3)
		}
		cut.Records = append(cut.Records, r)
	}
	cut.Records = append(cut.Records, record("cut", "delta", "text_delta", 0, `{"type":"text_delta","text":"so"}`, nil))
	return append(out, cut)
}
