package v1

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"go.yaml.in/yaml/v4"

	"github.com/weftbase/weftbase/api/openapi"
	"github.com/weftbase/weftbase/events"
	obsqlite "github.com/weftbase/weftbase/obsdb/sqlite"
	"github.com/weftbase/weftbase/registry"
)

// contract checks answers against api/openapi/v1.yaml: the documented
// status, the schema, and no field the schema does not name, whatever
// its additionalProperties say. A field whose schema names no properties
// (Loose) is open; an answer's must name them (fieldless).
type contract struct {
	t     *testing.T
	doc   map[string]any
	found map[string]string // a finding → the first request that gave it
	asked map[string]bool   // the operations answered 200
}

func newContract(t *testing.T) *contract {
	c := &contract{t: t, found: map[string]string{}, asked: map[string]bool{}}
	if err := yaml.Unmarshal(openapi.V1, &c.doc); err != nil {
		t.Fatal(err)
	}
	return c
}

// fieldless are the routes that answer a document of weft's own, which
// v1.yaml does not repeat field by field.
var fieldless = []string{"/v1/manifest"}

// at is the node at a path of the document's keys.
func at(node any, path ...string) any {
	for _, k := range path {
		m, _ := node.(map[string]any)
		node = m[k]
	}
	return node
}

// resolve follows $ref.
func (c *contract) resolve(node any) map[string]any {
	for {
		m, _ := node.(map[string]any)
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		node = at(c.doc, strings.Split(strings.TrimPrefix(ref, "#/"), "/")...)
		if node == nil {
			c.t.Fatalf("v1.yaml: %s names nothing", ref)
		}
	}
}

// get answers GET url, an instance of the route tmpl, checked, into doc
// (which may be nil).
func (c *contract) get(h http.Handler, tmpl, url string, doc any) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
	note := func(where, what string) {
		if k := "GET " + tmpl + ": " + where + ": " + what; c.found[k] == "" {
			c.found[k] = url
		}
	}
	answers := at(c.doc, "paths", tmpl, "get", "responses")
	answer := c.resolve(at(answers, fmt.Sprint(rec.Code)))
	if answer == nil {
		note(fmt.Sprint(rec.Code), "the status is not documented: "+rec.Body.String())
		return
	}
	if rec.Code != http.StatusOK {
		note(fmt.Sprint(rec.Code), "not answered: "+rec.Body.String())
		return
	}
	var v any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		note("body", err.Error())
		return
	}
	c.asked[tmpl] = true
	schema := at(answer, "content", "application/json", "schema")
	if len(c.properties(schema)) == 0 && !slices.Contains(fieldless, tmpl) {
		note("body", "the schema names no field")
	}
	c.check(schema, v, "", note)
	if doc != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), doc); err != nil {
			c.t.Fatalf("GET %s: %v", url, err)
		}
	}
}

// check is v against a schema; at is its place in the answer.
func (c *contract) check(schema, v any, at string, note func(at, what string)) {
	c.valid(schema, v, at, note)
	c.documented(schema, v, at, note)
}

// valid is the part of JSON Schema v1.yaml uses; a keyword it does not
// know fails, so that none is taken as checked.
func (c *contract) valid(schema, v any, at string, note func(at, what string)) {
	m := c.resolve(schema)
	for key, arg := range m {
		switch key {
		case "description", "default", "minimum", "maximum", "example":
		case "type":
			types, ok := arg.([]any)
			if !ok {
				types = []any{arg}
			}
			if !slices.ContainsFunc(types, func(t any) bool { return ofType(v, t.(string)) }) {
				note(at, fmt.Sprintf("%T is no %v", v, arg))
			}
		case "format":
			if s, ok := v.(string); ok && arg == "date-time" {
				if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
					note(at, err.Error())
				}
			}
		case "const":
			if v != arg {
				note(at, fmt.Sprintf("%v is not %v", v, arg))
			}
		case "enum":
			if !slices.Contains(arg.([]any), v) {
				note(at, fmt.Sprintf("%v is none of %v", v, arg))
			}
		case "required":
			if o, ok := v.(map[string]any); ok {
				for _, k := range arg.([]any) {
					if _, has := o[k.(string)]; !has {
						note(at, fmt.Sprintf("no %v", k))
					}
				}
			}
		case "properties":
			o, _ := v.(map[string]any)
			for k, s := range arg.(map[string]any) {
				if x, has := o[k]; has {
					c.valid(s, x, at+"."+k, note)
				}
			}
		case "additionalProperties":
			if s, ok := arg.(map[string]any); ok {
				o, _ := v.(map[string]any)
				for k, x := range o {
					if c.properties(m)[k] == nil {
						c.valid(s, x, at+".*", note)
					}
				}
			}
		case "items":
			a, _ := v.([]any)
			for _, x := range a {
				c.valid(arg, x, at+"[]", note)
			}
		case "allOf":
			for _, s := range arg.([]any) {
				c.valid(s, v, at, note)
			}
		case "oneOf":
			fits := 0
			for _, s := range arg.([]any) {
				ok := true
				c.valid(s, v, at, func(string, string) { ok = false })
				if ok {
					fits++
				}
			}
			if fits != 1 {
				note(at, fmt.Sprintf("fits %d of oneOf", fits))
			}
		default:
			c.t.Fatalf("v1.yaml: the check does not know the keyword %s", key)
		}
	}
}

func ofType(v any, t string) bool {
	switch v := v.(type) {
	case nil:
		return t == "null"
	case bool:
		return t == "boolean"
	case string:
		return t == "string"
	case float64:
		return t == "number" || t == "integer" && v == float64(int64(v))
	case []any:
		return t == "array"
	default:
		return t == "object"
	}
}

// properties are the fields a schema names, those of its parts included.
func (c *contract) properties(schema any) map[string]any {
	m := c.resolve(schema)
	out := map[string]any{}
	if p, ok := m["properties"].(map[string]any); ok {
		maps.Copy(out, p)
	}
	for _, key := range []string{"allOf", "oneOf"} {
		parts, _ := m[key].([]any)
		for _, s := range parts {
			maps.Copy(out, c.properties(s))
		}
	}
	return out
}

// documented finds the fields of v the schema does not name.
func (c *contract) documented(schema, v any, at string, note func(at, what string)) {
	m := c.resolve(schema)
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			c.documented(m["items"], x, at+"[]", note)
		}
	case map[string]any:
		props := c.properties(m)
		if _, typed := m["additionalProperties"].(map[string]any); typed || len(props) == 0 {
			return
		}
		for k, x := range v {
			if props[k] == nil {
				note(at, "undocumented "+k)
			} else {
				c.documented(props[k], x, at+"."+k, note)
			}
		}
	}
}

// walk asks every session, turn, step and run route of all h holds.
func (c *contract) walk(h http.Handler) {
	esc := url.PathEscape
	runs := map[string]bool{}
	var sessions struct{ Sessions []sessionRow }
	c.get(h, "/v1/sessions", "/v1/sessions?limit=200", &sessions)
	for _, s := range sessions.Sessions {
		path, ns := "/v1/sessions/"+esc(s.ID), "?namespace="+url.QueryEscape(s.Namespace)
		for _, sub := range []string{"", "/public_id", "/timeline", "/entries", "/conversation"} {
			c.get(h, "/v1/sessions/{id}"+sub, path+sub+ns, nil)
		}
		if s.PublicID != "" {
			c.get(h, "/v1/public/{id}", "/v1/public/"+esc(s.PublicID), nil)
		}
		c.get(h, "/v1/sessions/{id}/issues", path+"/issues"+ns, nil)
		c.get(h, "/v1/sessions/{id}/family", path+"/family"+ns, nil)
		var turns turnsDoc
		c.get(h, "/v1/sessions/{id}/turns", path+"/turns"+ns, &turns)
		for _, t := range turns.Turns {
			var turn turnDoc
			c.get(h, "/v1/sessions/{id}/turns/{turn}", path+"/turns/"+esc(t.Key)+ns, &turn)
			c.get(h, "/v1/sessions/{id}/issues", path+"/issues"+ns+"&turn="+esc(t.Key), nil)
			var lines stepLines
			c.get(h, "/v1/sessions/{id}/turns/{turn}/steps", path+"/turns/"+esc(t.Key)+"/steps"+ns+"&include=spans", &lines)
			for _, st := range lines.Steps {
				for k := range len(st.Restarts) + 1 {
					c.get(h, "/v1/sessions/{id}/turns/{turn}/steps/{n}", fmt.Sprintf("%s/turns/%s/steps/%d%s&attempt=%d", path, esc(t.Key), st.Step, ns, k+1), nil)
				}
			}
			for _, r := range turn.Nested {
				runs[r.ID] = true
			}
		}
	}
	var page struct{ Runs []runRow }
	c.get(h, "/v1/runs", "/v1/runs?limit=200&all=1&chains=0", &page)
	c.get(h, "/v1/runs", "/v1/runs?limit=200", nil)
	for _, r := range page.Runs {
		if !r.LedgerOnly {
			runs[r.ID] = true
		}
	}
	ids := slices.Sorted(maps.Keys(runs))
	for _, id := range ids {
		path := "/v1/runs/" + esc(id)
		var run runRow
		c.get(h, "/v1/runs/{id}", path, &run)
		for _, sub := range []string{"/events", "/spans", "/requests", "/tools", "/logs", "/issues", "/family"} {
			c.get(h, "/v1/runs/{id}"+sub, path+sub, nil)
		}
		c.get(h, "/v1/runs/{id}/export", path+"/export?format=json", nil)
		c.get(h, "/v1/runs/{id}/spans", path+"/spans?tree=1&chain=1", nil)
		c.get(h, "/v1/runs/{id}/steps", path+"/steps?include=spans", nil)
		for n := range run.Steps {
			c.get(h, "/v1/runs/{id}/steps/{n}", fmt.Sprintf("%s/steps/%d", path, run.OwnFirstStep+n), nil)
		}
		c.get(h, "/v1/runs/{id}/export", path+"/export?format=json&tree=1", nil)
		c.get(h, "/v1/runs/{id}/requests", path+"/requests?refs=1", nil)
		var tr transcript
		c.get(h, "/v1/runs/{id}/transcript", path+"/transcript", &tr)
		if len(tr.Batches) > 0 && run.RequestCount > 0 {
			c.get(h, "/v1/runs/{id}/transcript", path+"/transcript?step="+fmt.Sprint(run.OwnFirstStep), nil)
		}
		c.get(h, "/v1/runs/{id}/logs", path+"/logs?chain=1&tree=1&limit=1", nil)
		c.get(h, "/v1/diff", "/v1/diff?a="+url.QueryEscape(id)+"&b="+url.QueryEscape(ids[0]), nil)
	}
	var traces tracesPage
	c.get(h, "/v1/traces", "/v1/traces?limit=200", &traces)
	for _, tr := range traces.Traces {
		c.get(h, "/v1/traces/{id}", "/v1/traces/"+tr.TraceID, nil)
	}
	c.get(h, "/v1/meta", "/v1/meta", nil)
	c.get(h, "/v1/settings/pricing", "/v1/settings/pricing", nil)
	for _, by := range []string{"total", "agent", "model", "tool", "error_type", "step"} {
		c.get(h, "/v1/stats", "/v1/stats?since=2020-01-01T00:00:00Z&by="+by, nil)
	}
}

// agents asks the inventory's routes.
func (c *contract) agents(h http.Handler) {
	const since = "since=2020-01-01T00:00:00Z"
	c.get(h, "/v1/agents", "/v1/agents", nil)
	var list struct{ Agents []agentListRow }
	c.get(h, "/v1/agents", "/v1/agents?include=summary&"+since, &list)
	for _, a := range list.Agents {
		if a.Registered {
			c.get(h, "/v1/agents/{name}", "/v1/agents/"+url.PathEscape(a.Name)+"?"+since, nil)
			c.get(h, "/v1/agents/{name}/versions", "/v1/agents/"+url.PathEscape(a.Name)+"/versions", nil)
		}
	}
	c.get(h, "/v1/tools", "/v1/tools?"+since, nil)
}

// TestAnswersMatchTheContract asks every JSON route that reads sessions,
// turns, steps, runs, traces, agents, tools and statistics about every
// stored fixture, and about runs of the ledger, and holds each answer to
// v1.yaml.
func TestAnswersMatchTheContract(t *testing.T) {
	c := newContract(t)
	fixtures, err := filepath.Glob("../../../obsdb/testdata/contract/*/logs.json")
	if err != nil || len(fixtures) == 0 {
		t.Fatal("no fixtures", err)
	}
	for _, f := range fixtures {
		db, err := obsqlite.Open(filepath.Join(t.TempDir(), "obs.db"))
		if err != nil {
			t.Fatal(err)
		}
		h := contractServer(t, db, filepath.Base(filepath.Dir(f)))
		c.walk(h)
		c.get(h, "/v1/runs", "/v1/runs?limit=200&sort=started", nil) // a search
		_ = db.Close()
	}
	led := newLedgerFixture(t)
	_, resume := led.chain(t)
	led.admit(t, "s_queued", "refund", 0)
	led.versions(t)
	c.walk(led.h)
	c.agents(led.h)
	c.get(led.h, "/v1/runs/{id}/status", "/v1/runs/"+resume+"/status", nil)
	var approvals approvalsPage
	c.get(led.h, "/v1/approvals", "/v1/approvals", &approvals)
	c.get(led.h, "/v1/approvals/{id}", "/v1/approvals/"+approvals.Approvals[0].ID, nil)
	appDB := sqliteDB(t)
	contractServer(t, appDB, "wait_open")
	held := newHeldAgent(t, appDB, &otel.ContentConfig{}, wefttest.ToolCalls(wefttest.Call{Name: "look", ID: "l1", Args: `{}`}), refundAndEmail, wefttest.Say("Done."))
	c.get(held.h, "/v1/approvals", "/v1/approvals?include=app", &approvals)
	if approvals.AppWaits == nil || len(*approvals.AppWaits) == 0 {
		t.Error("no app wait is held to the document")
	}
	run := held.ask(held.s, "s1", "Refund it.")
	held.decide(run, events.System)
	c.get(held.h, "/v1/approvals/{id}", "/v1/approvals/"+held.pending(run)["c1"].ID, nil)

	for _, k := range slices.Sorted(maps.Keys(c.found)) {
		t.Errorf("%s (%s)", k, c.found[k])
	}
	// The routes walk asks are the contract's: a new one is asked too.
	for path := range at(c.doc, "paths").(map[string]any) {
		of := slices.ContainsFunc([]string{"/v1/sessions", "/v1/runs", "/v1/stats", "/v1/agents", "/v1/tools", "/v1/traces", "/v1/diff", "/v1/meta", "/v1/settings/pricing"},
			func(p string) bool { return strings.HasPrefix(path, p) }) && !strings.Contains(path, "/diff/")
		if of && at(c.doc, "paths", path, "get", "responses", "200", "content", "application/json") != nil && !c.asked[path] {
			t.Errorf("GET %s was not asked", path)
		}
	}
}

// versions registers two more builds of support, whose manifests say all
// a manifest can.
func (f *ledgerFixture) versions(t *testing.T) {
	t.Helper()
	reg := registry.New(f.control, events.New(f.control))
	for i, tools := range []string{
		`{"name":"order_lookup","description":"Read an order.","input_schema":{"type":"object"}}`,
		`{"name":"order_lookup","description":"Read one order.","input_schema":{"type":"object"},"timeout":"2s"},{"name":"refund_order","description":"Refund.","require_approval":true,"input_schema":{"type":"object"}},{"name":"clerk","description":"Ask the clerk.","subagent":"clerk","input_schema":{"type":"object"}}`,
	} {
		body := fmt.Appendf(nil, `{"weft":1,"agents":[{"name":"support","model":{"provider":"openai","name":"gpt-%d"},"instructions":"Help.","tools":[%s],"policy":{"parallelism":4,"max_steps":%d,"max_result_bytes":65536,"max_model_retries":3,"timeout":"30s","detect_loops":3,"strict_input":true,"stop_when":["done"],"usage_limit":{"input_tokens":9000,"output_tokens":%d}}}]}`, i, tools, 10+i, 100+i)
		if _, err := reg.RegisterIn(t.Context(), f.s, fmt.Sprintf("sha256:v%d", i), "binary", []registry.AgentSpec{{Name: "support", Manifest: body, ManifestHash: registry.ManifestHash(body)}}); err != nil {
			t.Fatal(err)
		}
	}
}
