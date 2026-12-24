// The /v1 wire types, as the server returns them.
//
// Hand-written, not generated: api/openapi/v1.yaml types most bodies as
// "Loose" (an open object), so openapi-typescript would give `unknown`
// for runs' details, sessions, traces, stats and every content route.
// Each type here mirrors a Go struct's JSON tags in api/http/v1/*.go (the
// struct is named beside it) and was checked against the goldens in
// api/http/v1/testdata/v1 and a running server. Fields the Console does
// not read yet are still listed, so a later screen finds them typed;
// `placement` is not: it always says "local".
//
// Rules that hold everywhere:
// - An absent optional field means "not applicable"; a null cost means
//   "unknown". Never read either as zero.
// - Times are RFC 3339 strings. Ids are opaque; a child run id contains
//   "/" (<parent>/<step>/<call>).

export interface Usage {
  input_tokens: number
  output_tokens: number
  cached_input_tokens?: number
  cache_write_tokens?: number
  reasoning_tokens?: number
  [k: string]: number | undefined
}

/** costFields (pricing.go). cost_usd is null when the price is unknown. */
export interface CostFields {
  cost_usd: number | null
  cost_known: boolean
  /** A word for the figure: "unknown", "unpriced", "scripted", … */
  cost_badge?: string
  cost_reason?: string
  cache?: string
  unpriced_models?: string[]
  /** An unknown sum's known part: `priced` of `of` parts, summing to usd. */
  cost_partial?: { usd: number; priced: number; of: number }
}

/** badgeFields (requests.go): a hole in the data, with its cause and fix. */
export interface Badge {
  badge?: string
  reason?: string
  fix?: string
}

/** stepHole / treeHole: something that is missing, and why. */
export interface Hole {
  hole: string
  cause?: string
  reason: string
  fix?: string
  count?: number
  runs?: string[]
}

// ── Status words ────────────────────────────────────────────────────

/** The state of a run, or of a run and its resumes. */
export type RunStatus =
  | "queued"
  | "running"
  | "waiting"
  | "succeeded"
  | "failed"
  | "cancelled"
  | "interrupted"

/** The state of a turn; a session's is its newest turn's. A run's words
 * and three more: ended (a later message or turn ended it), unknown (its
 * last step asked for calls and nothing says whether they ran), dropped
 * (its message was dropped before it started: it has no run). */
export type TurnStatus = RunStatus | "ended" | "unknown" | "dropped"

// ── Runs ────────────────────────────────────────────────────────────

export interface ModelInfo {
  provider: string
  name: string
}

/** runRow (api.go). */
export interface RunRow extends CostFields {
  id: string
  /** "" for a top-level run. */
  parent_run_id: string
  parent_call_id: string
  trace_id: string
  agent: string
  model: ModelInfo
  manifest_hash: string
  weft_version: string
  service: string
  /** "" when the run belongs to no session. */
  session_id: string
  /** With session_id, which session; absent for the empty one. */
  namespace?: string
  public_id: string
  /** Its turn's number; 0: none given. */
  turn: number
  /** The index the run's own events, requests and step route give its
   * first step: a weft session's run counts on from the run before it.
   * Absent: 0. */
  own_first_step?: number
  /** On a run's page and a turn's nested runs: the turn it belongs to. */
  turn_key?: string
  /** With turn_key: the place of its first step in the turn. */
  first_step?: number
  /** There too: the step, in the turn, of the call that started it. */
  parent_step?: number
  forked_from: string
  meta: Record<string, string>
  started: string
  finished: string | null
  last_seen: string
  status: RunStatus
  /** What happened to the run's approvals, worst first (with chains=1
   * and on run detail). A run whose approval expired still ends
   * succeeded: the node resumes it with a deny and the model goes on. */
  approvals_outcome?: ApprovalsOutcome
  /** Usage and cost are what the steps that ended spent: the run is
   * running, or its end never arrived. */
  usage_partial?: boolean
  /** The registry version the run was admitted on (agv_…) and how it was
   * resolved (label:<name> | latest | pin | migrate); only for runs the
   * server admitted. */
  agent_version?: VersionRef
  resolved_via?: string
  /** The manifest the run reported is not the one its version registered. */
  manifest_drift?: boolean
  /** A queued run the trace store does not hold yet: only the ledger's
   * fields are real, everything a trace would say is empty. */
  ledger_only?: boolean
  /** Set when a park and its resume link this run to others (one
   * logical run). */
  chain?: ChainDoc
  settling?: boolean
  /** Rows of the run's own list of issues. */
  issues: number
  err: string
  steps: number
  /** Tool calls it ended waiting for. */
  pending: number
  stop_reason: string
  stopped_by?: string
  cancel_cause?: string
  error_type?: string
  resumed_from?: string
  resumed_by?: string
  /** On a turn's last run: the later turn whose message ended it. */
  ended_by?: EndedBy
  /** The run one of whose tool calls made this one; not a Subagent. */
  caller_run_id?: string
  caller_call_id?: string
  /** Its own and its Subagents' (delegated_usage) together. */
  usage: Usage
  own_usage?: Usage
  delegated_usage?: Usage
  delegated_cost_usd: number | null
  delegated_cost_known: boolean
  delegated_cost_reason?: string
  delegated_unpriced_models?: string[]
  event_count: number
  message_count: number
  delta_count: number
  events_emitted?: number
  messages_emitted?: number
  instructions_hash: string
  catalog_hash: string
  request_count: number
  requests_badge?: string
  derived?: boolean
  prompt_preview?: string
  children_count?: number
  children_failed?: number
  children_unknown?: boolean
  attempts_retried?: number
  fallbacks?: number
  tool_errors?: number
  denied?: number
  truncated?: number
  repaired?: number
  tap_panics?: number
  /** The compactions made in its turn: on the turn's last run only. */
  session_compactions?: number
  /** The sessions its calls started. */
  delegated_sessions?: number
}

/** endedBy (turns.go): the later turn whose message ended a turn, and
 * the busy policy that did it. rollback: the session went on from before
 * the ended turn. */
export interface EndedBy {
  /** That turn's key. */
  key: string
  turn: number
  policy: "interrupt" | "rollback" | (string & {})
}

/** versionRef (runview.go): a run's AgentVersion, labels as they are now. */
export interface VersionRef {
  id: string
  number: number
  labels: string[] | null
}

/** events.Actor: who did something (an operator of the Console, or an
 * API key). */
export interface Actor {
  kind: "operator" | "key" | "worker" | "system" | (string & {})
  /** Absent for the server's own work (kind system: timers, sweeps). */
  id?: string
  /** The key id or session id it acted with. */
  credential?: string
  assurance?: string
  /** A display name, when the server has one. */
  name?: string
}

/** sessions.Approval: one tool call waiting on, or decided by, a person. */
export interface Approval {
  id: string
  object: "approval"
  tenant_id: string
  run_id: string
  call_id: string
  agent: string
  /** The version the run ran, labels as they are now. */
  agent_version: VersionRef
  tool: string
  args: unknown
  args_sha256: string
  status:
    "pending" | "approved" | "denied" | "resolved" | "expired" | "cancelled"
  requested_at: string
  /** When the server denies it unless a person decides before; absent:
   * it waits without end. */
  expires_at?: string
  /** Once decided (expired reads deny). */
  outcome?: "approve" | "deny" | "resolve"
  reason?: string
  decided_at?: string
  actor?: Actor
  /** The deciding key's name; absent when it is not a key, or not one the
   * reader's own key covers. */
  actor_name?: string
  resumed_by?: string
  content?: string
}

/** approvalDetail: GET /v1/approvals/{id}: the approval, and what a person
 * reads to decide it. */
export interface ApprovalDetail extends Approval {
  context: ApprovalContext
}

/** approvalContext (approvalcontext.go). null is not recorded, or not
 * stored yet. */
export interface ApprovalContext {
  /** Absent for a run of no session, and while nothing of it is stored. */
  session_id?: string
  namespace?: string
  turn_key?: string
  /** Absent for a tenant's key too: the count may hold other tenants'. */
  position?: number
  /** The step that asked: its index in the turn, or in its run when there
   * is no turn. */
  step: number | null
  /** The user's message, the first 4 KiB. */
  input: string | null
  input_bytes: number
  /** What the agent wrote with the call, the first 4 KiB. */
  text: string | null
  text_bytes: number
  /** The steps before it, oldest first, the newest 20. */
  before: StepLine[]
  /** How many are older than those. */
  before_more: number
  /** The tool's, as the model was given it. */
  tool_description: string | null
  /** The other calls the same run waits, or waited, on. */
  others: { id: string; tool: string; status: Approval["status"] }[]
  /** null: the run has not gone on. call: the asked call as it is now. */
  after: { run_id: string; call: CallLine | null } | null
}

/** appWait (approvals.go): a call only the app that asked can answer. */
export interface AppWait extends SessionRef {
  turn_key: string
  /** The turn's place in the session, from 1. */
  position: number
  agent: string
  service?: string
  wait: HeldCall
}

/** approvalsPage: GET /v1/approvals. */
export interface ApprovalsPage {
  approvals: Approval[]
  total: number
  pending: number
  next_offset: number | null
  /** With include=app, on the first page: at most 100, the first to
   * expire first. */
  app_waits?: AppWait[]
  app_waits_more?: boolean
}

/** waitDoc (runview.go): one wait on a person, from the park until the
 * resume started (`to` null while it lasts). */
export interface WaitDoc {
  run: string
  resumed_by?: string
  from: string
  to: string | null
  approvals: Approval[]
  decided_by: Actor[]
}

/** approvals_outcome: pending > expired > denied > approved. */
export type ApprovalsOutcome = "pending" | "expired" | "denied" | "approved"

/** chainDoc (runview.go): one logical run across parks. */
export interface ChainDoc extends CostFields {
  approvals_outcome?: ApprovalsOutcome
  approvals_expired: number
  approvals_denied: number
  approvals_approved: number
  approvals_pending: number
  runs: {
    id: string
    status: RunStatus
    started: string
    finished: string | null
  }[]
  status: RunStatus
  stopped_by?: string
  error_type?: string
  cancel_cause?: string
  err?: string
  started: string
  finished: string | null
  duration_ms: number
  waiting_ms: number
  steps: number
  usage: Usage
  waits: WaitDoc[]
}

/** runsPage: GET /v1/runs without a search parameter (cursor-paged). */
export interface RunsPage {
  /** With a status, approvals or chain fold the match is folded after
   * it is counted: total is then an upper bound, exact only where
   * total_exact says so. */
  total: number
  total_exact: boolean
  /** The server stopped reading before the end (its time or row
   * budget): more runs may match than the pages show. */
  partial?: boolean
  runs: RunRow[]
  next_before: string | null
  next_before_id: string | null
  turn_marks_capped?: Hole
}

/** searchPage: GET /v1/runs with q, tool, model, error, since, until,
 * min_tokens, min_cost, sort or offset (offset-paged). */
export interface SearchPage {
  /** As on RunsPage: exact only where total_exact says so. */
  total: number
  total_exact: boolean
  /** As on RunsPage; also set past the deepest offset the server pages
   * to (next_offset is then null). */
  partial?: boolean
  runs: RunRow[]
  sort: "started" | "duration" | "tokens" | "cost"
  next_offset: number | null
  cost_sort_cap?: number
  facets?: {
    error_class: { class: string; count: number }[]
    error_class_capped?: boolean
  }
}

/** What the Console asks GET /v1/runs for. */
export interface RunsQuery {
  status?: RunStatus
  agent?: string
  /** A session's runs: with `namespace`, absent for the empty one. */
  session?: string
  namespace?: string
  /** With session: the runs of its turns below / above this number. */
  turn_below?: number
  turn_above?: number
  oldest?: boolean
  /** A run id: its children. "*": every run. Absent: top-level runs. */
  parent?: string
  id_prefix?: string
  /** The app's public id: the runs that carry it. */
  public_id?: string
  error_type?: string
  /** Runs whose approvals ended so (worst outcome of the chain). */
  approvals?: ApprovalsOutcome
  // Any of these makes the request a search:
  q?: string
  model?: string
  tool?: string
  since?: string
  until?: string
  sort?: SearchPage["sort"]
  min_cost?: number
  min_tokens?: number
  /** One metadata match, "key=value" (sent as tag.<key>=<value>). */
  tag?: string
  limit?: number
}

/** One page of runs, cursor- or offset-paged, in one shape. `next` is
 * what to pass back to api.runs for the following page; null on the last. */
export interface RunsList {
  /** An upper bound unless total_exact. */
  total: number
  total_exact: boolean
  partial?: boolean
  runs: RunRow[]
  next: RunsCursor | null
  facets?: SearchPage["facets"]
}
export type RunsCursor =
  { before: string; before_id?: string } | { offset: number }

/** decisionDoc (decisions.go): what was decided about the calls a run
 * asked for. */
export interface DecisionDoc {
  /** The other run (the resume, or the run it resumed); absent in a
   * session, which has no resume. */
  run?: string
  at: string
  actor?: string
  actor_kind?: string
  source: "session" | "resume_calls" | "transcript" | "spans" | "none"
  calls: {
    approval_id?: string
    call_id: string
    name?: string
    /** approved | denied | resolved | resolve_error | expired |
     * not_recorded */
    outcome: string
    /** Read from the spans: no record names the outcome. */
    derived?: boolean
    /** user | signed | rule | grant | deadline, or a span's word. */
    via?: string
    key_id?: string
    grant_id?: string
    who?: string
    reason?: string
    reason_badge?: string
    result?: string
    result_badge?: string
    edited_args_sha256?: string
    at?: string
  }[]
  more?: number
  hole?: string
  error?: string
}

export interface RunCompaction {
  scope: string
  index?: number
  step?: number
  from_seq?: number
  to_seq?: number
  hash: string
  replaced: number
  entries: number
  tokens_before?: number
  tokens_after?: number
  reason?: string
}

/** runPage: GET /v1/runs/{id}. */
export interface RunDetail extends RunRow {
  /** Subagent children, one level deep. */
  children: RunRow[]
  /** Every run under this one, at any depth; a floor when
   * children_total_truncated. */
  children_total: number
  children_total_truncated?: boolean
  holes: Hole[]
  compactions: RunCompaction[]
  manifest_available?: boolean
  /** The runs its tool calls made that are not its Subagents. */
  caller_linked?: RunRow[]
  caller_linked_more?: boolean
  caller_linked_unknown?: boolean
  /** What was decided about the calls the run asked for. */
  decided?: DecisionDoc
  /** On a resume: what it was given for the run it resumed. */
  resumes?: DecisionDoc
  /** The run's tool calls that wait on, or were decided by, a person. */
  approvals?: Approval[]
  summarizer?: { usage: Usage } & CostFields
  log_warn?: number
  log_error?: number
  logs_capped?: boolean
}

/** LedgerRun (sessions/ledger.go): what admit, cancel and
 * GET /v1/runs/{id}/status answer. Its status words differ from a run
 * row's: queued and parked exist only here. */
export interface LedgerRun {
  id: string
  tenant_id: string
  agent: string
  agent_version: VersionRef
  /** The first run of the park-and-resume chain (the run itself when
   * it resumes nothing). */
  chain_id: string
  resolved_via: string
  status: "queued" | "running" | "parked" | "succeeded" | "failed" | "cancelled"
  metadata?: Record<string, string>
  input?: { prompt?: string; messages?: Message[] }
  resume_of?: string
  resumed_by?: string
  migrated_to?: string
  pending?: { call_id: string; tool: string; args?: unknown }[]
  error?: string
  cancel_cause?: string
  cancel_requested?: boolean
  usage: { input_tokens?: number; output_tokens?: number }
  created_at: string
  started_at?: string
  parked_at?: string
  pin_expired_at?: string
  finished_at?: string
}

/** AdmitRequest: POST /v1/runs. version is "label:<name>", an agv_… id,
 * or absent (the prod label, else the newest version). */
export interface AdmitRequest {
  agent: string
  version?: string
  input: { prompt?: string; messages?: Message[] }
  metadata?: Record<string, string>
  /** Makes the run the next turn of this session. */
  session_id?: string
  priority?: number
}

// ── Run content ─────────────────────────────────────────────────────

/** A weft record body. `type` is run_start, step_start, tool_start,
 * tool_finish, step_finish, run_finish, …; the rest depends on it. */
export interface WeftEvent {
  type: string
  [k: string]: unknown
}

/** posEvent. */
export interface PosEvent {
  pos: number
  time: string
  event: WeftEvent
  attrs?: Record<string, unknown>
}

/** eventsPage: GET /v1/runs/{id}/events. */
export interface EventsPage extends Badge {
  events: PosEvent[]
  next_after: number | null
  done: boolean
  gaps: number[]
}

export type ContentPart =
  | { type: "text"; text: string }
  | { type: "tool_call"; id: string; name: string; args: unknown }
  | {
      type: "tool_result"
      call_id: string
      name: string
      content: string
      is_error: boolean
    }
  | { type: string; [k: string]: unknown }

export interface Message {
  role: "system" | "user" | "assistant" | "tool" | (string & {})
  content: ContentPart[]
}

export interface TranscriptBatch {
  index: number
  step: number
  /** true: the run's input; false: what the run produced. */
  input: boolean
  badge?: string
  messages: Message[] | null
}

/** transcript / transcriptAsOf: GET /v1/runs/{id}/transcript. With
 * step=, `messages` is the conversation as the model saw it at that step. */
export interface Transcript extends Badge {
  batches: TranscriptBatch[]
  step?: number
  messages?: Message[]
  compacted_at?: {
    index: number
    step: number
    from_seq: number
    to_seq: number
    hash: string
    replaced: number
    entries: number
  } | null
}

/** spanDTO: one OTel span. Kind is the OTel span kind (internal, client,
 * …); what the span *is* comes from attrs (see lib/span-kind.ts). */
export interface Span {
  trace_id: string
  span_id: string
  /** "" for a root span. */
  parent_span_id: string
  name: string
  kind: string
  start: string
  end: string
  status: "ok" | "error" | "unset" | (string & {})
  status_message: string
  service: string
  attrs: Record<string, unknown>
  events: { time: string; name: string; attrs: Record<string, unknown> }[]
  /** Set by tree=1: the run each span belongs to. */
  run_id?: string
  parent_run_id?: string | null
}

/** spansDoc / treeSpansDoc: GET /v1/runs/{id}/spans (tree=1 adds every
 * descendant run's spans and `holes`). */
export interface SpansDoc {
  spans: Span[]
  holes?: Hole[]
  /** With chain=1: the run ids of the chain, oldest first, and the
   * waits on a person between them. */
  chain?: string[]
  waits?: WaitDoc[]
}

export interface ToolEntry {
  name: string
  description: string
  schema: unknown
  approval: boolean
  /** local | subagent | an MCP server's name. */
  source: string
  timeout_ms?: number
  max_result_bytes?: number
  [k: string]: unknown
}

export interface Catalog {
  hash: string
  tools: ToolEntry[]
  content: string
  truncated_bytes: number
}

/** requestRow + requestWire: one model-call attempt. */
export interface ModelRequest {
  index: number
  step: number
  attempt: number
  time: string
  system_hash: string
  catalog_hash: string
  content: string
  truncated_bytes: number
  body: {
    step: number
    attempt: number
    messages_ref?: { index: number; count: number }
    tools?: { catalog_hash: string; names: string[] }
    params?: Record<string, unknown>
    model?: ModelInfo
    stream?: boolean
    [k: string]: unknown
  }
  prompt?: { hash: string; text: string; content: string } | Badge
  tools?: Catalog | Badge
  messages?: Message[] | null
  raw: unknown
  raw_badge?: string
  raw_reason?: string
  raw_fix?: string
}

/** stepDoc: GET /v1/runs/{id}/steps/{n}, one step assembled. */
export interface StepDoc {
  run_id: string
  /** The index the run gives it (it counts from own_first_step). */
  step: number
  /** Its place in its turn; absent for a run of no turn. `attempts` are
   * the runs that tried it, oldest first. */
  turn?: { key: string; turn: number; step: number; attempts: string[] }
  /** waiting: a call of it waits for a person. */
  status: "ok" | "error" | "waiting" | "running"
  reason?: string
  started?: string
  finished?: string
  latency_ms?: number
  ttft_ms?: number
  model: {
    provider?: string
    requested: string
    answered?: string
    answered_provider?: string
  }
  /** Attempt 1's request record; a badge when there is none (a derived
   * run, a request hole, a model call whose record was never stored).
   * Read it through stepRequest (lib/api/steps.ts). */
  request?: ModelRequest | Badge
  attempts: {
    attempt: number
    model: string
    provider?: string
    outcome?: string
    error_type?: string
    error?: string
    http_status?: number
    wait_ms?: number
    started?: string
    finished?: string
    span_id?: string
    request_index?: number
    badge?: string
  }[]
  attempts_badge?: Badge
  messages_in: { index?: number; count: number }
  events: PosEvent[]
  tool_calls: {
    call_id: string
    name: string
    seq?: number
    args: unknown
    result?: {
      content: string
      is_error: boolean
      bytes: number
      truncated?: boolean
    }
    span?: { id: string; started: string; finished: string; status: string }
    child_run_id?: string
    /** It waits for a person. */
    pending?: boolean
    /** What was asked about it, and decided. */
    approvals?: HeldCall[]
    badge?: string
  }[]
  children: {
    id: string
    call_id: string
    agent: string
    status: string
    usage: Usage
  }[]
  usage: Usage
  cost_usd?: number | null
  cost_known?: boolean
  cost_badge?: string
  cost_reason?: string
  cache?: string
  /** The context compaction its request was made with. */
  compaction?: {
    scope: string
    index: number
    from_seq: number
    to_seq: number
    hash: string
    replaced: number
    entries: number
  }
  holes: Hole[]
}

export interface LogRow {
  index: number
  time: string
  severity: string
  severity_number: number
  event_name?: string
  body: string
  attrs: Record<string, unknown>
  span_id?: string
  run_id: string
}

/** logsPage: GET /v1/runs/{id}/logs. */
export interface LogsPage extends Badge {
  logs: LogRow[]
  next_from?: number
  partial?: boolean
  partial_reason?: string
  holes: Hole[]
}

// ── Sessions ────────────────────────────────────────────────────────

/** Which session: an id is one session in each namespace (absent: the
 * empty one). Every session call and link carries both. */
export interface SessionRef {
  session_id: string
  namespace?: string
}

/** waitingDoc (turns.go): the calls that wait for a person: how many,
 * since when the oldest does, when the first expires (absent: never). */
export interface Waiting {
  count: number
  oldest: string
  expires?: string
}

/** sessionRow. */
export interface SessionRow extends SessionRef, CostFields {
  public_id: string
  agent: string
  /** The app it first ran in, by its service name. */
  service?: string
  /** Weftbase ran it: the ledger holds a run of it. */
  here: boolean
  /** Turns as a person counts them, a dropped message included. */
  turns: number
  /** The turns' own runs: a weft session has one per model step. */
  runs: number
  first_seen: string
  last_seen: string
  /** Its newest turn's. */
  status: TurnStatus
  waiting?: Waiting
  /** What the turns and their Subagent children spent. */
  usage: Usage
  /** Apart from usage: the subagent sessions its turns started (one level
   * down). */
  delegated_usage?: Usage
  delegated_cost?: CostFields
  /** Apart from usage: the model calls its tools made. */
  generated_usage?: Usage
  generated_cost?: CostFields
  /** Apart from usage: the summaries of its compactions. */
  summarizer_usage?: Usage
  summarizer_cost?: CostFields
  title?: string
  first_prompt?: string
  content_off?: boolean
  failed_turns?: number
  ended_turns?: number
  cancelled_turns?: number
  /** The newest turns' statuses, oldest first. */
  outcomes?: TurnStatus[]
  /** <origin session>#<entry> */
  forked_from_session?: string
  /** The session that started this one, the step that did, and the turn
   * it was made in (its number, and its key). */
  parent_session?: string
  parent_call?: string
  parent_turn?: number
  parent_turn_key?: string
  derived?: boolean
}

export interface SessionsPage {
  total: number
  sessions: SessionRow[]
  next_before: string | null
  next_before_id: string | null
  /** The cursor session's namespace; absent for the empty one. */
  next_before_namespace?: string
}

export interface SessionsCursor {
  before: string
  before_id?: string
  before_namespace?: string
}

export interface SessionsQuery extends Partial<SessionsCursor> {
  q?: string
  agent?: string
  /** The newest turn's status. */
  status?: TurnStatus
  /** true: sessions with a turn waiting on a person. */
  awaiting?: boolean
  /** true: sessions with any failed turn, not only the newest. */
  failed?: boolean
  /** Exact match on the app's own id for the conversation. */
  public_id?: string
  since?: string
  id_prefix?: string
  /** Absent: every namespace. */
  namespace?: string
  limit?: number
}

/** sessionDoc: GET /v1/sessions/{id}: the row, and what the sessions
 * under it spent. The sessions themselves: Family. */
export interface SessionDetail extends SessionRow {
  /** What every session under this one spent, at any depth. */
  delegated_sessions_usage: Usage
  delegated_sessions_cost_usd: number | null
  delegated_sessions_cost_known: boolean
  delegated_sessions_cost_reason?: string
  delegated_sessions_cache?: string
}

/** familyNode (family.go): a session, or a run that is no turn of one. */
export interface FamilyNode extends CostFields {
  id: string
  /** The id of the node whose call started it; null for the first node. */
  parent: string | null
  kind: "session" | "run"
  /** Of a run: its newest one when it was parked and went on. */
  run_id?: string
  session_id?: string
  namespace?: string
  agent: string
  status: TurnStatus
  /** The first 500 characters of what it was asked; null: not recorded. */
  asked: string | null
  /** The first line of what it handed back; null: nothing recorded. */
  answered: string | null
  /** The call that started it; null for the first node. In a session, step
   * is the turn's; run_id and step are null when the records do not say. */
  from: {
    session_id?: string
    namespace?: string
    turn_key?: string
    run_id: string | null
    step: number | null
    call_id: string | null
  } | null
  started: string
  finished: string | null
  /** Its own, without the nodes under it: the nodes add up. */
  usage: Usage
  /** Its own issues. */
  issues: number
}

/** familyDoc: GET /v1/sessions/{id}/family and /v1/runs/{id}/family: the
 * agents that worked together, depth first, each level by start. */
export interface Family {
  nodes: FamilyNode[]
  /** There are more than the 200 listed. */
  more?: boolean
}

/** heldCall (heldcalls.go): one call a decision was asked for, and what
 * came of it. */
export interface HeldCall {
  /** weft's name of the approval in a session. */
  wait_id?: string
  /** The ledger's: decided at POST /v1/approvals/{approval_id}/decision. */
  approval_id?: string
  call_id: string
  tool?: string
  /** A call of a subagent session, and this turn's call that started it. */
  session_id?: string
  subagent_call_id?: string
  /** Where this turn asked for it (step: in the turn); null when the
   * records do not say. */
  run_id?: string
  step: number | null
  state:
    | "waiting"
    | "approved"
    | "denied"
    /** An edit closed it: the approval whose revision_of names it goes on. */
    | "edited"
    | "resolved"
    | "resolve_error"
    | "expired"
    | "no_decision"
    | "ended"
    | "not_recorded"
  requested_at?: string
  /** Absent: it does not expire, or not_recorded names it. */
  expires_at?: string
  closed_at?: string
  args?: unknown
  args_sha256?: string
  /** The wait_id an edit closed to open this one. */
  revision_of?: string
  /** How many people must approve, and how many have. */
  approvers_needed?: number
  approvers_counted: number
  decisions: HeldDecision[]
  /** While it waits: whether Weftbase can take the answer, else who can. */
  answer?: { here: boolean; reason?: string }
  /** What no record holds: reason, deciders, args, expires_at, outcome. */
  not_recorded?: string[]
}

export interface HeldDecision {
  /** approve | deny | edit | resolve | resolve_error | expired | canceled |
   * declined | timeout | panic | not_recorded */
  outcome: string
  via?: string
  /** false: it changed nothing (refused, or a rule with no verdict). */
  applied: boolean
  refused?: string
  who?: string
  /** As an approval's. */
  actor_name?: string
  key_id?: string
  grant_id?: string
  /** For every later call too. */
  always?: boolean
  reason?: string
  /** The answer given to the agent. */
  result?: string
  edited_args_sha256?: string
  at?: string
  /** not_recorded: who, why and the result given are unknown. */
  badge?: string
}

/** sessionEntry: one record of the session's state log (an approval, a
 * grant, a compaction, a fork, …). */
export interface SessionMark {
  at: string
  fact_at?: string
  record: string
  /** approval.request, approval.decision, compaction, receipt, … */
  kind: string
  event: string
  lane: string
  /** The turn it is filed under; null: the session's own. */
  turn_key: string | null
  turn: number | null
  entry?: string
  content_mark: string
  /** On an approval.request and a grant.use: how the approval stands. */
  state?: string
  fields: Record<string, unknown>
  content?: Record<string, unknown>
}

/** sessionEntriesDoc: GET /v1/sessions/{id}/entries, paged by record. */
export interface SessionEntries extends SessionRef {
  entries: SessionMark[]
  total: number
  offset: number
  next_offset: number | null
  holes: Hole[]
}

/** turnRow (turns.go): a turn wherever one is listed. */
export interface TurnRow extends CostFields {
  /** The turn's name: its number can repeat, and may be missing. */
  key: string
  /** 0: the session numbers none. */
  turn: number
  status: TurnStatus
  agent?: string
  /** Its place in the session, from 1. */
  position: number
  /** 0 for a dropped message, or while nothing is stored of it: the run
   * ids are null then. */
  run_count: number
  first_run_id: string | null
  last_run_id: string | null
  steps: number
  /** Rows of the session's list of issues that are of this turn. */
  issues: number
  started: string
  /** null until it is over, and for a turn that never ran. */
  finished: string | null
  last_seen: string
  waiting?: Waiting
  /** Every call a decision was asked for, then the open ones of the
   * subagent sessions its calls started. */
  waits: HeldCall[]
  prompt_preview?: string
  model?: ModelInfo
  stopped_by?: string
  error_type?: string
  cancel_cause?: string
  err?: string
  session_compactions?: number
  delegated_sessions?: number
  ended_by?: EndedBy
  attempts_retried?: number
  fallbacks?: number
  tool_errors?: number
  denied?: number
  truncated?: number
  repaired?: number
  tap_panics?: number
  /** Its own time, without waited_ms; null until it is over. */
  duration_ms: number | null
  /** How long a person had it; a wait that goes on is not in it yet
   * (waiting.oldest). */
  waited_ms: number
  usage: Usage
  /** Apart from usage: the subagent sessions its calls started. */
  delegated_usage?: Usage
  delegated_cost?: CostFields
  /** Apart from usage: the model calls its tools made. */
  generated_usage?: Usage
  generated_cost?: CostFields
  agent_version?: VersionRef
}

/** turnDoc: GET /v1/sessions/{id}/turns/{key}. */
export interface TurnDoc extends SessionRef {
  turn: TurnRow
  /** The runs its tools started, at any depth. */
  nested: RunRow[]
  nested_more?: boolean
  compactions: RunCompaction[]
}

/** callLine (steplines.go): a call of a step in one line. */
export interface CallLine {
  call_id: string
  name: string
  /** unknown: no record says whether the tool did its work. */
  status: "ok" | "error" | "denied" | "waiting" | "running" | "unknown"
  /** The first 2 KiB; null: not recorded. */
  args: string | null
  args_bytes: number
  /** The first line of the recorded result; null: none is recorded. */
  result_line: string | null
  result_bytes: number | null
  error_type?: string
  /** null: no record says that it started. */
  started: string | null
  finished: string | null
  /** The run or the subagent session it started. */
  child: {
    run_id?: string
    session_id?: string
    namespace?: string
    agent?: string
  } | null
  waits: HeldCall[]
}

/** stepLine (steplines.go): one model step. */
export interface StepLine extends CostFields {
  /** Its index in the turn, from 0; at a run's address, in the run. */
  step: number
  run_id: string
  /** The other runs that tried it, oldest first. */
  restarts: string[]
  /** unknown: the records stop inside the step. */
  status: "ok" | "error" | "waiting" | "running" | "unknown"
  error?: string
  error_type?: string
  started: string | null
  /** null: no end of it is recorded. */
  finished: string | null
  latency_ms: number | null
  model: StepDoc["model"]
  usage: Usage
  tries: number
  issues: number
  /** What the agent wrote, the first 4 KiB; null: not recorded. */
  text: string | null
  text_bytes: number
  manifest_hash?: string
  instructions_hash?: string
  agent_version?: VersionRef
  calls: CallLine[]
}

/** stepLines: GET /v1/sessions/{id}/turns/{key}/steps and
 * /v1/runs/{id}/steps, a page of steps. */
export interface StepLines {
  session_id?: string
  namespace?: string
  turn_key?: string
  /** At a run's address only. */
  run_id?: string
  total: number
  /** from of the page before and after; null: none. */
  prev_from: number | null
  next_from: number | null
  steps: StepLine[]
  /** With include=spans. */
  spans?: Span[]
  spans_more?: boolean
}

export type IssueKind =
  | "run_failed"
  | "tool_failed"
  | "unknown"
  | "denied"
  | "retried"
  | "fallback"
  | "truncated"
  | "repaired"
  | "observer_failed"

/** issue (issues.go): one thing that went wrong. */
export interface Issue {
  kind: IssueKind
  turn_key?: string
  position?: number
  /** null for what no step did, or when the records do not say. */
  step: number | null
  run_id: string | null
  call_id?: string
  tool?: string
  agent: string
  at: string
  /** The first line of the recorded error or reason. */
  text: string | null
}

/** issuesDoc: GET /v1/sessions/{id}/issues and /v1/runs/{id}/issues. */
export interface IssuesPage {
  total: number
  next_offset: number | null
  issues: Issue[]
}

/** conversationTurn (conversation.go): one turn as a person reads it. */
export interface ConversationTurn extends TurnRow {
  /** The user's message; with input_known false it is the prompt
   * preview or "" (the message was not recorded). */
  input: string
  input_known: boolean
  /** null while there is none (the turn failed, waits or still runs). */
  reply: string | null
  /** What happened to the turn's approvals, worst first. */
  approvals_outcome?: ApprovalsOutcome
  tool_calls: number
  marks: SessionMark[]
}

/** conversationDoc: GET /v1/sessions/{id}/conversation, paged by turn. */
export interface Conversation extends SessionRef {
  public_id?: string
  agent: string
  title?: string
  status: TurnStatus
  turns: ConversationTurn[]
  total_turns: number
  offset: number
  next_offset: number | null
  /** Marks filed under no turn: the same on every page. */
  session_marks: SessionMark[]
  marks_capped?: boolean
  /** The ranges of turn numbers, missing between the page's turns. */
  skipped_turns: SkippedTurn[]
}

/** The turn numbers `turn` to `to`, which no stored turn has. */
export interface SkippedTurn {
  turn: number
  to: number
  /** forked: they are turns of session_id, the session this one was
   * forked from. */
  reason: "not_recorded" | "forked"
  /** The server's sentence for it. */
  note: string
  session_id?: string
}

// ── Traces ──────────────────────────────────────────────────────────

/** traceRow. */
export interface TraceRow extends Badge {
  trace_id: string
  root: { span_id: string; name: string } | null
  service: string
  start: string
  end: string
  duration_ms: number
  span_count: number
  error: boolean
  run_ids: string[]
  root_run?: {
    id: string
    agent?: string
    prompt_preview?: string
    status: RunStatus
  }
  failed_runs?: number
  failed_runs_capped?: boolean
}

export interface TracesPage {
  total: number
  traces: TraceRow[]
  next_before: string | null
  next_before_id: string | null
}

/** traceDoc: GET /v1/traces/{id}. */
export interface TraceDetail {
  spans: Span[]
  run_ids: string[]
  not_run?: { reason: string; fix: string }
}

// ── Stats ───────────────────────────────────────────────────────────

export type StatsBy = "agent" | "model" | "tool" | "error_type" | "step"

/** Nearest-rank percentiles over n values. */
export interface Percentiles {
  p50: number
  p95: number
  n: number
}

/** statsTurns: sessions' turns by status, counted when they started. */
export interface StatsTurns {
  count: number
  queued: number
  running: number
  waiting: number
  succeeded: number
  failed: number
  cancelled: number
  interrupted: number
  ended: number
  unknown: number
  dropped: number
  /** failed / (succeeded + failed). */
  failure_rate: number | null
  /** Of the finished turns' own time, waits left out. */
  duration_ms: Percentiles | null
}

export interface StatsBucket {
  runs: number
  failed: number
  cancelled: number
  calls: number
  failed_calls: number
  input_tokens: number
  output_tokens: number
}

export interface StatsGroup extends CostFields {
  key: string
  /** For model, tool and step: the runs that made a call in it. */
  runs: number
  /** Cancelled runs are not among them. */
  failed: number
  cancelled: number
  failure_rate: number | null
  /** by=agent: the turns it answered. */
  turns: StatsTurns | null
  /** Model calls; by=tool, the tool calls that ran. */
  calls: number
  failed_calls: number
  /** by=tool: calls that were cut off or lost their answer. They are in
   * calls, not in failed_calls nor in failure_rate. */
  unknown_calls?: number
  /** Compactions a model summarized: no calls, but in the tokens and the
   * cost. */
  summaries?: number
  input_tokens: number
  output_tokens: number
  duration_ms: Percentiles | null
  ttft_ms: Percentiles | null
  retried: number
  retry_rate: number | null
  /** Tool calls refused, those that never ran included. */
  denials: number
  /** One bucket per `bucket_ms` from `since`, oldest first. */
  series: StatsBucket[]
  runs_query?: string
  /** by=agent: its runs by status, whole window and per bucket, a run
   * and its resume as one. */
  outcomes?: OutcomeBucket
  outcome_series?: OutcomeBucket[]
  /** by=agent: the calls of the Subagents below its runs, never in its
   * own figures; never add them over groups. */
  delegated?: CostFields & {
    runs: number
    input_tokens: number
    output_tokens: number
  }
}

/** statsBody: GET /v1/stats, grouped. */
export interface Stats {
  by: StatsBy
  since: string
  until: string
  buckets: number
  bucket_ms: number
  bucket_starts: string[]
  groups: StatsGroup[]
  /** The groups past the most one answer holds. */
  groups_cut?: number
  /** The outcomes are of the window's newest runs only. */
  outcomes_capped?: boolean
  /** The turns are of the window's newest sessions only. */
  turns_capped?: boolean
}

// ── Agents ──────────────────────────────────────────────────────────

/** registry.Agent. */
export interface Agent {
  id: string
  name: string
  /** label → agv_… */
  labels: Record<string, string>
  versions: number
  created_at: string
  /** label → the version it points to, with its number. */
  label_versions?: Record<string, { id: string; number: number }>
}

/** versionDrift (agentview.go): the runs of a version that reported
 * another manifest than the version registered. */
export interface ManifestDrift {
  drift: boolean
  runs_checked: number
  runs_drifted: number
  /** The oldest drifted run read; null when none drifted. */
  since: string | null
  last_run_id?: string
  manifest_hash?: string
}

/** registry.AgentVersion. */
export interface AgentVersion {
  id: string
  agent: string
  number: number
  build: string
  build_digest: string
  manifest_hash: string
  content_hash: string
  labels: string[] | null
  created_at: string
}

export interface StoredManifest {
  manifest_hash: string
  agent: string
  source: string
  first_seen: string
  current_manifest_hash: string
  manifest: Record<string, unknown>
}

// ── Meta, pricing, auth ─────────────────────────────────────────────

export interface Principal {
  /** operator: a Console session. key: an API key. local: `weftbase dev`
   * answering its own machine without a credential. */
  kind: "key" | "operator" | "local"
  id: string
  key_kind?: "sk" | "rk" | "pk" | "wk"
  scope: { project: string; env: "test" | "live"; tenant: string }
  all_tenants: boolean
}

/** metaDoc: GET /v1/meta. */
export interface Meta {
  weft_version: string
  server_version: string
  capabilities: string[]
  /** What this server cannot do, and why. */
  capabilities_off?: { name: string; reason: string }[]
  principal: Principal
  ingest?: {
    /** Services that reported records lost on the way here. */
    dropped: { service: string; records: number; last_heard?: string }[]
    /** Producers whose rows this server did not store, and why. */
    skipped?: {
      service: string
      weft_version: string
      reason: "older format" | "newer format" | "out of bounds"
      rows: number
      last_heard: string
    }[]
    accepted: number
    refused: number
    last_error?: string
    last_at?: string
  }
  pricing: {
    source: "default" | "file" | "option"
    path?: string
    dated: string
    models: number
  }
  db: { kind: string; path?: string; size?: number }
  interrupted_after_ms: number
  content: {
    ingest: string
    latest: { run_id: string; mark: string; note: string; fix?: string } | null
    error?: string
  }
  /** A Go duration ("720h"), or null: everything is kept. */
  retention: string | null
  manifest_check: {
    source: string
    agents: number
    checked: number
    stale: string[]
    error?: string
  } | null
  pid?: number
}

/** PricingTable: GET /v1/settings/pricing. USD per 1M tokens. */
export interface PricingTable {
  source: string
  path?: string
  dated: string
  note?: string
  models: {
    provider?: string
    model_glob: string
    input: number
    output: number
    cached_input?: number
    cache_write?: number
    reasoning?: number
  }[]
}

export interface SignInResponse {
  operator: string
  expires_at: string
}

// ── Live stream frames (SSE) ────────────────────────────────────────

/** `event: run`: a run row changed. */
export interface RunFrame {
  run: RunRow
}

/** `event: record`: one weft record as ingested. */
export interface RecordFrame {
  run_id: string
  session_id?: string
  namespace?: string
  public_id?: string
  kind: "event" | "delta" | "messages"
  pos: number
  time: string
  trace_id?: string
  span_id?: string
  event: WeftEvent
  attrs?: Record<string, unknown>
}

/** `event: attempt`: one try inside a model call. */
export interface AttemptFrame {
  run_id: string
  session_id?: string
  namespace?: string
  public_id?: string
  step: number
  attempt: number
  layer?: string
  status: "ok" | "error"
  error_type?: string
  provider?: string
  model?: string
  start: string
  end: string
  wait_ms?: number
  retry_after_ms?: number
  trace_id?: string
  span_id?: string
}

/** `event: session`: something of the session was stored that no run
 * frame tells of (a call that ended, a wait, a dropped message, an
 * interrupt, a compaction). Only on the streams of one session. */
export interface SessionFrame extends SessionRef {
  /** The turn that changed; absent when it is the session itself. */
  turn_key?: string
}

export type StreamFrame =
  | { type: "run"; id: string; data: RunFrame }
  | { type: "record"; id: string; data: RecordFrame }
  | { type: "attempt"; id: string; data: AttemptFrame }
  | { type: "session"; id: string; data: SessionFrame }
  | { type: "backfill_error"; id: string; data: Record<string, unknown> }

// ── Inventory: agents and tools (agentview.go) ──────────────────────

/** windowStats: an agent's top-level runs over a window, by
 * status. failure_rate = failed / (succeeded + failed). */
export interface AgentStats {
  since: string
  until: string
  runs: number
  succeeded: number
  failed: number
  cancelled: number
  waiting: number
  failure_rate: number | null
  /** Its sessions' turns; null: it has none. */
  turns: StatsTurns | null
  last_run_id?: string
  last_run_at?: string
}

/** One row of GET /v1/agents?include=summary. `registered` false: the
 * agent was only seen in runs (a subagent, a trace); its registry
 * fields are then empty. */
export interface AgentSummary extends Agent {
  registered: boolean
  summary: {
    /** The newest version (agv_…) and its number; "" and 0 when none. */
    version: string
    number: number
    model: ModelInfo
    tools: number
    subagents: number
    needs_approval: number
    stats: AgentStats
  }
}

/** GET /v1/agents?include=summary. */
export interface AgentsSummary {
  agents: AgentSummary[]
  totals: { agents: number; tools: number }
}

export interface ManifestTool {
  name: string
  description: string
  needs_approval: boolean
  /** The agent this tool hands off to. */
  subagent?: string
  timeout?: string
}

/** The limits a version's manifest sets; absent keys are not set. */
export interface ManifestLimits {
  max_steps?: number
  parallelism?: number
  timeout?: string
  max_result_bytes?: number
  max_model_retries?: number
  detect_loops?: number
  strict_input?: boolean
  stop_when?: string[]
  max_input_tokens?: number
  max_output_tokens?: number
}

/** What changed against the previous version (also the body of
 * GET /v1/agents/{name}/versions/{a}/diff/{b}). */
export interface VersionChanges {
  from: string
  to: string
  same_manifest: boolean
  build_changed: boolean
  model_changed: { from: ModelInfo; to: ModelInfo } | null
  instructions_changed: boolean
  tools_added: string[] | null
  tools_removed: string[] | null
  /** A tool both versions have, and the fields that differ. */
  tools_changed: { name: string; fields: string[] }[] | null
  limits_changed: { field: string; from: unknown; to: unknown }[] | null
}

/** A version as GET /v1/agents/{name} returns it. */
export interface VersionDetail extends AgentVersion {
  manifest_drift?: ManifestDrift
  /** null when the registered manifest could not be read. */
  manifest: {
    model: ModelInfo
    instructions: { present: boolean; length: number }
    tools: ManifestTool[] | null
    subagents: string[] | null
    limits: ManifestLimits
  } | null
  /** null for the first version. */
  changes: VersionChanges | null
}

/** GET /v1/agents/{name}. */
export interface AgentDetail extends Agent {
  model: ModelInfo
  newest: VersionDetail | null
  by_label: Record<string, VersionDetail>
  /** Newest first. */
  version_list: VersionDetail[]
  stats: AgentStats
}

/** One tool of GET /v1/tools: every agent version that has it. */
export interface ToolRow {
  name: string
  description: string
  needs_approval: boolean
  subagent?: string
  agents: {
    agent: string
    versions: {
      id: string
      number: number
      labels: string[] | null
      needs_approval: boolean
    }[]
  }[]
  /** null: not called and not refused in the window. */
  stats: {
    /** The calls that ran. */
    calls: number
    failed_calls: number
    /** Cut off, or their answer was lost: in calls alone. */
    unknown_calls?: number
    failure_rate: number | null
    /** The calls refused, those that never ran included. */
    denied: number
    duration_ms: Percentiles | null
  } | null
}

export interface ToolsDoc {
  tools: ToolRow[]
  since: string
  until: string
}

// ── Stats by=total (stats.go) ───────────────────────────────────────

/** The runs and turns that started in a bucket, or in the whole window,
 * by status, and what their calls spent. failure_rate = failed /
 * (succeeded + failed): cancelled runs are not failures. */
export interface OutcomeBucket extends CostFields {
  t: string
  runs: number
  /** Admitted, no worker has started them. */
  queued: number
  succeeded: number
  failed: number
  cancelled: number
  waiting: number
  running: number
  interrupted: number
  failure_rate: number | null
  turns: StatsTurns | null
  input_tokens: number
  output_tokens: number
  /** by=total: approvals that lapsed with nobody deciding, and that a
   * person refused, by when that happened. */
  approvals_expired?: number
  approvals_denied?: number
  duration_ms: Percentiles | null
}

/** GET /v1/stats?by=total. */
export interface StatsTotal {
  by: "total"
  since: string
  until: string
  buckets: number
  bucket_ms: number
  bucket_starts: string[]
  total: OutcomeBucket
  series: OutcomeBucket[]
  /** The runs are the window's newest only. */
  capped?: boolean
  /** The turns are of the window's newest sessions only. */
  turns_capped?: boolean
}

// ── The outbox stream (GET /v1/events) ──────────────────────────────

/** One outbox event. `data` depends on `type`. */
export interface OutboxEvent {
  seq: number
  id: string
  type: string
  resource_kind: string
  resource_id: string
  actor?: Actor
  data?: Record<string, unknown>
  created_at: string
}

// ── Compare (GET /v1/diff) ──────────────────────────────────────────

/** diffSide (diff.go): one run's step, reduced to the compared columns. */
export interface DiffSide {
  /** The step's own status. */
  status: StepDoc["status"]
  system_hash: string
  system: string | null
  /** args: canonical JSON (sorted keys). */
  tool_calls: { name: string; args: unknown }[]
  tool_results: {
    call_id: string
    name: string
    content: string
    is_error: boolean
  }[]
  /** null: no record of the step holds its assistant message. */
  text: string | null
  usage: Usage
  /** subagent, waiting, error, compaction, … */
  marks: string[]
  holes: Hole[]
}

/** The columns a diff row can name in changes / unknown / differs. */
export type DiffColumn =
  "system" | "tool_calls" | "tool_results" | "text" | "usage" | "missing"

/** diffRow: one aligned step. a_step / b_step are each side's own
 * ordinal (null when that side has no step here). */
export interface DiffRow {
  step: number
  a_step: number | null
  b_step: number | null
  /** A source step the replaying side did not re-run: nothing compared. */
  kept: boolean
  kept_by?: "a" | "b"
  changed: boolean
  a: DiffSide | null
  b: DiffSide | null
  changes: DiffColumn[]
  /** Columns that could not be compared (a side did not record them). */
  unknown: DiffColumn[]
  /** Columns that differ without counting as a change. */
  differs: DiffColumn[]
}

/** diffDoc: GET /v1/diff?a=&b=. */
export interface DiffDoc {
  a: { run_id: string; steps: number; status: string }
  b: { run_id: string; steps: number; status: string }
  aligned: {
    replay: "a" | "b" | "both"
    source: string
    a_from: number
    b_from: number
  } | null
  steps: DiffRow[]
  summary: {
    changed_steps: number[]
    first_changed: number | null
    kept: number
  }
  holes: Hole[]
}
