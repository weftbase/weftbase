package httpapi_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"

	"github.com/weftbase/weftbase"
	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/observe/ingest"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/store/sqlite"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/tenant/keys"
)

// The cross-tenant suite. The kernel's own route table says what is
// tried: every route has a case below, or the suite fails.
//
// The victim is the tenant ten_victim of the default project's test
// environment. Every request is sent, byte for byte the same, to a node
// that holds the victim's data and to one that never did, by every kind
// of credential that is not the victim's. The two answers must be equal:
// status, body and stream. So nothing of the victim's is read, counted or
// listed, and its ids answer as ids that do not exist. After a write the
// victim's rows, in both stores, must be what they were.
//
// The project's own key sends each request last and must get a
// different answer (or change the rows): a case that names nothing real
// proves nothing, and fails.

// call is one request of a case. The {placeholders} of path and body
// are the victim's ids (victim.ids).
type call struct {
	path, body string
	// scoped: the control store alone answers it. It must never leak,
	// also where the route is on a list of gaps.
	scoped bool
}

func calls(paths ...string) tenancyCase {
	var c tenancyCase
	for _, p := range paths {
		c.calls = append(c.calls, call{path: p})
	}
	return c
}

func with(path, body string) tenancyCase { return calls().and(path, body) }

func (c tenancyCase) and(path, body string) tenancyCase {
	c.calls = append(c.calls, call{path: path, body: body})
	return c
}

func (c tenancyCase) scoped(path, body string) tenancyCase {
	c.calls = append(c.calls, call{path: path, body: body, scoped: true})
	return c
}

type tenancyCase struct {
	calls []call
	// nodeOnly: the route holds nothing of any tenant, so the project's
	// own key gets the same answer from both nodes. Why, in words.
	nodeOnly string
}

const (
	window      = "since=2000-01-01T00:00:00Z&until=2100-01-01T00:00:00Z"
	otlpLogBody = `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"timeUnixNano":"1790000000000000000","severityNumber":9,
		"eventName":"weft.event","body":{"stringValue":"{\"type\":\"step_start\"}"},"attributes":[
		{"key":"weft.record","value":{"stringValue":"event"}},{"key":"weft.run.id","value":{"stringValue":"%s"}},
		{"key":"weft.session.id","value":{"stringValue":"%s"}},
		{"key":"weft.event.type","value":{"stringValue":"step_start"}},{"key":"weft.event.pos","value":{"intValue":"{n}"}}]}]}]}]}`
	otlpSpanBody = `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"%s","spanId":"00000000{n}","name":"forged",
		"startTimeUnixNano":"1790000000000000000","endTimeUnixNano":"1790000000000000001","attributes":[
		{"key":"weft.run.id","value":{"stringValue":"%s"}}]}]}]}]}`
)

// tenancyCases is one case for every route of the kernel's table. A turn
// nothing is traced of yet has its run's id as its key: queued is
// queuedsession's turn, which the ledger alone knows, prompt and all.
var tenancyCases = map[string]tenancyCase{
	"GET /healthz":                       {calls: []call{{path: "/healthz"}}, nodeOnly: "liveness"},
	"GET /readyz":                        {calls: []call{{path: "/readyz"}}, nodeOnly: "readiness"},
	"GET /metrics":                       {calls: []call{{path: "/metrics"}}, nodeOnly: "the node's request counts by route pattern: every caller's together, no id and no tenant"},
	"GET /v1/settings/pricing":           {calls: []call{{path: "/v1/settings/pricing"}}, nodeOnly: "the node's price table"},
	"GET /v1/manifest":                   {calls: []call{{path: "/v1/manifest"}}, nodeOnly: "the weft.json the operator gave the node"},
	"POST /v1/auth/links":                {calls: []call{{path: "/v1/auth/links"}}, nodeOnly: "makes a link of the caller's own project"},
	"POST /v1/auth/sessions":             {calls: []call{{path: "/v1/auth/sessions", body: `{"token":"no such link"}`}}, nodeOnly: "names nobody: the one-time link token in the body is the credential"},
	"DELETE /v1/auth/sessions":           calls("/v1/auth/sessions"),
	"DELETE /v1/auth/sessions/current":   {calls: []call{{path: "/v1/auth/sessions/current"}}, nodeOnly: "names no session: it ends the one whose cookie the request carries"},
	"GET /v1/meta":                       calls("/v1/meta"),
	"GET /v1/events":                     calls("/v1/events", "/v1/events?resource_kind=run&resource_id={run}"),
	"GET /v1/agents":                     calls("/v1/agents?include=summary").scoped("/v1/agents", ""),
	"GET /v1/agents/{name}":              calls("/v1/agents/{agent}"),
	"GET /v1/agents/{name}/versions":     calls("/v1/agents/{agent}/versions"),
	"GET /v1/tools":                      calls("/v1/tools"),
	"GET /v1/manifests/{hash}":           calls("/v1/manifests/{manifest}"),
	"GET /v1/approvals":                  calls("/v1/approvals", "/v1/approvals?run={parked}", "/v1/approvals?include=app"),
	"GET /v1/approvals/{id}":             calls("/v1/approvals/{approval}"),
	"POST /v1/approvals/{id}/decision":   with("/v1/approvals/{approval}/decision", `{"decision":"deny","args_sha256":"wrong"}`).and("/v1/approvals/{approval}/decision", `{"decision":"approve","args_sha256":"{args}"}`),
	"GET /v1/runs":                       calls("/v1/runs", "/v1/runs?all=1", "/v1/runs?q=VICTIM", "/v1/runs?session={session}", "/v1/runs?id_prefix=vrun_").scoped("/v1/runs?status=queued", ""),
	"GET /v1/runs/stream":                calls("/v1/runs/stream?all=1"),
	"GET /v1/runs/{id}":                  calls("/v1/runs/{run}", "/v1/runs/{resume}", "/v1/runs/{child}").scoped("/v1/runs/{queued}", "").scoped("/v1/runs/{parked}", ""),
	"GET /v1/runs/{id}/status":           calls("/v1/runs/{run}/status", "/v1/runs/{queued}/status"),
	"GET /v1/runs/{id}/events":           calls("/v1/runs/{run}/events"),
	"GET /v1/runs/{id}/transcript":       calls("/v1/runs/{run}/transcript"),
	"GET /v1/runs/{id}/spans":            calls("/v1/runs/{run}/spans", "/v1/runs/{run}/spans?tree=1", "/v1/runs/{resume}/spans?chain=1"),
	"GET /v1/runs/{id}/steps/{n}":        calls("/v1/runs/{run}/steps/0"),
	"GET /v1/runs/{id}/steps":            calls("/v1/runs/{run}/steps?include=spans"),
	"GET /v1/runs/{id}/issues":           calls("/v1/runs/{run}/issues"),
	"GET /v1/runs/{id}/family":           calls("/v1/runs/{run}/family"),
	"GET /v1/runs/{id}/requests":         calls("/v1/runs/{run}/requests"),
	"GET /v1/runs/{id}/tools":            calls("/v1/runs/{run}/tools"),
	"GET /v1/runs/{id}/logs":             calls("/v1/runs/{run}/logs"),
	"GET /v1/runs/{id}/export":           calls("/v1/runs/{run}/export?format=json", "/v1/runs/{run}/export?format=otlp"),
	"GET /v1/runs/{id}/stream":           calls("/v1/runs/{run}/stream"),
	"POST /v1/runs/{id}/cancel":          calls("/v1/runs/{queued}/cancel", "/v1/runs/{parked}/cancel", "/v1/runs/{run}/cancel"),
	"POST /v1/runs/{id}/steer":           with("/v1/runs/{running}/steer", `{"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`).and("/v1/runs/{run}/steer", `{"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`),
	"DELETE /v1/runs/{id}":               calls("/v1/runs/{queued}", "/v1/runs/{child}", "/v1/runs/{run}", "/v1/runs/{resume}", "/v1/runs/{apprun}"),
	"GET /v1/sessions":                   calls("/v1/sessions", "/v1/sessions?namespace={ns}", "/v1/sessions?q=vses").scoped("/v1/sessions?q=vses_queued", ""),
	"GET /v1/sessions/{id}":              calls("/v1/sessions/{session}", "/v1/sessions/{appsession}?namespace={ns}").scoped("/v1/sessions/{queuedsession}", ""),
	"GET /v1/sessions/{id}/turns":        calls("/v1/sessions/{session}/turns", "/v1/sessions/{appsession}/turns?namespace={ns}").scoped("/v1/sessions/{queuedsession}/turns", ""),
	"GET /v1/sessions/{id}/turns/{turn}": calls("/v1/sessions/{session}/turns/{turn}").scoped("/v1/sessions/{queuedsession}/turns/{queued}", ""),
	"GET /v1/sessions/{id}/family":       calls("/v1/sessions/{session}/family").scoped("/v1/sessions/{queuedsession}/family", ""),
	"GET /v1/sessions/{id}/issues":       calls("/v1/sessions/{session}/issues", "/v1/sessions/{session}/issues?turn={turn}").scoped("/v1/sessions/{queuedsession}/issues", ""),
	"GET /v1/sessions/{id}/public_id":    calls("/v1/sessions/{session}/public_id").scoped("/v1/sessions/{queuedsession}/public_id", ""),
	"GET /v1/sessions/{id}/timeline":     calls("/v1/sessions/{session}/timeline").scoped("/v1/sessions/{queuedsession}/timeline", ""),
	"GET /v1/sessions/{id}/entries":      calls("/v1/sessions/{session}/entries").scoped("/v1/sessions/{queuedsession}/entries", ""),
	"GET /v1/sessions/{id}/conversation": calls("/v1/sessions/{session}/conversation").scoped("/v1/sessions/{queuedsession}/conversation", ""),
	"GET /v1/sessions/{id}/export":       calls("/v1/sessions/{session}/export").scoped("/v1/sessions/{queuedsession}/export", ""),
	"GET /v1/sessions/{id}/stream":       calls("/v1/sessions/{session}/stream"),
	"DELETE /v1/sessions/{id}":           calls("/v1/sessions/{queuedsession}", "/v1/sessions/{session}", "/v1/sessions/{appsession}?namespace={ns}"),
	"GET /v1/public/{id}":                calls("/v1/public/{public}"),
	"GET /v1/traces":                     calls("/v1/traces"),
	"GET /v1/traces/{id}":                calls("/v1/traces/{trace}"),
	"GET /v1/stats":                      calls("/v1/stats?by=agent&"+window, "/v1/stats?by=tool&"+window),
	"GET /v1/diff":                       calls("/v1/diff?a={run}&b={apprun}"),
	"POST /otlp/v1/logs":                 with("/otlp/v1/logs", fmt.Sprintf(otlpLogBody, "{run}", "{session}")).and("/otlp/v1/logs", fmt.Sprintf(otlpLogBody, "", "{session}")),
	"POST /otlp/v1/traces":               with("/otlp/v1/traces", fmt.Sprintf(otlpSpanBody, "{trace}", "{run}")).and("/otlp/v1/traces", fmt.Sprintf(otlpSpanBody, "{trace}", "")),
	"POST /v1/agents/{name}/labels/{label}": with("/v1/agents/{agent}/labels/prod", `{"version":"{vb}","expected":"{va}"}`).
		and("/v1/agents/{agent}/labels/new", `{"version":"{vb}"}`),
	"GET /v1/agents/{name}/versions/{a}/diff/{b}":  calls("/v1/agents/{agent}/versions/{va}/diff/{vb}"),
	"GET /v1/sessions/{id}/turns/{turn}/steps":     calls("/v1/sessions/{session}/turns/{turn}/steps?include=spans"),
	"GET /v1/sessions/{id}/turns/{turn}/steps/{n}": calls("/v1/sessions/{session}/turns/{turn}/steps/0"),
	// The second session is only in the ledger, its one run queued.
	"POST /v1/runs": with("/v1/runs", `{"agent":"support","input":{"prompt":"what was said?"},"session_id":"{session}"}`).
		scoped("/v1/runs", `{"agent":"{agent}","version":"{va}","input":{"prompt":"x"}}`).
		scoped("/v1/runs", `{"agent":"support","input":{"prompt":"x"},"session_id":"{queuedsession}"}`),
}

func scope(t *testing.T, project, env, ten string) tenant.Scope {
	t.Helper()
	s, err := tenant.NewScope(project, env, ten)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// knownTenantGap is the known limit (CHANGELOG, "Known limits"):
// the trace store is not tenant-scoped, so these routes show a tenant's
// credential another tenant's traces. Each entry says what is seen. The
// suite fails when a route that is not here leaks, and when one that is
// here no longer does: take it out then.
var knownTenantGap = map[string]string{
	"GET /v1/meta":                                 "content.latest is the id, service and start of the newest run of the node; ingest names every reporting service",
	"GET /v1/agents":                               "include=summary lists the agents of every trace, with run counts and the newest run",
	"GET /v1/agents/{name}":                        "the agent's run counts and newest run, whoever ran it",
	"GET /v1/runs":                                 "lists, counts and searches every trace",
	"GET /v1/runs/stream":                          "every run's records, live and replayed",
	"GET /v1/runs/{id}":                            "the trace's row, with prompt and answer previews",
	"GET /v1/runs/{id}/events":                     "the run's events",
	"GET /v1/runs/{id}/transcript":                 "the run's messages",
	"GET /v1/runs/{id}/spans":                      "the run's spans",
	"GET /v1/runs/{id}/steps/{n}":                  "a step: request, calls, results",
	"GET /v1/runs/{id}/steps":                      "the steps: text, calls, results",
	"GET /v1/runs/{id}/issues":                     "the recorded errors",
	"GET /v1/runs/{id}/family":                     "the runs and sessions around the run",
	"GET /v1/runs/{id}/requests":                   "the exact model input",
	"GET /v1/runs/{id}/tools":                      "the tools offered",
	"GET /v1/runs/{id}/logs":                       "the app's log lines",
	"GET /v1/runs/{id}/export":                     "the whole run",
	"GET /v1/runs/{id}/stream":                     "the run's records, live and replayed",
	"GET /v1/sessions":                             "lists every session",
	"GET /v1/sessions/{id}":                        "the session's row",
	"GET /v1/sessions/{id}/turns":                  "the session's turns",
	"GET /v1/sessions/{id}/turns/{turn}":           "a turn",
	"GET /v1/sessions/{id}/turns/{turn}/steps":     "a turn's steps: text, calls, results",
	"GET /v1/sessions/{id}/issues":                 "the recorded errors",
	"GET /v1/sessions/{id}/family":                 "the runs and sessions around the session",
	"GET /v1/sessions/{id}/turns/{turn}/steps/{n}": "a turn's step",
	"GET /v1/sessions/{id}/public_id":              "the session's public id",
	"GET /v1/sessions/{id}/timeline":               "the session's state log",
	"GET /v1/sessions/{id}/entries":                "the session's state log",
	"GET /v1/sessions/{id}/conversation":           "the session's messages",
	"GET /v1/sessions/{id}/export":                 "the whole session",
	"GET /v1/sessions/{id}/stream":                 "the session's records, live and replayed",
	"GET /v1/public/{id}":                          "the session id behind a public id",
	"GET /v1/traces":                               "lists every trace",
	"GET /v1/traces/{id}":                          "the trace's spans",
	"GET /v1/stats":                                "counts, tokens and cost of every trace",
	"GET /v1/diff":                                 "two runs side by side",
	"POST /v1/runs":                                "a turn sent into a session id another holds is given that session's conversation",
	"POST /otlp/v1/logs":                           "a WRITE: a record that names another's run or session is stored as part of it",
	"POST /otlp/v1/traces":                         "a WRITE: a span that names another's run or trace is stored as part of it",
}

// victim is what the full node holds: the ids the cases name.
type victim struct{ ids map[string]string }

func (v victim) fill(s string) string {
	for k, id := range v.ids {
		s = strings.ReplaceAll(s, "{"+k+"}", id)
	}
	return s
}

// escaped is v for a path: a child run's id carries slashes.
func (v victim) escaped() victim {
	e := map[string]string{}
	for k, id := range v.ids {
		e[k] = url.PathEscape(id)
	}
	return victim{e}
}

// credential is one caller: how it signs a request, and which node
// without the victim's data its answers are compared with.
type credential struct {
	name string
	// registry: a tenant of the victim's project sees its agents (the
	// registry is the project's).
	registry bool
	// refused: of a project or environment the node does not serve. No
	// route lets it in, and none tells it from a credential nobody has.
	refused bool
	scope   tenant.Scope
	kind    keys.Kind // of a key; "" for a Console session or none
	console bool
}

const (
	ownerName = "the project's own secret key"
	noneName  = "no credential"
)

func foreigners(t *testing.T) []credential {
	acme := scope(t, tenant.DefaultProject, tenant.DefaultEnv, "ten_acme")
	out := []credential{
		{name: "another tenant's secret key", scope: acme, kind: keys.Secret, registry: true},
		{name: "another tenant's ingest key", scope: acme, kind: keys.Worker, registry: true},
		{name: noneName},
	}
	for _, o := range []struct {
		whose string
		scope tenant.Scope
	}{
		{"another project's ", scope(t, "prj_other", tenant.DefaultEnv, tenant.ProjectTenant)},
		{"another environment's ", scope(t, tenant.DefaultProject, "live", tenant.ProjectTenant)},
	} {
		out = append(out, credential{name: o.whose + "Console session", scope: o.scope, refused: true, console: true})
		for _, k := range []keys.Kind{keys.Secret, keys.Worker, keys.Publishable, keys.Restricted} {
			out = append(out, credential{name: o.whose + string(k) + " key", scope: o.scope, refused: true, kind: k})
		}
	}
	return out
}

// unknown is c with a secret nobody was ever given.
func (c credential) unknown() credential {
	if c.console {
		return credential{name: "a Console session nobody has"}
	}
	return credential{name: "a key nobody has"}
}

// may is whether the credential is let through to the route at all.
func (c credential) may(a authz.Action) bool {
	p := authz.Principal{Kind: authz.Key, KeyKind: c.kind, AllTenants: c.scope.ProjectLevel()}
	switch {
	case c.name == noneName:
		return a == authz.Public
	case c.refused:
		return a == authz.Public
	}
	return authz.Can(p, a).Allow
}

// node is one running kernel with every role, and a second handle on
// its two stores.
type node struct {
	app     *weftbase.App
	ts      *httptest.Server
	control *sqlite.DB
	traces  *sql.DB
	auth    map[string]func(*http.Request) // by credential name
	victim  victim
}

const ownerKey = "wb_sk_test_tenancyowner234567abcdefghijkl"

// agentSpec is a one-agent manifest.
func agentSpec(name, instructions string) registry.AgentSpec {
	body := fmt.Appendf(nil, `{"weft":1,"agents":[{"name":%q,"instructions":%q,"tools":[{"name":"vtool_%s"}]}]}`, name, instructions, name)
	return registry.AgentSpec{Name: name, Manifest: body, ManifestHash: registry.ManifestHash(body)}
}

// newNode starts a node. withRegistry gives it the victim's project's
// agents, withData everything else of the victim's.
func newNode(t *testing.T, withRegistry, withData bool) *node {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	app, err := weftbase.New(weftbase.DataDir(dir), weftbase.BootstrapKey(ownerKey), weftbase.Logger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	n := &node{app: app, ts: httptest.NewServer(app.Handler()), auth: map[string]func(*http.Request){noneName: func(*http.Request) {}}}
	runCtx, stop := context.WithCancel(ctx)
	ran := make(chan error, 1)
	go func() { ran <- app.Run(runCtx) }()
	t.Cleanup(func() {
		n.ts.CloseClientConnections()
		n.ts.Close()
		stop()
		if err := <-ran; err != nil {
			t.Errorf("Run: %v", err)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	if n.control, err = sqlite.Open(ctx, filepath.Join(dir, "control.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.control.Close() })
	if n.traces, err = sql.Open("sqlite", "file:"+filepath.Join(dir, "traces.db")+"?_pragma=busy_timeout(30000)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.traces.Close() })

	stored := func(q string, args ...any) {
		n.inTx(t, func(tx store.Tx) error { _, err := store.Exec(tx, q, args...); return err })
	}
	digest := func(secret string) []byte { sum := sha256.Sum256([]byte(secret)); return sum[:] }
	now, later := time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	session := func(id string) func(*http.Request) {
		return func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: authz.SessionCookie, Value: id})
			r.Header.Set("Weftbase-CSRF", "1")
		}
	}
	bearer := func(key string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
	}
	n.auth[ownerName] = bearer(ownerKey)
	for _, c := range foreigners(t) {
		switch {
		// Nothing makes a credential of a scope the node does not serve
		// (TestScopeNotServed): these are rows some other way put there.
		case c.console:
			id := "session of " + c.scope.String()
			stored(`INSERT INTO console_sessions (id_hash, project_id, env, operator, created_at, expires_at) VALUES (?, ?, ?, 'operator', ?, ?)`,
				digest(id), c.scope.Project(), c.scope.Env(), now, later)
			n.auth[c.name] = session(url.QueryEscape(id))
		case c.refused:
			key := fmt.Sprintf("wb_%s_%s_%s", c.kind, c.scope.Env(), strings.ReplaceAll(c.scope.Project(), "_", ""))
			stored(`INSERT INTO api_keys (id, project_id, env, tenant_id, kind, name, prefix, secret_hash, created_at) VALUES (?, ?, ?, ?, ?, ?, '', ?, ?)`,
				"key_"+key, c.scope.Project(), c.scope.Env(), c.scope.Tenant(), string(c.kind), c.name, digest(key), now)
			n.auth[c.name] = bearer(key)
		case c.kind != "":
			// An ingest key's name says which build it is of.
			_, key, err := app.Keys().Mint(ctx, c.scope, c.kind, "build:sha256:foreign", events.System)
			if err != nil {
				t.Fatal(err)
			}
			n.auth[c.name] = bearer(key)
		}
	}
	n.auth[credential{}.unknown().name] = bearer("wb_sk_test_nobodyhasthisone")
	n.auth[credential{console: true}.unknown().name] = session("nobody has this one")
	if withRegistry {
		n.registerVictim(t)
	}
	if withData {
		n.seed(t)
	}
	return n
}

func (n *node) signIn(t *testing.T, s tenant.Scope) {
	t.Helper()
	link, err := n.app.Sessions().CreateLink(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := n.app.Sessions().Exchange(context.Background(), link, "operator"); err != nil {
		t.Fatal(err)
	}
}

func (n *node) register(t *testing.T, s tenant.Scope, digest string, a ...registry.AgentSpec) []registry.Version {
	t.Helper()
	vs, err := n.app.Registry().RegisterIn(context.Background(), s, digest, wire.BuildBinary, a)
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

// registerVictim is the default project's agents: two versions of
// victim_agent, the first labelled prod, and support.
func (n *node) registerVictim(t *testing.T) {
	t.Helper()
	first := agentSpec("victim_agent", "VICTIM instructions")
	n.victim.ids = map[string]string{"agent": "victim_agent", "manifest": first.ManifestHash}
	if err := n.app.Traces().(obsdb.ManifestStore).PutManifest(context.Background(), obsdb.StoredManifest{Hash: first.ManifestHash,
		Body: first.Manifest, Source: obsdb.ManifestSourceFile}); err != nil {
		t.Fatal(err)
	}
	n.victim.ids["va"] = n.register(t, tenant.Default(), "sha256:v1", first, agentSpec("support", "VICTIM support"))[0].ID
	n.victim.ids["vb"] = n.register(t, tenant.Default(), "sha256:v2", agentSpec("victim_agent", "VICTIM instructions, changed"))[0].ID
	if _, err := n.app.Registry().PromoteIn(context.Background(), tenant.Default(), registry.PromoteRequest{Agent: "victim_agent",
		Label: "prod", Version: n.victim.ids["va"], Actor: events.System}); err != nil {
		t.Fatal(err)
	}
}

func (n *node) inTx(t *testing.T, fn func(store.Tx) error) {
	t.Helper()
	if err := n.control.InTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

// seed writes the victim's data: runs of the ledger in every state, one
// of them (run, with a subagent child) traced as a session's turn, a
// session its app keeps itself in a namespace, and a Console session.
func (n *node) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s, ids, l := scope(t, tenant.DefaultProject, tenant.DefaultEnv, "ten_victim"), n.victim.ids, n.app.Ledger()
	admit := func(session string) string {
		run, err := l.Admit(ctx, s, events.System, sessions.AdmitRequest{Agent: "victim_agent", SessionID: session, Input: wire.Input{Prompt: "VICTIM prompt"}})
		if err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	start := func(id string) string {
		n.inTx(t, func(tx store.Tx) error {
			if _, _, err := l.Prepare(tx, s, fmt.Appendf(nil, `{"run_id":%q}`, id), "cmd_"+id, "w"); err != nil {
				return err
			}
			return l.Started(tx, s, id)
		})
		return id
	}
	finish := func(id string, ack wire.Ack) {
		n.inTx(t, func(tx store.Tx) error { return l.Finished(tx, s, id, ack) })
	}
	park := func() (run string, a sessions.Approval) {
		run = start(admit(""))
		finish(run, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{"messages":[]}`),
			Pending: []wire.PendingCall{{CallID: "c1", Tool: "vtool", Args: json.RawMessage(`{"secret":"VICTIM args"}`)}}})
		page, err := l.Approvals(ctx, s, sessions.ApprovalQuery{RunID: run})
		if err != nil || len(page.Approvals) != 1 {
			t.Fatalf("approvals of %s: %+v %v", run, page, err)
		}
		return run, page.Approvals[0]
	}
	ids["session"], ids["queuedsession"], ids["appsession"], ids["ns"], ids["public"] = "vses_ledger", "vses_queued", "vses_app", "vspace", "vpub"
	ids["queued"] = admit(ids["queuedsession"])
	ids["running"] = start(admit(""))
	var pending, decided sessions.Approval
	ids["parked"], pending = park()
	ids["approval"], ids["args"] = pending.ID, pending.ArgsSHA256
	ids["head"], decided = park()
	decided, err := l.Decide(ctx, s, events.System, decided.ID, "approve", "", "", decided.ArgsSHA256)
	if err != nil {
		t.Fatal(err)
	}
	ids["resume"] = start(decided.ResumedBy)
	finish(ids["resume"], wire.Ack{Status: wire.StatusSucceeded})
	ids["run"], ids["apprun"] = start(admit(ids["session"])), "vrun_app"

	n.trace(t, ids["run"], map[string]string{"weft.session.id": ids["session"], "weft.turn": "1", "weft.session.public_id": ids["public"]})
	n.trace(t, ids["apprun"], map[string]string{"weft.session.id": ids["appsession"], "weft.turn": "1", "weft.session.namespace": ids["ns"]})
	n.trace(t, ids["head"], nil)
	n.trace(t, ids["resume"], nil)
	n.record(t, ids["resume"], map[string]any{"weft.resumed_from": ids["head"]})
	finish(ids["run"], wire.Ack{Status: wire.StatusSucceeded})
	n.signIn(t, tenant.Default())

	turns, err := n.app.Traces().Turns(ctx, obsdb.TurnQuery{Session: obsdb.SessionKey{ID: ids["session"]}, Limit: 1})
	if err != nil || len(turns.Turns) != 1 {
		t.Fatalf("the victim's session: %+v %v", turns, err)
	}
	ids["turn"], ids["trace"] = turns.Turns[0].Key, turns.Turns[0].Runs[0].TraceID
	children, err := n.app.Traces().Runs(ctx, obsdb.RunQuery{ParentRunID: ids["run"], Limit: 1})
	if err != nil || len(children.Runs) != 1 {
		t.Fatalf("the victim's child run: %+v %v", children, err)
	}
	ids["child"] = children.Runs[0].ID
}

// trace runs a scripted agent as run id and stores its telemetry. The
// OTLP receiver it reports to is not the node's own, whose counts of
// batches received every caller may read.
func (n *node) trace(t *testing.T, id string, meta map[string]string) {
	t.Helper()
	ctx := context.Background()
	hub, health, all := n.app.Traces().(interface{ Hub() obsdb.Hub }).Hub(), new(ingest.Health), func(*http.Request) bool { return true }
	mux := http.NewServeMux()
	mux.Handle("/otlp/v1/traces", ingest.Traces(n.app.Traces(), hub, health, all))
	mux.Handle("/otlp/v1/logs", ingest.Logs(n.app.Traces(), hub, health, all))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	p, err := exporter.Start(ctx, exporter.Remote(ts.URL, "k"), otel.NoGlobal(), otel.NoEnv())
	if err != nil {
		t.Fatal(err)
	}
	prov := []core.Option{core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider())}
	child := core.New(wefttest.Script(wefttest.Say("VICTIM child answer")), append(prov, core.Name("victim_child"))...)
	agent := core.New(wefttest.Script(wefttest.ToolCalls(wefttest.Call{ID: "c1", Name: "vtool", Args: `{"prompt":"VICTIM args"}`}), wefttest.Say("VICTIM answer")),
		append(prov, core.Name("victim_agent"), core.Subagent("vtool", "Ask.", child, core.NoApproval()))...)
	if _, err := agent.Generate(ctx, core.RunID(id), core.Prompt("VICTIM prompt"), core.Metadata(meta)); err != nil {
		t.Fatal(err)
	}
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// record writes one more event of run id into the trace store, which
// also publishes it to the live streams.
func (n *node) record(t *testing.T, id string, attrs map[string]any) {
	t.Helper()
	a := map[string]any{"weft.record": "event", "weft.run.id": id, "weft.event.type": "step_start", "weft.event.pos": int64(800), "gen_ai.agent.name": "victim_agent"}
	maps.Copy(a, attrs)
	if err := n.app.Traces().Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{{Time: time.Now(), EventName: "weft.event", Severity: 9,
		Body: `{"type":"step_start"}`, Service: "victim", Attrs: a, Resource: map[string]any{"service.name": "victim"}}}}); err != nil {
		t.Fatal(err)
	}
}

// answer is what a caller got: the status and the body (a stream's
// frames), with what differs between any two nodes taken out.
type answer struct {
	status int
	body   string
}

var (
	ulids = regexp.MustCompile(`\b[a-z]+_[0-9A-HJKMNP-TV-Z]{26}\b`)
	noise = []struct {
		re *regexp.Regexp
		to string
	}{
		{regexp.MustCompile(`\d{4}-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)`), "TIME"},
		{regexp.MustCompile(`"(seq|size|pid)":\d+`), `"$1":0`},
		{regexp.MustCompile(`(?m)^id: \d+$`), "id: 0"},
		{regexp.MustCompile(`"path":"[^"]*"`), `"path":""`},
		{regexp.MustCompile(`127\.0\.0\.1:\d+`), "HOST"},
		{regexp.MustCompile(`signin=[\w-]+|"token":"[\w-]+"`), "TOKEN"},
		{regexp.MustCompile(`"prefix":"\w+"`), `"prefix":""`},
		{regexp.MustCompile(`(ses|lnk)_[0-9a-f]{16}`), "${1}_X"},
	}
)

// plain drops the times, places and fresh ids of a body. The victim's
// own ids stay.
func (v victim) plain(body string) string {
	keep := map[string]bool{}
	for _, id := range v.ids {
		keep[id] = true
	}
	body = ulids.ReplaceAllStringFunc(body, func(id string) string {
		if keep[id] {
			return id
		}
		return id[:strings.LastIndex(id, "_")] + "_X"
	})
	for _, n := range noise {
		body = n.re.ReplaceAllString(body, n.to)
	}
	return body
}

// ask sends one call as c. On a stream it reads the replay; on the node
// that holds the victim's data the victim then goes on working (a run's
// record, an event of the outbox), and the caller's own scope writes an
// event last.
func (n *node) ask(t *testing.T, c credential, method string, cl call, v victim) answer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, n.ts.URL+v.escaped().fill(cl.path), strings.NewReader(v.fill(cl.body)))
	if err != nil {
		t.Fatal(err)
	}
	if cl.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Last-Event-ID", "0") // a stream replays what is stored; nothing else reads it
	n.auth[c.name](req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return answer{resp.StatusCode, v.plain(string(b))}
	}
	holds := n.victim.ids["run"] != ""
	if holds {
		n.record(t, n.victim.ids["run"], map[string]any{"weft.session.id": n.victim.ids["session"], "weft.event.pos": time.Now().UnixNano()})
		n.emit(t, scope(t, tenant.DefaultProject, tenant.DefaultEnv, "ten_victim"), v, "VICTIM event")
	}
	const last = "the caller's own last event"
	n.emit(t, c.scope, v, last)
	lines := make(chan string)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	// The outbox stream ends at the caller's own event. A trace stream
	// has no such mark: with the victim's data there it is given long
	// enough for a frame to come, and read until it is quiet.
	const quiet = 200 * time.Millisecond
	outbox := strings.HasPrefix(cl.path, "/v1/events")
	first := quiet
	if holds || outbox {
		first = 5 * time.Second
	}
	wait := time.NewTimer(first)
	defer wait.Stop()
	var got []string
	for {
		select {
		case l, open := <-lines:
			if !open {
				t.Fatalf("%s as %s: the stream ended", cl.path, c.name)
			}
			got = append(got, l)
			if outbox && strings.Contains(l, last) {
				return answer{resp.StatusCode, v.plain(strings.Join(got, "\n"))}
			}
			if !outbox && strings.HasPrefix(l, "event:") {
				wait.Reset(quiet)
			}
		case <-wait.C:
			if outbox {
				t.Fatalf("%s as %s: the caller's own event never came", cl.path, c.name)
			}
			return answer{resp.StatusCode, v.plain(strings.Join(got, "\n"))}
		}
	}
}

// emit writes an event about the victim's run in s's own outbox.
func (n *node) emit(t *testing.T, s tenant.Scope, v victim, note string) {
	t.Helper()
	n.inTx(t, func(tx store.Tx) error {
		_, err := n.app.Events().Emit(tx, s, events.Event{Type: events.RunFinished, ResourceKind: "run", ResourceID: v.ids["run"]}, map[string]string{"note": note})
		return err
	})
}

// rows is everything stored that is the victim's or its project's, a
// line per row: the control store by its scope columns, the trace store
// by the victim's ids. Every API key of the node is in it, whoever's.
func (n *node) rows(t *testing.T) []string {
	t.Helper()
	var out []string
	read := func(db *sql.DB, table, where string, keep func(string) bool, args ...any) {
		rows, err := db.Query("SELECT * FROM "+table+" "+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(sql.RawBytes)
			}
			if err := rows.Scan(vals...); err != nil {
				t.Fatal(err)
			}
			var line strings.Builder
			line.WriteString(table)
			for i, v := range vals {
				fmt.Fprintf(&line, " %s=%q", cols[i], *v.(*sql.RawBytes))
			}
			if keep(line.String()) {
				out = append(out, strings.ToValidUTF8(line.String(), "?"))
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	every := func(string) bool { return true }
	byTenant := tables(t, n.control.SQL(), "tenant_id")
	for _, table := range tables(t, n.control.SQL(), "project_id") {
		where := "WHERE project_id = ? AND env = ?"
		switch {
		case table == "api_keys":
			read(n.control.SQL(), table, "", every)
			continue
		case slices.Contains(byTenant, table):
			where += " AND tenant_id IN ('ten_victim', 'ten_project')"
		}
		read(n.control.SQL(), table, where, every, tenant.DefaultProject, tenant.DefaultEnv)
	}
	victims := func(line string) bool {
		for _, k := range []string{"run", "apprun", "head", "resume", "session", "appsession", "trace"} {
			if strings.Contains(line, n.victim.ids[k]) {
				return true
			}
		}
		return false
	}
	for _, table := range tables(t, n.traces, "run_id", "session_id", "trace_id") {
		read(n.traces, table, "", victims)
	}
	slices.Sort(out)
	return out
}

// tables names db's tables that have one of the columns.
func tables(t *testing.T, db *sql.DB, columns ...string) []string {
	t.Helper()
	var out []string
	rows, err := db.Query(`SELECT DISTINCT m.name, c.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var table, col string
		if err := rows.Scan(&table, &col); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(columns, col) && !slices.Contains(out, table) {
			out = append(out, table)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no table has a column of %v", columns)
	}
	return out
}

// changed says how two reads of the victim's rows differ ("": not).
func changed(before, after []string) string {
	for _, l := range before {
		if !slices.Contains(after, l) {
			return "gone or changed: " + clip(l)
		}
	}
	for _, l := range after {
		if !slices.Contains(before, l) {
			return "added: " + clip(l)
		}
	}
	return ""
}

// apart is two texts from a little before where they part.
func apart(a, b string) (string, string) {
	i := 0
	for i < min(len(a), len(b)) && a[i] == b[i] {
		i++
	}
	i = max(i-80, 0)
	return clip(a[i:]), clip(b[i:])
}

func clip(s string) string {
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

// nodes are the three a case runs on: with all of the victim's data,
// with its project's agents only, and with nothing of it.
type nodes struct{ full, agents, bare *node }

func newNodes(t *testing.T) nodes {
	return nodes{newNode(t, true, true), newNode(t, true, false), newNode(t, false, false)}
}

// leaks sends a case as c to the full node and to the one without what
// c may not know, and says for each call what differs.
func (ns nodes) leaks(t *testing.T, c credential, method string, tc tenancyCase) []string {
	t.Helper()
	without := ns.bare
	if c.registry {
		without = ns.agents
	}
	v := victim{maps.Clone(ns.full.victim.ids)}
	out := make([]string, len(tc.calls))
	written := 0
	for i, cl := range tc.calls {
		written++
		v.ids["n"] = strconv.Itoa(10000000 + written) // a row of its own for every write
		var before []string
		if method != http.MethodGet {
			before = ns.full.rows(t)
		}
		full := ns.full.ask(t, c, method, cl, v)
		if method != http.MethodGet {
			if d := changed(before, ns.full.rows(t)); d != "" {
				out[i] = "\n      the victim's rows " + d
			}
		}
		// The third node hears the call too: what a node counts stays
		// the same on all of them.
		for _, n := range []*node{ns.agents, ns.bare} {
			w := v
			if n.victim.ids != nil {
				w = victim{ids: maps.Clone(v.ids)}
				maps.Copy(w.ids, n.victim.ids)
			}
			got := n.ask(t, c, method, cl, w)
			if got = sameAgents(got, w, v); n == without && full != got {
				a, b := apart(full.body, got.body)
				out[i] = fmt.Sprintf("%s\n      with the victim's data: %d %s\n      without: %d %s", v.fill(cl.path), full.status, a, got.status, b) + out[i]
			}
		}
	}
	return out
}

// sameAgents writes the ids of node w's agent versions in a as v's.
func sameAgents(a answer, w, v victim) answer {
	for _, k := range []string{"va", "vb"} {
		if w.ids[k] != "" {
			a.body = strings.ReplaceAll(a.body, w.ids[k], v.ids[k])
		}
	}
	return a
}

// TestTenancyEveryRoute is the suite (see the top of the file).
func TestTenancyEveryRoute(t *testing.T) {
	shared := newNodes(t)
	table := map[string]authz.Action{}
	for _, r := range shared.full.app.Routes() {
		key := r.Method + " " + r.Pattern
		table[key] = r.Action
		if _, ok := tenancyCases[key]; !ok {
			t.Errorf("%s has no cross-tenant case: add one to tenancyCases (api/http/tenancy_test.go) that names the victim's data on it, "+
				"or nodeOnly with the reason why the route holds nothing of any tenant", key)
		}
	}
	for _, key := range slices.Concat(slices.Collect(maps.Keys(tenancyCases)), slices.Collect(maps.Keys(knownTenantGap))) {
		if _, ok := table[key]; !ok {
			t.Errorf("%s is in the cross-tenant suite and not in the route table: take it out", key)
		}
	}
	who := foreigners(t)
	for _, key := range slices.Sorted(maps.Keys(tenancyCases)) {
		tc, action := tenancyCases[key], table[key]
		method, _, _ := strings.Cut(key, " ")
		t.Run(key, func(t *testing.T) {
			ns := shared
			if method != http.MethodGet || key == "GET /metrics" {
				ns = newNodes(t) // a write, or a count of requests, starts afresh
			}
			spoiled := false // a write got through: the next caller starts on fresh rows
			for _, c := range who {
				if c.refused && action != authz.Public {
					for _, cl := range tc.calls {
						got, want := ns.full.ask(t, c, method, cl, ns.full.victim), ns.full.ask(t, c.unknown(), method, cl, ns.full.victim)
						if got.status != http.StatusUnauthorized || got != want {
							t.Errorf("%s: %s is let in, or told from %s:\n    %d %s\n    %d %s", key, c.name, c.unknown().name,
								got.status, clip(got.body), want.status, clip(want.body))
						}
					}
				}
				if spoiled {
					ns = newNodes(t)
				}
				why, listed := knownTenantGap[key]
				listed = listed && c.may(action)
				var gaps, scoped []string
				for i, d := range ns.leaks(t, c, method, tc) {
					if tc.calls[i].scoped {
						scoped = append(scoped, d)
					} else {
						gaps = append(gaps, d)
					}
				}
				if s := strings.TrimSpace(strings.Join(scoped, "\n    ")); s != "" {
					t.Errorf("%s: %s sees or changes what the control store holds of the victim's:\n    %s", key, c.name, s)
				}
				got := strings.TrimSpace(strings.Join(gaps, "\n    "))
				spoiled = got != "" && method != http.MethodGet
				switch {
				case got != "" && !listed:
					t.Errorf("%s: %s sees or changes the victim's data:\n    %s", key, c.name, got)
				case got == "" && listed:
					t.Errorf("%s: %s no longer sees the victim's data (%s): take the route out of the list", key, c.name, why)
				}
			}
			if spoiled {
				ns = newNodes(t)
			}
			for i, d := range ns.leaks(t, credential{name: ownerName, scope: tenant.Default(), kind: keys.Secret}, method, tc) {
				switch {
				case d == "" && tc.nodeOnly == "":
					t.Errorf("%s: call %d (%s) finds nothing of the victim's even with the project's own key: the case proves nothing", key, i, tc.calls[i].path)
				case d != "" && tc.nodeOnly != "" && method == http.MethodGet:
					t.Errorf("%s holds a tenant's data after all (not only: %s):\n    %s", key, tc.nodeOnly, d)
				}
			}
		})
	}
}

// TestTenancyKeysOfDefaultScopeOnly: nothing the product offers makes a
// key of a tenant, or of another project or environment. The routes are
// tried above (rows holds every API key of the node); this reads the
// source: every call of keys.Service's Mint and Import outside the tests
// names tenant.Default().
func TestTenancyKeysOfDefaultScopeOnly(t *testing.T) {
	root := filepath.Join("..", "..")
	found := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(src), "INTO api_keys") && filepath.ToSlash(path) != "../../tenant/keys/keys.go" {
			t.Errorf("%s writes api_keys itself: only tenant/keys does", path)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || len(c.Args) < 2 {
				return true
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Mint" && sel.Sel.Name != "Import") {
				return true
			}
			found++
			a := c.Args[1]
			if got := string(src[fset.Position(a.Pos()).Offset:fset.Position(a.End()).Offset]); got != "tenant.Default()" {
				t.Errorf("%s makes a key under %s: a tenant's key, or one of another project or environment, reads every trace of the node "+
					"(knownTenantGap) until the trace store is scoped", fset.Position(c.Pos()), got)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found < 2 {
		t.Errorf("found %d calls of Mint and Import, want the bootstrap key's and the builds': the check looks for the wrong thing", found)
	}
}
