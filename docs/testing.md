# Testing Weftbase

The tests and gates of this repository: what each one proves, its
command, when it runs and what to do when it fails. The sources are the
`Makefile`, `.github/workflows/ci.yml` and `scripts/`. When this page
and one of them disagree, the source is right: fix this page in the same
change.

weft has its own page for the framework's tests (`docs/testing.md` in
[weft](https://github.com/weftbase/weft)).

Run every command from the repository root. The committed `go.work`
joins the server module and the client module; weft comes from the
module proxy at the version both `go.mod` files require. No test calls a
model provider, and no key is needed.

## At a glance

"CI" is the job of `ci.yml` that runs the command on every pull request
and every push to `main`.

| Gate | Command | CI | Time |
|---|---|---|---|
| Build, vet, race tests, layering, client dependencies, vocabulary | `make check` | the parts, in `test` and `layering` | 6 min |
| Race tests of both modules | `make test` | `test` (Go 1.26.x and stable), in three parts: `make test-api`, `test-obsdb`, `test-rest` | most of `make check` |
| Cross-tenant tests | `make tenancy` | `test` | ~ 3 min |
| Tests with model calls refused (`WEFT_MODEL_REQUESTS=deny`) | `make offline` | `offline` | |
| The `/v1` contract against the routes | `make api-check` | in `make test` | seconds |
| Lint | `make lint` | `lint` | |
| ClickHouse (section 2) | `make clickhouse` | `clickhouse` | 5 to 12 min |
| `weftbase mcp` end to end (section 3) | `make mcp-check` | no | seconds |
| The Console | `make console-check` | `console` | |
| Build without the workspace (section 4) | `make gowork-off` | `gowork-off` | |
| Stress | `make stress` | no | 40 min |

The times are from one development machine.

## 1. Gates that name a test

`go test -run PATTERN` exits 0 when the pattern matches nothing, so a
gate built on it goes silent when somebody renames the test.
`make tenancy`, `make api-check` and `make mcp-check` use
`scripts/must-run.sh`, which fails when no test that the pattern names
passed:

```sh
./scripts/must-run.sh '^TestWithin$' ./tenant -race   # PATTERN PACKAGE [go test flags]
```

When it says `ran no passing test`, the test was renamed, removed or
skipped: correct the pattern in the `Makefile`.

`make tenancy` runs the tests that one tenant, project or environment
cannot read, change or receive events of another. Beside the control
store's own tests it sends every route of the kernel's route table, by
every kind of foreign credential, to a node that holds the victim's data
and to one that never did, and wants the same answer
(`TestTenancyEveryRoute`, `api/http/tenancy_test.go`). A new route fails
it until `tenancyCases` has a case for the route.

A node serves one project and one environment, and refuses a credential
of another before any route runs: the suite wants the 401 of a
credential nobody has, on every route.

The trace store is not tenant-scoped ([CHANGELOG.md](../CHANGELOG.md),
"Known limits"). The routes where that shows are listed in the
test, in `knownTenantGap`. The test fails when another route leaks to a
tenant's key, and when a listed one no longer does: take it off the list
then.

## 2. ClickHouse

**What it proves.** The ClickHouse trace store passes the same
conformance table (`obsdb/obsdbtest`) and the same record-contract
fixtures (`obsdb/testdata/contract`) as the SQLite one.

The tests need a server and read its address from
`WEFT_CLICKHOUSE_DSN`. Without the variable they skip, so `make test`
passes without ClickHouse. They are in `obsdb/clickhouse`,
`obsdb/contract_test.go`, `observe/ingest/derived_test.go` and, in
`api/http/v1`, `stats_test.go`, `status_filter_test.go` and
`timeline_forks_test.go`. Most create a database of their own and drop it.

Start a throwaway server, run the tests, stop it:

```sh
docker run -d --rm --name wb-clickhouse -p 127.0.0.1:19400:9000 \
  -e CLICKHOUSE_PASSWORD=weft --ulimit nofile=262144:262144 \
  clickhouse/clickhouse-server:25.8-alpine
WEFT_CLICKHOUSE_DSN=clickhouse://default:weft@127.0.0.1:19400/default make clickhouse
docker stop wb-clickhouse
```

`make clickhouse` fails when the variable is not set, when a test fails,
and when a test still skipped because the variable did not reach it. A
skip for another reason does not fail it. The verbose log is kept in
`$TMPDIR/weftbase-clickhouse.log` (`/tmp` when `TMPDIR` is not set).

Run it after any change to what `obsdb` reads or writes.

## 3. `make mcp-check`

**What it proves.** `weftbase mcp` answers "why did run X fail" to a real
MCP client.

`TestMCPLiveCheck` (`api/mcp/check_test.go`, build tag `livecheck`)
builds the binary, starts `weftbase dev` on a free loopback port in a
scratch directory, sends it recorded and scripted runs over OTLP, and
drives `weftbase mcp` over stdio with the MCP Go SDK. It prints the
summary line of each tool call and ends with `MCP CHECK PASS`.
[mcp-recipe.md](mcp-recipe.md) describes the steps.

It listens on a port, so it is in neither `make test` nor CI. Run it
after a change to `api/mcp`, to `cmd/weftbase/mcpcmd.go` or to a route
the tools read, and before a release.

## 4. `make gowork-off`

**What it proves.** The server builds as a user's `go install` builds it:
without `go.work`, against the client module at the tag `go.mod`
requires. The client module must also build alone and be tidy.

It fails while the server needs a change of `client/` that no
`client/vX.Y.Z` tag holds. It passes again when the next client tag exists
and `go.mod` requires it: steps 3 and 4 of [a release](#a-release).

## 5. `make stress`

Runs the concurrent packages under the race detector with two busy loops
beside them, to come close to CI's slow machines. For one package:

```sh
make stress STRESS_PKGS=./worker/hub STRESS_COUNT=5
```

## Before you push

- `make fmt check offline lint`.
- You changed concurrent code: `make stress` for its packages.
- You changed `obsdb`: `make clickhouse`.
- You changed a route or `api/openapi/v1.yaml`: `make api-check`.
- You changed a Go dependency: `make licenses`, and commit the list.
- You changed `console/app`: `make console-build`, commit
  `console/dist`, then `make console-check`. After a change of what `/v1`
  answers, `make console-fixtures` takes the Console's test data again.

## A release

The server and the client module are two Go modules in one repository, so a
release has two tags. The client is first, because the server's `go.mod`
requires it. In this order, for `vX.Y.Z`:

1. **The gates.** Everything above, `make stress` at its default packages and
   count, and `make mcp-check`.
2. **The version and the words**, in one commit:
   - `Version` in `internal/release/release.go`;
   - `server_version` in `api/http/v1/testdata/v1/meta.golden.json`,
     `meta-retention.golden.json` and `console/app/src/test/fixtures/meta.json`;
   - the entry in `CHANGELOG.md`, with the day in place of `RELEASE DATE`;
   - the install lines: `README.md` (two, and the status line) and
     `docs/mcp-recipe.md` (one).
     `git grep -nF "$(git describe --tags --abbrev=0 --match 'v*')"` finds
     what still names the last release.
3. **The client.** Tag that commit `client/vX.Y.Z` and push the tag. Nothing
   in `client/` names its own version.
4. **The server requires it.** `GOWORK=off go get
   github.com/weftbase/weftbase/client@vX.Y.Z`, then `make tidy`: `go.mod`
   and `go.sum` change, and neither has a `replace`. Commit.
5. **`make gowork-off`** passes, and CI is green on that commit.
6. **The server.** Tag it `vX.Y.Z` and push the tag.
7. **Try it as a user.** In an empty folder, with no `go.work` above it,
   follow the README's "Your first agent". `weftbase version` prints
   `vX.Y.Z`.
8. **The GitHub release** of `vX.Y.Z` has the CHANGELOG's entry as its text.

A tag that was pushed is never moved: the module proxy keeps what it saw
first. No workflow names a version or makes a release.
