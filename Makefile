GO ?= go

# go test -run on one package, failing when the pattern matches no test:
# $(MUST_RUN) PATTERN PACKAGE [go test flags].
MUST_RUN := GO="$(GO)" ./scripts/must-run.sh

# weftbase is two Go modules in one repository (docs/architecture.md):
#   github.com/weftbase/weftbase         the server (repository root)
#   github.com/weftbase/weftbase/client  the client SDK (client/), own go.mod,
#                                        imports weft, the standard library
#                                        and OpenTelemetry only
# The committed go.work joins the two (weft comes from the module proxy
# at the version both go.mod files require). Every target runs from
# this directory; the client module's targets run inside client/.
MODULES := . client

.PHONY: build vet test test-api test-obsdb test-rest fmt lint licenses licenses-check tidy offline stress vacuum check layering client-deps vocab \
	mcp-check console-build console-check console-fixtures api-gen api-check tenancy demo gowork-off clickhouse

build:
	$(GO) build ./...
	cd client && $(GO) build ./...

vet:
	$(GO) vet ./...
	cd client && $(GO) vet ./...

# The per-package timeout `make test` passes (the one CI passes).
TEST_TIMEOUT ?= 20m

test:
	$(GO) test -race -timeout $(TEST_TIMEOUT) ./...
	cd client && $(GO) test -race -timeout $(TEST_TIMEOUT) ./...

# The same tests in three parts, which CI runs on a machine each: together
# they are every package of both modules.
test-api:
	$(GO) test -race -timeout $(TEST_TIMEOUT) ./api/http/v1

test-obsdb:
	$(GO) test -race -timeout $(TEST_TIMEOUT) ./obsdb/...

test-rest:
	$(GO) test -race -timeout $(TEST_TIMEOUT) $$($(GO) list ./... | grep -vE '/api/http/v1$$|/obsdb(/|$$)')
	cd client && $(GO) test -race -timeout $(TEST_TIMEOUT) ./...

# The gate every commit passes: build, vet and race tests in both
# modules, the layering check, the client module's dependency
# allow-list and the vocabulary audit.
check: build vet test layering client-deps vocab

# The build a release makes, without the workspace (GOWORK=off): the
# server against the tagged client it requires. The client module must
# also be tidy on its own.
gowork-off:
	@set -e; \
	GOWORK=off $(GO) build ./...; \
	GOWORK=off $(GO) vet ./...; \
	cd client && GOWORK=off $(GO) build ./... && GOWORK=off $(GO) mod tidy -diff

# The DSN-gated suites against a ClickHouse server
# (WEFT_CLICKHOUSE_DSN, e.g. clickhouse://default:weft@127.0.0.1:9000/default):
# every package with a ClickHouse half. A gated test that skips for want
# of the DSN fails the target. The verbose log is kept in
# CLICKHOUSE_LOG.
CLICKHOUSE_PKGS ?= ./obsdb/... ./api/http/v1/ ./observe/ingest/
CLICKHOUSE_LOG ?= $${TMPDIR:-/tmp}/weftbase-clickhouse.log
clickhouse:
	@test -n "$$WEFT_CLICKHOUSE_DSN" || { echo "clickhouse: set WEFT_CLICKHOUSE_DSN"; exit 1; }
	@log=$(CLICKHOUSE_LOG); \
	$(GO) test -race -count=1 -timeout 30m -v $(CLICKHOUSE_PKGS) > $$log 2>&1; status=$$?; \
	grep -E '^(ok|FAIL|--- FAIL|--- SKIP|panic)' $$log; \
	test $$status -eq 0 || { echo "clickhouse: tests failed (log: $$log)" >&2; exit 1; }; \
	if grep -n 'WEFT_CLICKHOUSE_DSN not set' $$log; then \
	  echo "clickhouse: gated tests skipped although WEFT_CLICKHOUSE_DSN is set (log: $$log)" >&2; exit 1; fi

fmt:
	$(GO) fmt ./...
	cd client && $(GO) fmt ./...

# Needs: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
# (the version weft's CI pins).
lint: licenses-check
	PATH="$$PATH:$$(go env GOPATH)/bin" golangci-lint run ./...
	cd client && PATH="$$PATH:$$(go env GOPATH)/bin" golangci-lint run ./...

# cmd/weftbase/licenses.txt: the licences of the Go modules linked into
# the weftbase command, from the module cache. Run it when a dependency
# changes. (The Console's list is console-build's.)
licenses:
	$(GO) run ./scripts/licenses

licenses-check:
	$(GO) run ./scripts/licenses -check

# go mod tidy reads no go.work. Both modules require weft at its
# published version and the server requires the client at its tag
# (client/vX.Y.Z, tagged first in a release), so each is a plain tidy.
tidy:
	(cd client && GOWORK=off $(GO) mod tidy)
	GOWORK=off $(GO) mod tidy

# The demo: a node on :7331, scripted agents as builds of their own and
# a steady trickle of runs (examples/demo; no model provider, no key).
# Beside it, `cd console/app && bun run dev` serves the Console on :3000.
demo:
	$(GO) run ./examples/demo $(DEMO_ARGS)

# The offline gate: every suite stays green under
# WEFT_MODEL_REQUESTS=deny.
offline:
	WEFT_MODEL_REQUESTS=deny $(GO) test ./...
	cd client && WEFT_MODEL_REQUESTS=deny $(GO) test ./...

# The loaded stress (the pre-push gate for anything concurrent):
# GOMAXPROCS=2 and -cpu 1,2 beside two busy loops approximate CI's slow,
# shared runner. STRESS_PKGS and STRESS_COUNT are overridable.
STRESS_PKGS ?= ./obsdb/sqlite ./events/... ./queue/... ./worker/...
STRESS_COUNT ?= 10
stress:
	@sh -c '(while :; do :; done) & h1=$$!; (while :; do :; done) & h2=$$!; \
	  trap "kill $$h1 $$h2 2>/dev/null" EXIT INT TERM; \
	  GOMAXPROCS=2 $(GO) test -race -count=$(STRESS_COUNT) -cpu 1,2 -timeout 60m $(STRESS_PKGS)'

# The trace database, swept (with WEFT_RETAIN set, e.g. 720h) and
# vacuumed: $$WEFTBASE_DB, else ./.weftbase/traces.db.
vacuum:
	$(GO) run ./cmd/weftbase vacuum --db "sqlite://$${WEFTBASE_DB:-.weftbase/traces.db}"

# The layering check (docs/architecture.md): no import goes
# up a layer or across the domain DAG, tenant.NewScope is called only
# from authz and tenant, and the client module imports nothing of the
# server. scripts/layering has its own seeded-violation test.
layering:
	$(GO) run ./scripts/layering

# The client module's dependency allow-list: weft, the standard
# library, OpenTelemetry and their transitive dependencies; nothing of
# the server module.
client-deps:
	$(GO) run ./scripts/layering -client-only

# The Go vocabulary audit: the retired product words (the vocab lines
# of scripts/layering/layers.txt) appear nowhere in
# Go code, comments or stored values.
vocab:
	$(GO) run ./scripts/layering -vocab-only

# The MCP check: `weftbase mcp` answers "why did run X fail" over stdio
# against a real `weftbase dev` on a free loopback port, seeded with the
# record-contract fixtures over /otlp/v1. No model calls; listens on a
# port, so not part of `make test` (tag livecheck).
mcp-check:
	WEFT_MODEL_REQUESTS=deny $(MUST_RUN) '^TestMCPLiveCheck$$' ./api/mcp/ -tags livecheck -count=1

# ── Console ──────────────────────────────────────────────────────────
# The Bun project lives in console/app; its build is committed to
# console/dist and embedded by package console, so `go install` needs
# no Bun. Contributors run these when the Console changes.
CONSOLE_APP := console/app

console-build:
	@test -f $(CONSOLE_APP)/package.json || { echo "console/app is not on this branch yet"; exit 1; }
	cd $(CONSOLE_APP) && bun install --frozen-lockfile && bun run build

# The Console gate: the app's typecheck, lint, tests, vocabulary audit,
# formatting and size budget (800 KiB gzipped), on a fresh build that
# must equal the committed dist, and test fixtures that are what /v1
# answers now.
console-check: console-build
	cd $(CONSOLE_APP) && bun run typecheck
	cd $(CONSOLE_APP) && bun run lint
	cd $(CONSOLE_APP) && bun run test
	cd $(CONSOLE_APP) && bun run vocab
	cd $(CONSOLE_APP) && bun run check
	cd $(CONSOLE_APP) && bun run budget
	$(GO) run ./examples/demo fixtures -check
	git diff --exit-code -- console/dist || { echo "console/dist is stale: run 'make console-build' and commit"; exit 1; }
	test -z "$$(git status --porcelain -- console/dist)" || { git status --short -- console/dist; echo "console/dist has files the commit does not"; exit 1; }

# The Console tests' fixtures, taken again (some three minutes): the
# demo's scenes on a node of their own, and copies of the server's
# goldens. examples/demo/fixtures.go has the table of files.
console-fixtures:
	$(GO) run ./examples/demo fixtures

# ── The /v1 contract ─────────────────────────────────────────────────
# api/openapi/v1.yaml is the contract (spec-first). Code generation
# from it (the oapi-codegen strict server interface, a generated
# client/rest, the Console's types) lands in a later step: until then
# api-gen generates nothing, and api-check runs the spec/route
# consistency test (every route of the table is an operation of the
# spec with the same authz action, and every operation a route).
api-gen:
	@echo "api-gen: no code is generated from api/openapi/v1.yaml yet (client/rest and the handlers are hand-written); see api-check"

api-check:
	$(MUST_RUN) '^TestRoute' ./api/http/ -count=1
	$(MUST_RUN) '^TestOpenAPI' ./api/http/ -count=1

# The cross-tenant tests: what one tenant, project or env wrote, a key or
# scope of another neither reads, acts on nor receives as an event. Each
# line must run at least one test, so a rename fails the target. The
# client module holds no tenant's data and has no such test.
tenancy:
	$(MUST_RUN) Tenan . -race
	$(MUST_RUN) Tenan ./sessions -race
	$(MUST_RUN) '^TestAdmitRunFinish$$' ./sessions -race
	$(MUST_RUN) '^TestConformance$$/^CrossTenant$$' ./store/sqlite -race
	$(MUST_RUN) '^TestWithin$$' ./tenant -race
	$(MUST_RUN) '^TestRevokeOtherEnvIsNotFound$$' ./tenant/keys -race
	$(MUST_RUN) '^TestRegisterVersionsAndLabels$$' ./registry -race
	$(MUST_RUN) '^TestHubReplayThenLive$$' ./events -race
	$(MUST_RUN) '^TestEventsStreamReplay$$' ./api/http -race
	$(MUST_RUN) '^TestTenancyEveryRoute$$' ./api/http -race
	$(MUST_RUN) '^TestTenancyKeysOfDefaultScopeOnly$$' ./api/http
	$(MUST_RUN) '^TestScopeNotServed$$' ./authz -race
	$(MUST_RUN) '^TestTenancyMCPTools$$' ./api/mcp -race
