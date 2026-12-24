// Package sessions is the system of record for runs (and, later,
// sessions over weft's thread store): the run ledger.
//
// Every run carries the AgentVersion it was admitted on and how that
// version was chosen (resolved_via: label:<l>, latest, pin), and the
// tenant of the credential that started it. Admit resolves the version,
// writes the ledger row, enqueues the start item and emits run.queued
// in one transaction. The worker hub reports what happens next through
// the methods a worker.RunSink needs (Prepare, Unstartable, Expired,
// Undispatched, Started, Finished, Rejected, Lost), each in the transaction that also completes the
// queue item; every status change writes its event in that transaction.
//
// The ledger's timers (OnTimer, fired by the scheduler role from the
// queue's timer table) enforce its Policy: a run still queued with no
// worker after QueueTTL fails worker_lost; a parked run whose approval
// expiry passes is resumed with its pending calls denied; a parked run
// past MaxPinAge is migrated to the agent's prod version (or cancelled
// version_retired when there is none).
//
// Reads (Get, List, ByID, Queued, the approval reads) under a
// project-level scope see every tenant of its project and env, as the
// events stream does for a project-level principal; under a tenant's
// scope they see that tenant only. Writes act within the caller's own
// tenant.
package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weftbase/client/ulid"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/queue"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/tenant"
)

// Run statuses.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusParked    = "parked"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Terminal reports whether a status is an end.
func Terminal(status string) bool {
	return status == StatusSucceeded || status == StatusFailed || status == StatusCancelled
}

// Errors.
var (
	// ErrFinished: the run already ended (cancel → 409
	// already_finished).
	ErrFinished = errors.New("sessions: the run has finished")
	// ErrNotParked: a resume of a run that is not parked (409
	// not_parked).
	ErrNotParked = errors.New("sessions: the run is not parked")
	// ErrAlreadyResumed: a parked run that was resumed already: a cancel
	// or a resume goes to its resume (409 already_resumed).
	ErrAlreadyResumed = errors.New("sessions: the parked run was resumed already")
	// ErrNotRunning: steer of a run that is not running (409
	// not_running).
	ErrNotRunning = errors.New("sessions: the run is not running")
	// ErrSessionBusy: a turn of a session whose previous turn is queued,
	// running or waiting on a person (409 session_busy).
	ErrSessionBusy = errors.New("sessions: the session has a turn in progress")
	// ErrNotSupported: a verb that has not landed (steer).
	ErrNotSupported = errors.New("sessions: not supported yet")
	// ErrInvalid: a malformed request (400).
	ErrInvalid = errors.New("sessions: invalid request")
	// ErrInvalidSteer: a steer that is not user messages (400
	// invalid_steer).
	ErrInvalidSteer = errors.New("sessions: invalid steer")
)

// Timer kinds the ledger schedules (queue.Timer.Kind; Ref is the run).
const (
	TimerQueueTTL       = "run.queue_ttl"
	TimerApprovalExpiry = "run.approval_expiry"
	TimerMaxPinAge      = "run.max_pin_age"
)

// ViaMigrate is the resolved_via of a resume that runs on the version a
// parked run was migrated to (its maximum pin age passed).
const ViaMigrate = "migrate"

// Policy is the ledger's time limits.
type Policy struct {
	// QueueTTL: a run still queued, never dispatched, this long after
	// admission fails worker_lost. 0: DefaultQueueTTL;
	// negative: never.
	QueueTTL time.Duration
	// ApprovalExpiry: a parked run not resumed this long after it
	// parked is resumed with every pending call denied ("approval
	// expired"). 0: never.
	ApprovalExpiry time.Duration
	// MaxPinAge: a parked run not resumed this long after it parked is
	// migrated to the agent's prod version (prod, else the newest), or
	// canceled version_retired when it has none. 0:
	// DefaultMaxPinAge; negative: never.
	MaxPinAge time.Duration
	// AgentApprovalExpiry overrides ApprovalExpiry for the runs of the
	// named agents.
	AgentApprovalExpiry map[string]time.Duration
}

// Policy defaults.
const (
	DefaultQueueTTL  = 24 * time.Hour
	DefaultMaxPinAge = 30 * 24 * time.Hour
)

func (p Policy) withDefaults() Policy {
	if p.QueueTTL == 0 {
		p.QueueTTL = DefaultQueueTTL
	}
	if p.MaxPinAge == 0 {
		p.MaxPinAge = DefaultMaxPinAge
	}
	return p
}

// ErrWorkerLost is the error a run gets when its worker stopped
// answering before it finished.
const ErrWorkerLost = "worker_lost"

// Usage is a run's token usage.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Run is one ledger row.
type Run struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id"`
	// ChainID is the first run of the park-and-resume chain the run
	// belongs to (its own id when it resumes nothing).
	ChainID         string             `json:"chain_id"`
	Agent           string             `json:"agent"`
	AgentVersion    string             `json:"agent_version"`
	ResolvedVia     string             `json:"resolved_via"`
	Status          string             `json:"status"`
	Input           *wire.Input        `json:"input,omitempty"`
	Metadata        map[string]string  `json:"metadata,omitempty"`
	ResumeOf        string             `json:"resume_of,omitempty"`
	ResumedBy       string             `json:"resumed_by,omitempty"`
	MigratedTo      string             `json:"migrated_to,omitempty"`
	Pending         []wire.PendingCall `json:"pending,omitempty"`
	Error           string             `json:"error,omitempty"`
	CancelCause     string             `json:"cancel_cause,omitempty"`
	CancelRequested bool               `json:"cancel_requested,omitempty"`
	Usage           Usage              `json:"usage"`
	CreatedAt       time.Time          `json:"created_at"`
	StartedAt       *time.Time         `json:"started_at,omitempty"`
	ParkedAt        *time.Time         `json:"parked_at,omitempty"`
	PinExpiredAt    *time.Time         `json:"pin_expired_at,omitempty"`
	FinishedAt      *time.Time         `json:"finished_at,omitempty"`
	UpdatedAt       time.Time          `json:"-"` // when the ledger last changed the run
	// ApprovalsExpireAt is when the calls the run parked on expire; nil
	// when they do not. Each of its approvals has it (Approval.ExpiresAt).
	ApprovalsExpireAt *time.Time `json:"-"`

	sessionID  string
	turn       int
	queueItem  string
	commandID  string
	worker     string
	checkpoint json.RawMessage
	decisions  []wire.Decision
}

// NeverRan reports whether the ledger knows that the run ended before
// anything of it ran: no worker was ever given it, or the worker it was
// given to answered that it did not run it. A run handed to a worker that
// was canceled or lost before the worker reported its start may have run:
// false.
func (r Run) NeverRan() bool {
	if !Terminal(r.Status) || r.StartedAt != nil {
		return false
	}
	return r.commandID == "" || r.Status == StatusFailed && !r.Lost()
}

// Lost reports whether the run failed because its worker stopped
// answering, or because none took it: its records may stop anywhere.
func (r Run) Lost() bool {
	return r.Status == StatusFailed && strings.HasPrefix(r.Error, ErrWorkerLost)
}

// LastHeard is when a worker was last heard of about the run, as its trace
// has it: an end the ledger gave it later, a lost worker's or that of a
// run that waited, is not from there. Without a worker it is UpdatedAt.
func (r Run) LastHeard() time.Time {
	switch {
	case r.ParkedAt != nil:
		return *r.ParkedAt
	case r.Lost() && r.StartedAt != nil:
		return *r.StartedAt
	}
	return r.UpdatedAt
}

// lastHeard is LastHeard in SQL.
const lastHeard = `COALESCE(parked_at, CASE WHEN status = 'failed' AND substr(error, 1, 11) = '` + ErrWorkerLost + `' THEN started_at END, updated_at)`

// Canceler delivers a cancel to whoever holds a running run (the
// worker hub; the kernel wires it).
type Canceler interface {
	CancelRun(ctx context.Context, s tenant.Scope, runID, cause string) error
}

// Steerer delivers a steer to whoever holds a running run (the worker
// hub; the kernel wires it).
type Steerer interface {
	SteerRun(ctx context.Context, s tenant.Scope, runID string, messages []json.RawMessage) error
}

// Ledger is the run ledger.
type Ledger struct {
	db       store.Runner
	log      *events.Log
	reg      *registry.Registry
	q        *queue.Queue
	now      func() time.Time
	policy   Policy
	canceler Canceler
	steerer  Steerer
}

// Option configures a Ledger.
type Option func(*Ledger)

// Clock sets the time source (tests).
func Clock(now func() time.Time) Option { return func(l *Ledger) { l.now = now } }

// WithPolicy sets the ledger's time limits.
func WithPolicy(p Policy) Option { return func(l *Ledger) { l.policy = p } }

// New returns the ledger.
func New(db store.Runner, log *events.Log, reg *registry.Registry, q *queue.Queue, opts ...Option) *Ledger {
	l := &Ledger{db: db, log: log, reg: reg, q: q, now: time.Now}
	for _, o := range opts {
		o(l)
	}
	l.policy = l.policy.withDefaults()
	return l
}

// SetCanceler wires the cancel path to running runs (before serving).
func (l *Ledger) SetCanceler(c Canceler) { l.canceler = c }

// SetSteerer wires the steer path to running runs (before serving).
func (l *Ledger) SetSteerer(st Steerer) { l.steerer = st }

// Policy is the ledger's time limits, defaults applied.
func (l *Ledger) Policy() Policy { return l.policy }

const tsFormat = "2006-01-02T15:04:05.000000000Z"

func (l *Ledger) ts() string { return l.now().UTC().Format(tsFormat) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(tsFormat, s)
	return t
}

// AdmitRequest starts a run.
type AdmitRequest struct {
	Agent string `json:"agent"`
	// Version selects the version: "label:<l>", "agv_…", or "" (the
	// prod label, else the newest version).
	Version  string            `json:"version,omitempty"`
	Input    wire.Input        `json:"input"`
	Metadata map[string]string `json:"metadata,omitempty"`
	// SessionID makes the run the next turn of that session: the
	// ledger stamps weft.session.id and the turn number on the run's
	// metadata. The input is the caller's: the ledger keeps no
	// transcript. A session whose previous turn the ledger holds queued,
	// running or parked (not resumed) is ErrSessionBusy, checked in the
	// admitting transaction.
	SessionID string `json:"session_id,omitempty"`
	// TraceTurn is the highest turn of the session the trace store
	// holds (the caller reads it; turns an app ran itself are only
	// there). The new turn is one more than the highest of it and the
	// ledger's own, so a deleted turn's number is never reused.
	TraceTurn int `json:"-"`
	// Priority orders the start among queued runs.
	Priority int `json:"priority,omitempty"`
}

// itemPayload is a queue item's payload.
type itemPayload struct {
	RunID string `json:"run_id"`
}

// Admit resolves the version, writes the run (queued), enqueues its
// start and emits run.queued, in one transaction.
func (l *Ledger) Admit(ctx context.Context, s tenant.Scope, actor events.Actor, req AdmitRequest) (Run, error) {
	if s.IsZero() {
		return Run{}, tenant.ErrZeroScope
	}
	if req.Agent == "" {
		return Run{}, fmt.Errorf("%w: a run needs an agent", ErrInvalid)
	}
	if req.Input.Prompt == "" && len(req.Input.Messages) == 0 {
		return Run{}, fmt.Errorf("%w: a run needs input.prompt or input.messages", ErrInvalid)
	}
	if _, ok := req.Metadata[metaSessionNamespace]; ok {
		return Run{}, fmt.Errorf("%w: the metadata key %s is reserved: a run started here is a turn of the server's own sessions, which have no namespace; leave the key out",
			ErrInvalid, metaSessionNamespace)
	}
	if id := cmp.Or(req.SessionID, req.Metadata[MetaSessionID]); len(id) > maxSessionIDBytes {
		return Run{}, fmt.Errorf("%w: a session id of %d bytes: the trace store keeps none over %d, and the session could not go on", ErrInvalid, len(id), maxSessionIDBytes)
	}
	var run Run
	err := l.db.InTx(ctx, func(tx store.Tx) error {
		v, via, err := l.reg.Resolve(tx, s, req.Agent, req.Version)
		if err != nil {
			return err
		}
		in := req.Input
		turn, sessionID := 0, req.SessionID
		if sessionID == "" {
			// A caller that names the session in the metadata itself
			// (weft.session.id, and its own weft.turn) keeps its numbers;
			// the ledger records the session so its runs are the
			// session's (listed, deleted with it).
			sessionID = req.Metadata[MetaSessionID]
			turn, _ = strconv.Atoi(req.Metadata[MetaTurn])
		}
		if req.SessionID != "" {
			if err := l.sessionIdle(tx, s, req.SessionID); err != nil {
				return err
			}
			last, err := l.lastTurn(tx, s, req.SessionID)
			if err != nil {
				return err
			}
			turn = max(last, req.TraceTurn) + 1
			md := map[string]string{}
			for k, val := range req.Metadata {
				md[k] = val
			}
			md[MetaSessionID], md[MetaTurn] = req.SessionID, strconv.Itoa(turn)
			req.Metadata = md
		}
		id := "run_" + ulid.New()
		run = Run{ID: id, ChainID: id, TenantID: s.Tenant(), Agent: v.Agent, AgentVersion: v.ID, ResolvedVia: via,
			Status: StatusQueued, Input: &in, Metadata: req.Metadata, sessionID: sessionID, turn: turn}
		return l.insert(tx, s, actor, &run, queue.KindRun, req.Priority)
	})
	return run, err
}

// maxSessionIDBytes is the longest session id weft and the trace store
// (obsdb.MaxSessionIDBytes) keep.
const maxSessionIDBytes = 128

func (l *Ledger) insert(tx store.Tx, s tenant.Scope, actor events.Actor, run *Run, kind string, priority int) error {
	now := l.ts()
	run.CreatedAt = parseTS(now)
	input, _ := json.Marshal(run.Input)
	meta, _ := json.Marshal(run.Metadata)
	dec, _ := json.Marshal(run.decisions)
	payload, _ := json.Marshal(itemPayload{RunID: run.ID})
	item, err := l.q.Enqueue(tx, s, queue.Item{Kind: kind, Route: run.AgentVersion, Priority: priority, Payload: payload})
	if err != nil {
		return err
	}
	run.queueItem = item
	_, err = store.Exec(tx, `INSERT INTO runs (id, project_id, env, tenant_id, agent, agent_version, resolved_via, status, input, metadata,
		resume_of, resumed_by, decisions, checkpoint, pending, command_id, worker, error, cancel_cause, cancel_requested,
		input_tokens, output_tokens, created_at, updated_at, queue_item, chain_id, session_id, turn)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, '', '', '', '', '', '', 0, 0, 0, ?, ?, ?, ?, ?, ?)`,
		run.ID, s.Project(), s.Env(), s.Tenant(), run.Agent, run.AgentVersion, run.ResolvedVia, run.Status,
		string(input), string(meta), run.ResumeOf, string(dec), now, now, item, run.ChainID, run.sessionID, run.turn)
	if err != nil {
		return fmt.Errorf("sessions: insert run: %w", err)
	}
	if l.policy.QueueTTL > 0 {
		if _, err := l.q.At(tx, s, queue.Timer{Kind: TimerQueueTTL, Ref: run.ID, DueAt: l.now().Add(l.policy.QueueTTL)}); err != nil {
			return err
		}
	}
	return l.emit(tx, s, actor, events.RunQueued, *run, nil)
}

// VersionRef is how a document names an AgentVersion: its id, its
// number and the labels it holds (an event's, when it was written).
type VersionRef struct {
	ID     string   `json:"id"`
	Number int      `json:"number"`
	Labels []string `json:"labels"`
}

// versionRef names a version in tx (its id alone when the registry no
// longer has it).
func (l *Ledger) versionRef(tx store.Tx, s tenant.Scope, id string) (VersionRef, error) {
	ref := VersionRef{ID: id, Labels: []string{}}
	v, err := l.reg.LookupLabeled(tx, s, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return ref, nil
	case err != nil:
		return ref, err
	}
	ref.Number = v.Number
	if v.Labels != nil {
		ref.Labels = v.Labels
	}
	return ref, nil
}

func (l *Ledger) emit(tx store.Tx, s tenant.Scope, actor events.Actor, typ string, run Run, extra map[string]any) error {
	ref, err := l.versionRef(tx, s, run.AgentVersion)
	if err != nil {
		return err
	}
	data := map[string]any{"run_id": run.ID, "chain_run_id": run.chain(), "agent": run.Agent,
		"agent_version": ref, "resolved_via": run.ResolvedVia, "status": run.Status}
	if run.ResumeOf != "" {
		data["resume_of"] = run.ResumeOf
	}
	if run.sessionID != "" {
		// A session page hears its queued turn end (cancelled, failed by
		// the queue time-to-live) without a trace to tell it.
		data["session_id"] = run.sessionID
	}
	for k, v := range extra {
		data[k] = v
	}
	_, err = l.log.Emit(tx, s, events.Event{Type: typ, ResourceKind: "run", ResourceID: run.ID, Actor: actor}, data)
	return err
}

// chain is the first run of the chain the run belongs to: the run a
// park-and-resume chain started with (the run itself when it resumes
// nothing). A page that shows the logical run matches events by it.
func (r Run) chain() string {
	if r.ChainID != "" {
		return r.ChainID
	}
	return r.ID
}

// within is the WHERE fragment (with its arguments) that holds a read
// to s: its project and env, and its tenant unless s is project-level
// — a project-level principal reads every tenant, as the events stream
// lets it. col prefixes the columns ("" or "r.").
func within(s tenant.Scope, col string) (string, []any) {
	if s.ProjectLevel() {
		return col + `project_id = ? AND ` + col + `env = ?`, []any{s.Project(), s.Env()}
	}
	return col + `project_id = ? AND ` + col + `env = ? AND ` + col + `tenant_id = ?`, []any{s.Project(), s.Env(), s.Tenant()}
}

// exact is the WHERE fragment that holds a write to s's own tenant.
func exact(s tenant.Scope) (string, []any) {
	return `project_id = ? AND env = ? AND tenant_id = ?`, []any{s.Project(), s.Env(), s.Tenant()}
}

// ItemRunID reads the run id of a queue item's payload.
func ItemRunID(payload json.RawMessage) (string, error) {
	var p itemPayload
	if err := json.Unmarshal(payload, &p); err != nil || p.RunID == "" {
		return "", fmt.Errorf("sessions: queue item payload %s names no run", payload)
	}
	return p.RunID, nil
}

const selectRun = `SELECT id, tenant_id, agent, agent_version, resolved_via, status, input, metadata, resume_of, resumed_by,
	decisions, checkpoint, pending, command_id, worker, error, cancel_cause, cancel_requested, input_tokens, output_tokens,
	created_at, started_at, finished_at, queue_item, parked_at, migrated_to, pin_expired_at, chain_id, session_id, turn, updated_at,
	approvals_expire_at FROM runs`

func scanRun(r interface{ Scan(...any) error }) (Run, error) {
	var run Run
	var input, meta, dec, checkpoint, pending, created, updated string
	var started, finished, parked, pinExpired, expire *string
	err := r.Scan(&run.ID, &run.TenantID, &run.Agent, &run.AgentVersion, &run.ResolvedVia, &run.Status, &input, &meta,
		&run.ResumeOf, &run.ResumedBy, &dec, &checkpoint, &pending, &run.commandID, &run.worker, &run.Error, &run.CancelCause,
		&run.CancelRequested, &run.Usage.InputTokens, &run.Usage.OutputTokens, &created, &started, &finished,
		&run.queueItem, &parked, &run.MigratedTo, &pinExpired, &run.ChainID, &run.sessionID, &run.turn, &updated, &expire)
	if err != nil {
		return Run{}, store.NotFound(err)
	}
	_ = json.Unmarshal([]byte(input), &run.Input)
	_ = json.Unmarshal([]byte(meta), &run.Metadata)
	_ = json.Unmarshal([]byte(dec), &run.decisions)
	_ = json.Unmarshal([]byte(pending), &run.Pending)
	if checkpoint != "" {
		run.checkpoint = json.RawMessage(checkpoint)
	}
	run.CreatedAt, run.UpdatedAt = parseTS(created), parseTS(updated)
	run.StartedAt, run.FinishedAt, run.ParkedAt, run.PinExpiredAt = tsPtr(started), tsPtr(finished), tsPtr(parked), tsPtr(pinExpired)
	run.ApprovalsExpireAt = tsPtr(expire)
	return run, nil
}

func tsPtr(s *string) *time.Time {
	if s == nil {
		return nil
	}
	t := parseTS(*s)
	return &t
}

// get reads one run of s's own tenant (what a write acts on).
func (l *Ledger) get(tx store.Tx, s tenant.Scope, id string) (Run, error) {
	where, args := exact(s)
	run, err := scanRun(store.QueryRow(tx, selectRun+` WHERE id = ? AND `+where, append([]any{id}, args...)...))
	if err != nil {
		return Run{}, fmt.Errorf("run %s: %w", id, err)
	}
	return run, nil
}

// locate reads one run s can act on — its own tenant's, or under a
// project-level scope any tenant's — with the scope a write of it runs
// under: the run's own tenant (s.Within), so its events, queue item and
// timers stay that tenant's while the actor names the caller. Another
// tenant's run is store.ErrNotFound for a tenant's scope.
func (l *Ledger) locate(tx store.Tx, s tenant.Scope, id string) (Run, tenant.Scope, error) {
	where, args := within(s, "")
	run, err := scanRun(store.QueryRow(tx, selectRun+` WHERE id = ? AND `+where, append([]any{id}, args...)...))
	if err != nil {
		return Run{}, tenant.Scope{}, fmt.Errorf("run %s: %w", id, err)
	}
	rs, err := s.Within(run.TenantID)
	if err != nil {
		return Run{}, tenant.Scope{}, fmt.Errorf("run %s: %w", id, store.ErrNotFound)
	}
	return run, rs, nil
}

// Get reads one run s can read (every tenant's under a project-level
// scope); another tenant's run is store.ErrNotFound.
func (l *Ledger) Get(ctx context.Context, s tenant.Scope, id string) (Run, error) {
	if s.IsZero() {
		return Run{}, tenant.ErrZeroScope
	}
	var run Run
	err := l.db.Read(ctx, func(tx store.Tx) error {
		where, args := within(s, "")
		var err error
		if run, err = scanRun(store.QueryRow(tx, selectRun+` WHERE id = ? AND `+where, append([]any{id}, args...)...)); err != nil {
			return fmt.Errorf("run %s: %w", id, err)
		}
		return nil
	})
	return run, err
}

// List reads the scope's newest runs.
func (l *Ledger) List(ctx context.Context, s tenant.Scope, limit int) ([]Run, error) {
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []Run
	err := l.db.Read(ctx, func(tx store.Tx) error {
		where, args := within(s, "")
		rows, err := store.Query(tx, selectRun+` WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, limit)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			run, err := scanRun(rows)
			if err != nil {
				return err
			}
			out = append(out, run)
		}
		return rows.Err()
	})
	return out, err
}

// resumable refuses a resume (or a cancel) of a run that is not an open
// park.
func resumable(parked Run) error {
	switch {
	case parked.Status != StatusParked:
		return fmt.Errorf("%w: run %s is %s", ErrNotParked, parked.ID, parked.Status)
	case parked.ResumedBy != "":
		return fmt.Errorf("%w: run %s was resumed by %s", ErrAlreadyResumed, parked.ID, parked.ResumedBy)
	}
	return nil
}

// resume admits the run that continues parked: on its pin, or on the
// version it was migrated to. A parked run resumes once its approvals
// are decided (Decide), or by the ledger's own timers; there is no
// other door.
func (l *Ledger) resume(tx store.Tx, s tenant.Scope, actor events.Actor, parked Run, decisions []wire.Decision) (Run, error) {
	if err := resumable(parked); err != nil {
		return Run{}, err
	}
	version, via := parked.AgentVersion, registry.ViaPin
	if parked.MigratedTo != "" {
		version, via = parked.MigratedTo, ViaMigrate
	}
	run := Run{ID: "run_" + ulid.New(), ChainID: parked.chain(), TenantID: s.Tenant(), Agent: parked.Agent, AgentVersion: version,
		ResolvedVia: via, Status: StatusQueued, Metadata: parked.Metadata, ResumeOf: parked.ID, decisions: decisions,
		sessionID: parked.sessionID, turn: parked.turn}
	if _, err := store.Exec(tx, `UPDATE runs SET resumed_by = ?, updated_at = ? WHERE id = ?`, run.ID, l.ts(), parked.ID); err != nil {
		return Run{}, err
	}
	return run, l.insert(tx, s, actor, &run, queue.KindResume, 0)
}

// Cancel cancels a run with cause "user". A queued or parked run ends
// cancelled at once (run.cancelled); a running run is marked
// cancel_requested and the cancel goes to its worker after the commit,
// which reports the end. A finished run is ErrFinished; a parked run
// that was resumed is ErrAlreadyResumed (cancel its resume). A
// project-level scope cancels any tenant's run, under that tenant.
func (l *Ledger) Cancel(ctx context.Context, s tenant.Scope, actor events.Actor, runID, reason string) (Run, error) {
	if s.IsZero() {
		return Run{}, tenant.ErrZeroScope
	}
	var run Run
	var deliver bool
	caller := s
	err := l.db.InTx(ctx, func(tx store.Tx) error {
		var err error
		if run, s, err = l.locate(tx, caller, runID); err != nil {
			return err
		}
		switch {
		case Terminal(run.Status):
			return fmt.Errorf("%w: run %s is %s", ErrFinished, runID, run.Status)
		case run.Status == StatusParked && run.ResumedBy != "":
			return fmt.Errorf("%w: run %s was resumed by %s; cancel that run", ErrAlreadyResumed, runID, run.ResumedBy)
		case run.Status == StatusRunning:
			if run.CancelRequested {
				return nil
			}
			run.CancelRequested, run.CancelCause, run.Error, deliver = true, wire.CauseUser, reason, true
			_, err := store.Exec(tx, `UPDATE runs SET cancel_requested = 1, cancel_cause = ?, error = ?, updated_at = ? WHERE id = ?`,
				wire.CauseUser, reason, l.ts(), runID)
			return err
		}
		// A queued run already handed to a worker (accepted, not yet
		// started) is ended here and the cancel still goes to it.
		deliver = run.Status == StatusQueued && run.commandID != ""
		if run.Status == StatusQueued && run.queueItem != "" {
			if _, err := l.q.Cancel(tx, s, run.queueItem, StatusCancelled); err != nil {
				return err
			}
		}
		return l.end(tx, s, actor, &run, wire.Ack{Status: wire.StatusCanceled, Cause: wire.CauseUser, Error: reason})
	})
	if err == nil && deliver && l.canceler != nil {
		if cerr := l.canceler.CancelRun(ctx, s, runID, wire.CauseUser); cerr != nil {
			return run, fmt.Errorf("sessions: cancel recorded, delivery failed: %w", cerr)
		}
	}
	return run, err
}

// Steer delivers user messages into a running run: they are
// drained at its next drain point. Messages that are not user messages
// are ErrInvalidSteer; a run that is not running (queued, parked,
// finished, or no longer in its worker's hands) is ErrNotRunning. A
// delivered steer writes run.steered.
func (l *Ledger) Steer(ctx context.Context, s tenant.Scope, actor events.Actor, runID string, messages []json.RawMessage) error {
	if s.IsZero() {
		return tenant.ErrZeroScope
	}
	if err := (wire.Steer{CommandID: wire.NewCommandID(), RunID: runID, Messages: messages}).Validate(); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidSteer, strings.TrimPrefix(err.Error(), "wire: "))
	}
	run, err := l.Get(ctx, s, runID)
	if err != nil {
		return err
	}
	if s, err = s.Within(run.TenantID); err != nil {
		return fmt.Errorf("run %s: %w", runID, store.ErrNotFound)
	}
	if run.Status != StatusRunning || run.CancelRequested {
		return fmt.Errorf("%w: run %s is %s", ErrNotRunning, runID, run.Status)
	}
	if l.steerer == nil {
		return ErrNotSupported
	}
	if err := l.steerer.SteerRun(ctx, s, runID, messages); err != nil {
		return fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	return l.db.InTx(ctx, func(tx store.Tx) error {
		return l.emit(tx, s, actor, events.RunSteered, run, map[string]any{"messages": len(messages)})
	})
}

// Prepare is the hub's first step for a claimed item (its payload), in the
// transaction that records the dispatch: it returns the command for
// the run, or ok false when nothing is to be dispatched — the run ended
// (cancelled while queued), or it was dispatched before and its worker
// is gone (a restart, an expired lease): that run is lost, never
// re-sent (at-most-once).
func (l *Ledger) Prepare(tx store.Tx, s tenant.Scope, payload json.RawMessage, commandID, worker string) (wire.Command, bool, error) {
	runID, err := ItemRunID(payload)
	if err != nil {
		return wire.Command{}, false, err
	}
	run, err := l.get(tx, s, runID)
	if err != nil {
		return wire.Command{}, false, err
	}
	if done, err := l.over(tx, s, run); done || err != nil {
		return wire.Command{}, false, err
	}
	v, err := l.reg.Lookup(tx, s, run.AgentVersion)
	if err != nil {
		return wire.Command{}, false, fmt.Errorf("its version cannot be read: %w", err)
	}
	if _, err := store.Exec(tx, `UPDATE runs SET command_id = ?, worker = ?, updated_at = ? WHERE id = ?`,
		commandID, worker, l.ts(), runID); err != nil {
		return wire.Command{}, false, err
	}
	cmd := wire.Command{CommandID: commandID, Kind: wire.KindStart, RunID: run.ID, Agent: run.Agent, AgentVersion: run.AgentVersion,
		BuildDigest: v.BuildDigest, ManifestHash: v.ManifestHash, TenantID: run.TenantID, Input: run.Input, Metadata: run.Metadata}
	if run.ResumeOf != "" {
		parked, err := l.get(tx, s, run.ResumeOf)
		if err != nil {
			return wire.Command{}, false, fmt.Errorf("the waiting run it continues cannot be read: %w", err)
		}
		cmd.Kind, cmd.Input = wire.KindResume, nil
		cmd.Resume = &wire.Resume{ResumeOf: parked.ID, Checkpoint: parked.checkpoint, Decisions: run.decisions}
	}
	return cmd, true, nil
}

// over reports whether a claimed item has no work left: its run ended,
// or it was handed to a worker before and that worker is gone, which
// loses the run here (it may have run, so it is never sent again). False
// is a queued run no worker was ever given.
func (l *Ledger) over(tx store.Tx, s tenant.Scope, run Run) (bool, error) {
	switch {
	case run.Status == StatusRunning:
		return true, l.Lost(tx, s, run.ID, "the worker stopped answering")
	case run.Status == StatusQueued && run.commandID != "":
		return true, l.Lost(tx, s, run.ID, "dispatched before a restart; its outcome is unknown")
	}
	return run.Status != StatusQueued, nil
}

// Expired settles the run of a queue item (its payload) whose lease ran
// out, whether or not a worker serves its version: a run that was in a
// worker's hands is lost. It reports whether the item is done; false is
// a run no worker was ever given.
func (l *Ledger) Expired(tx store.Tx, s tenant.Scope, payload json.RawMessage) (done bool, err error) {
	runID, err := ItemRunID(payload)
	if err != nil {
		return false, err
	}
	run, ok, err := l.getOpt(tx, s, runID)
	if err != nil || !ok {
		return !ok, err
	}
	return l.over(tx, s, run)
}

// Unstartable ends the run of a queue item (its payload) that Prepare
// failed on for good: failed, with why. A payload that names no run, or
// one that is gone, has nothing to end.
func (l *Ledger) Unstartable(tx store.Tx, s tenant.Scope, payload json.RawMessage, why string) error {
	runID, err := ItemRunID(payload)
	if err != nil {
		return nil
	}
	run, ok, err := l.getOpt(tx, s, runID)
	if err != nil || !ok {
		return err
	}
	if done, err := l.over(tx, s, run); done || err != nil {
		return err
	}
	return l.end(tx, s, events.System, &run, wire.Ack{Status: wire.StatusFailed, Error: run.neverRan("not started: " + why)})
}

// neverRan is why, the error of a run that ended before it began. A
// resume's says that the decided calls did not run: whoever approved
// them must know.
func (r Run) neverRan(why string) string {
	if r.ResumeOf != "" {
		why += " (none of the decided calls ran)"
	}
	return why
}

// Undispatched clears a run's dispatch when its worker handed the
// command back unrun (busy) and its item is back in the queue: the next
// claim dispatches it afresh. The queue time-to-live leaves a run alone
// while it is on its way to a worker, and its timer fires once, so a run
// that comes back past it ends here.
func (l *Ledger) Undispatched(tx store.Tx, s tenant.Scope, runID string) error {
	run, ok, err := l.getOpt(tx, s, runID)
	if err != nil || !ok || run.Status != StatusQueued {
		return err
	}
	if _, err := store.Exec(tx, `UPDATE runs SET command_id = '', worker = '', updated_at = ? WHERE id = ?`, l.ts(), runID); err != nil {
		return err
	}
	if ttl := l.policy.QueueTTL; ttl <= 0 || l.now().Before(run.CreatedAt.Add(ttl)) {
		return nil
	}
	return l.queueTTL(tx, s, runID)
}

// Started marks a run running (run.started). A run already past
// queued is left alone.
func (l *Ledger) Started(tx store.Tx, s tenant.Scope, runID string) error {
	run, err := l.get(tx, s, runID)
	if err != nil || run.Status != StatusQueued {
		return err
	}
	now := l.ts()
	if _, err := store.Exec(tx, `UPDATE runs SET status = ?, started_at = ?, updated_at = ? WHERE id = ?`,
		StatusRunning, now, now, runID); err != nil {
		return err
	}
	run.Status = StatusRunning
	return l.emit(tx, s, events.Actor{Kind: "worker", ID: run.worker}, events.RunStarted, run, nil)
}

// Finished records a run's end from its worker's finished ack:
// succeeded (run.finished), failed (run.failed), cancelled
// (run.cancelled), parked (run.parked, with the pending calls and the
// checkpoint its resume is sent). A park that no decision could end is
// recorded as failed. A run that ended already is left alone: the first
// end wins.
func (l *Ledger) Finished(tx store.Tx, s tenant.Scope, runID string, ack wire.Ack) error {
	run, err := l.get(tx, s, runID)
	if err != nil || Terminal(run.Status) || run.Status == StatusParked {
		return err
	}
	if ack.Status == wire.StatusParked {
		if why := undecidable(ack.Pending); why != "" {
			ack = wire.Ack{Status: wire.StatusFailed, Error: "the run stopped to wait for a decision that nobody can make: " + why, Usage: ack.Usage}
		}
	}
	return l.end(tx, s, events.Actor{Kind: "worker", ID: run.worker}, &run, ack)
}

// undecidable is why no decisions could resume a run parked on pending
// ("" when they can). A decision names its call by id, and weft refuses
// a resume unless every waiting call is named exactly once.
func undecidable(pending []wire.PendingCall) string {
	if len(pending) == 0 {
		return "it names no waiting call"
	}
	seen := map[string]bool{}
	for _, p := range pending {
		if p.CallID == "" {
			return fmt.Sprintf("a waiting call of the tool %q has no id", p.Tool)
		}
		if seen[p.CallID] {
			return fmt.Sprintf("two waiting calls share the id %q", p.CallID)
		}
		seen[p.CallID] = true
	}
	return ""
}

// Rejected fails a run its worker refused before running it.
func (l *Ledger) Rejected(tx store.Tx, s tenant.Scope, runID, reason string) error {
	run, err := l.get(tx, s, runID)
	if err != nil {
		return err
	}
	return l.Finished(tx, s, runID, wire.Ack{Status: wire.StatusFailed, Error: run.neverRan("rejected: " + reason)})
}

// Lost fails a run whose worker stopped answering (error worker_lost).
func (l *Ledger) Lost(tx store.Tx, s tenant.Scope, runID, why string) error {
	run, err := l.get(tx, s, runID)
	if err != nil || Terminal(run.Status) || run.Status == StatusParked {
		return err
	}
	return l.end(tx, s, events.System, &run, wire.Ack{Status: wire.StatusFailed, Error: ErrWorkerLost + ": " + why})
}

func (l *Ledger) end(tx store.Tx, s tenant.Scope, actor events.Actor, run *Run, ack wire.Ack) error {
	typ, status := events.RunFailed, StatusFailed
	switch ack.Status {
	case wire.StatusSucceeded:
		typ, status = events.RunFinished, StatusSucceeded
	case wire.StatusCanceled:
		typ, status = events.RunCancelled, StatusCancelled
	case wire.StatusParked:
		typ, status = events.RunParked, StatusParked
	}
	cause := run.CancelCause
	if status == StatusCancelled {
		cause = cmp.Or(ack.Cause, cause)
		ack.Error = cmp.Or(ack.Error, run.Error) // the reason Cancel was given
	}
	pending, _ := json.Marshal(ack.Pending)
	if len(ack.Pending) == 0 {
		pending = nil
	}
	var u Usage
	if ack.Usage != nil {
		u = Usage{InputTokens: ack.Usage.InputTokens, OutputTokens: ack.Usage.OutputTokens}
	}
	now := l.ts()
	var finished, parked, expire any = now, nil, nil
	if status == StatusParked {
		finished, parked = nil, now
		if d := l.policy.approvalExpiry(run.Agent); d > 0 {
			expire = parseTS(now).Add(d).Format(tsFormat)
		}
	}
	if _, err := store.Exec(tx, `UPDATE runs SET status = ?, error = ?, cancel_cause = ?, pending = ?, checkpoint = ?,
		input_tokens = ?, output_tokens = ?, finished_at = ?, parked_at = COALESCE(?, parked_at),
		approvals_expire_at = COALESCE(?, approvals_expire_at), updated_at = ? WHERE id = ?`,
		status, ack.Error, cause, string(pending), string(ack.Checkpoint), u.InputTokens, u.OutputTokens, finished, parked, expire, now, run.ID); err != nil {
		return err
	}
	if status == StatusParked {
		if err := l.parkTimers(tx, s, run.ID, run.Agent, parseTS(now)); err != nil {
			return err
		}
		if err := l.request(tx, s, *run, ack.Pending); err != nil {
			return err
		}
	} else if run.Status == StatusParked {
		// A parked run that ends (cancelled) takes its open approvals
		// with it. They keep the reason a person gave, else the cause.
		reason := cause
		if cause == wire.CauseUser {
			reason = cmp.Or(ack.Error, cause)
		}
		if err := l.cancelApprovals(tx, s, actor, *run, cause, reason); err != nil {
			return err
		}
	}
	run.Status, run.Error, run.CancelCause, run.Pending, run.Usage = status, ack.Error, cause, ack.Pending, u
	extra := map[string]any{}
	if ack.Error != "" {
		extra["error"] = ack.Error
	}
	if status == StatusCancelled {
		extra["cancel_cause"] = cause
	}
	if status == StatusParked {
		ids := make([]string, len(ack.Pending))
		for i, p := range ack.Pending {
			ids[i] = p.CallID
		}
		extra["pending"] = ids
	}
	return l.emit(tx, s, actor, typ, *run, extra)
}

// scanRuns scans every row of a selectRun query.
func scanRuns(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}, add func(Run)) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return err
		}
		add(run)
	}
	return rows.Err()
}

// placeholders is "?, ?, …" for n values.
func placeholders(n int) string { return "?" + strings.Repeat(", ?", n-1) }

// ByID reads the runs among ids s can read, and every run of their
// chains (a parked run, its resumes), by id: the ledger's side of a page
// of runs the trace store listed, its chains included, in one read. Ids
// it does not hold are absent.
func (l *Ledger) ByID(ctx context.Context, s tenant.Scope, ids []string) (map[string]Run, error) {
	out := map[string]Run{}
	if len(ids) == 0 {
		return out, nil
	}
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	err := l.db.Read(ctx, func(tx store.Tx) error {
		for chunk := range slices.Chunk(ids, 200) {
			q, args := byID(s, chunk)
			rows, err := store.Query(tx, q, args...)
			if err != nil {
				return err
			}
			if err := scanRuns(rows, func(r Run) { out[r.ID] = r }); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// byID is ByID's query. The unary plus keeps a read to the ids: by
// the scope's own index it is one of every run of the project.
func byID(s tenant.Scope, ids []string) (string, []any) {
	byIDs, args := within(s, "+")
	inner, scope := within(s, "")
	some := make([]any, len(ids))
	for i, id := range ids {
		some[i] = id
	}
	in := `id IN (` + placeholders(len(ids)) + `)`
	return selectRun + ` WHERE ` + byIDs + ` AND id IN (SELECT id FROM runs WHERE ` + in + ` UNION SELECT id FROM runs WHERE ` + inner + ` AND chain_id IN
		(SELECT chain_id FROM runs WHERE ` + byIDs + ` AND ` + in + ` AND chain_id <> ''))`, slices.Concat(args, some, scope, scope, some)
}

// AdmittedQuery pages the runs the ledger took in (Admitted).
type AdmittedQuery struct {
	// Unstarted keeps only the runs no worker started: those that wait for
	// one, and those that failed or were cancelled before one had them.
	Unstarted bool
	Status    string            // "" every one
	Agent     string            // "" every agent
	SessionID string            // "" every run
	Meta      map[string]string // the metadata has all of these
	// Resumes keeps the resumes too; without it only the runs
	// that resume nothing (a resume's chain is listed by its first run).
	Resumes bool
	// Before / BeforeID is the cursor (created_at, id): the runs after
	// that one in the page order. Oldest turns the order around (oldest
	// first; the cursor then reads the runs after it). End is the last
	// created_at a page reads (zero: it reads on).
	Before   time.Time
	BeforeID string
	End      time.Time
	Oldest   bool
	// Since / Until bound created_at (zero: none), [Since, Until).
	Since, Until time.Time
	// Kept leaves out the runs whose chain was over, and last heard of
	// (Run.LastHeard), before it (zero: none).
	Kept  time.Time
	Limit int // default 100
}

// Admitted is a run by its place in the page order.
type Admitted struct {
	ID        string
	CreatedAt time.Time
	Started   bool // by a worker
}

// Admitted pages the runs s can read, newest first. unstarted is every one
// no worker started that the query matches, the cursor and End aside.
func (l *Ledger) Admitted(ctx context.Context, s tenant.Scope, q AdmittedQuery) (runs []Admitted, unstarted int, err error) {
	if s.IsZero() {
		return nil, 0, tenant.ErrZeroScope
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}
	where, args := within(s, "")
	add := func(cond string, vals ...any) { where, args = where+" AND "+cond, append(args, vals...) }
	if q.Status != "" {
		add(`status = ?`, q.Status)
	}
	if q.Agent != "" {
		add(`agent = ?`, q.Agent)
	}
	if q.SessionID != "" {
		add(`session_id = ?`, q.SessionID)
	}
	for k, v := range q.Meta {
		add(hasMeta, k, v)
	}
	if !q.Resumes {
		add(`resume_of = ''`)
	}
	if !q.Since.IsZero() {
		add(`created_at >= ?`, q.Since.UTC().Format(tsFormat))
	}
	if !q.Until.IsZero() {
		add(`created_at < ?`, q.Until.UTC().Format(tsFormat))
	}
	if !q.Kept.IsZero() {
		at := q.Kept.UTC().Format(tsFormat)
		add(`(`+lastHeard+` >= ? OR status IN ('queued', 'running') OR status = 'parked' AND (resumed_by = '' OR EXISTS (
			SELECT 1 FROM runs AS c WHERE c.project_id = runs.project_id AND c.env = runs.env AND c.chain_id = runs.chain_id
			AND (`+lastHeard+` >= ? OR status IN ('queued', 'running') OR status = 'parked' AND resumed_by = ''))))`, at, at)
	}
	const noWorker = ` AND started_at IS NULL AND status IN ('queued', 'failed', 'cancelled')`
	counted, cargs := where+noWorker, slices.Clone(args)
	if q.Unstarted {
		where += noWorker
	} else if q.Status == "" { // every one, by the index that has them by time
		add(`status IN (?, ?, ?, ?, ?, ?)`, StatusQueued, StatusRunning, StatusParked, StatusSucceeded, StatusFailed, StatusCancelled)
	}
	order, after, until := ` ORDER BY created_at DESC, id DESC`, "<", ">="
	if q.Oldest {
		order, after, until = ` ORDER BY created_at, id`, ">", "<="
	}
	if at := q.Before.UTC().Format(tsFormat); !q.Before.IsZero() && q.BeforeID != "" {
		add(`(created_at `+after+` ? OR created_at = ? AND id `+after+` ?)`, at, at, q.BeforeID)
	} else if !q.Before.IsZero() {
		add(`created_at `+after+` ?`, at)
	}
	if !q.End.IsZero() {
		add(`created_at `+until+` ?`, q.End.UTC().Format(tsFormat))
	}
	err = l.db.Read(ctx, func(tx store.Tx) error {
		if err := store.QueryRow(tx, `SELECT COUNT(*) FROM runs WHERE `+counted, cargs...).Scan(&unstarted); err != nil {
			return err
		}
		rows, err := store.Query(tx, `SELECT id, created_at, started_at IS NOT NULL FROM runs WHERE `+where+order+` LIMIT ?`, append(args, q.Limit)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r Admitted
			var at string
			if err := rows.Scan(&r.ID, &at, &r.Started); err != nil {
				return err
			}
			r.CreatedAt = parseTS(at)
			runs = append(runs, r)
		}
		return rows.Err()
	})
	return runs, unstarted, err
}

// ErrActive: a delete of a run that is queued, running or waiting on a
// person (409 run_active): cancel it first.
var ErrActive = errors.New("sessions: the run is still active")

// active reports whether the platform still has the run in hand.
func active(r Run) bool {
	return r.Status == StatusQueued || r.Status == StatusRunning || (r.Status == StatusParked && r.ResumedBy == "")
}

// Owners reads which tenant holds each of ids in s's project and env,
// whatever s's tenant: what lets a caller refuse to touch a run another
// tenant owns where the trace store cannot tell (it is not
// tenant-scoped yet). Ids the ledger does not hold are absent.
func (l *Ledger) Owners(ctx context.Context, s tenant.Scope, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	err := l.db.Read(ctx, func(tx store.Tx) error {
		for len(ids) > 0 {
			n := min(len(ids), 200)
			args := []any{s.Project(), s.Env()}
			for _, id := range ids[:n] {
				args = append(args, id)
			}
			rows, err := store.Query(tx, `SELECT id, tenant_id FROM runs WHERE project_id = ? AND env = ? AND id IN (`+placeholders(n)+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id, t string
				if err := rows.Scan(&id, &t); err != nil {
					_ = rows.Close()
					return err
				}
				out[id] = t
			}
			if err := rows.Close(); err != nil {
				return err
			}
			ids = ids[n:]
		}
		return nil
	})
	return out, err
}

// Delete is the authoritative half of deleting a logical run: in one
// transaction it refuses (ErrActive, nothing deleted) when a run of the
// chains traced belongs to is one the ledger still has in hand — queued,
// running, or parked and not resumed — else removes the ones it holds
// with their approval records and writes one audited run.deleted naming
// every id (the trace store's own runs included: a delete of a run only
// the trace store knows is audited too). The chains are read here, so a
// resume that a decision queued meanwhile is seen. The caller deletes
// the trace store's rows of ids after it; a retry of a half-done delete
// finds nothing here and is harmless. ids are traced and the chains'
// other runs; runs and approvals count what went from the ledger.
func (l *Ledger) Delete(ctx context.Context, s tenant.Scope, actor events.Actor, traced []string) (ids []string, runs, approvals int, err error) {
	if s.IsZero() {
		return nil, 0, 0, tenant.ErrZeroScope
	}
	if len(traced) == 0 {
		return nil, 0, 0, nil
	}
	err = l.db.InTx(ctx, func(tx store.Tx) error {
		ids, runs, approvals = append([]string{}, traced...), 0, 0
		var held []Run
		seen := map[string]bool{}
		for _, id := range traced {
			run, rs, err := l.locate(tx, s, id)
			if errors.Is(err, store.ErrNotFound) || err == nil && seen[run.ID] {
				continue
			}
			if err != nil {
				return err
			}
			where, args := exact(rs)
			rows, err := store.Query(tx, selectRun+` WHERE (id = ? OR chain_id = ?) AND `+where+` ORDER BY created_at, id`, append([]any{run.chain(), run.chain()}, args...)...)
			if err != nil {
				return err
			}
			if err := scanRuns(rows, func(r Run) {
				seen[r.ID] = true
				held = append(held, r)
				if !slices.Contains(ids, r.ID) {
					ids = append(ids, r.ID)
				}
			}); err != nil {
				return err
			}
		}
		var err error
		if runs, approvals, err = l.deleteRuns(tx, s, held); err != nil {
			return err
		}
		// The audit goes under the runs' own tenant (a chain is one
		// tenant's); a run only the trace store knows, under the caller's.
		es := s
		if len(held) > 0 {
			if es, err = s.Within(held[0].TenantID); err != nil {
				return err
			}
		}
		data := map[string]any{"run_ids": ids, "ledger_runs": runs, "approvals": approvals}
		for _, h := range held {
			if h.sessionID != "" {
				data["session_id"] = h.sessionID
			}
		}
		_, err = l.log.Emit(tx, es, events.Event{Type: events.RunDeleted, ResourceKind: "run", ResourceID: ids[0], Actor: actor, Audited: true}, data)
		return err
	})
	return ids, runs, approvals, err
}

// deleteRuns refuses when one of runs is active, else deletes them with
// their approvals, each under its own tenant (s may act for it).
func (l *Ledger) deleteRuns(tx store.Tx, s tenant.Scope, runs []Run) (n, approvals int, err error) {
	for _, run := range runs {
		if active(run) {
			return 0, 0, fmt.Errorf("%w: run %s is %s", ErrActive, run.ID, run.Status)
		}
	}
	for _, run := range runs {
		rs, err := s.Within(run.TenantID)
		if err != nil {
			return 0, 0, err
		}
		where, args := exact(rs)
		res, err := store.Exec(tx, `DELETE FROM approvals WHERE run_id = ? AND `+where, append([]any{run.ID}, args...)...)
		if err != nil {
			return 0, 0, err
		}
		k, _ := res.RowsAffected()
		approvals += int(k)
		if _, err := store.Exec(tx, `DELETE FROM runs WHERE id = ? AND `+where, append([]any{run.ID}, args...)...); err != nil {
			return 0, 0, err
		}
	}
	return len(runs), approvals, nil
}

// DeleteSession is the authoritative half of deleting a session: in one
// transaction it refuses (ErrActive) while a run of the session is in
// the platform's hands, else removes every ledger run of the session
// (the queued ones no trace names included) with their approvals, and
// writes one audited session.deleted naming them and traced (the runs
// the trace store holds of it). A turn admitted after it commits is a
// new turn of a new conversation. It returns every run id deleted.
func (l *Ledger) DeleteSession(ctx context.Context, s tenant.Scope, actor events.Actor, sessionID string, traced []string) (ids []string, runs, approvals int, err error) {
	if s.IsZero() {
		return nil, 0, 0, tenant.ErrZeroScope
	}
	err = l.db.InTx(ctx, func(tx store.Tx) error {
		ids = append([]string{}, traced...)
		seen := map[string]bool{}
		for _, id := range ids {
			seen[id] = true
		}
		where, args := within(s, "")
		rows, err := store.Query(tx, selectRun+` WHERE `+where+` AND session_id = ? ORDER BY created_at, id`, append(args, sessionID)...)
		if err != nil {
			return err
		}
		var held []Run
		if err := scanRuns(rows, func(r Run) { held = append(held, r) }); err != nil {
			return err
		}
		for _, r := range held {
			if !seen[r.ID] {
				ids = append(ids, r.ID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		if runs, approvals, err = l.deleteRuns(tx, s, held); err != nil {
			return err
		}
		// The audit under the session's own tenant (its runs'); a
		// session only the trace store knows, under the caller's.
		es := s
		if len(held) > 0 {
			if es, err = s.Within(held[0].TenantID); err != nil {
				return err
			}
		}
		_, err = l.log.Emit(tx, es, events.Event{Type: events.SessionDeleted, ResourceKind: "session", ResourceID: sessionID, Actor: actor, Audited: true},
			map[string]any{"session_id": sessionID, "run_ids": ids, "ledger_runs": runs, "approvals": approvals})
		return err
	})
	return ids, runs, approvals, err
}

// TraceSessionDeleted writes the audited session.deleted of a session
// the ledger holds nothing of and the trace store deleted: one an app
// keeps itself, in a namespace of its own, or one with no run.
func (l *Ledger) TraceSessionDeleted(ctx context.Context, s tenant.Scope, actor events.Actor, namespace, sessionID string, runIDs []string) error {
	if s.IsZero() {
		return tenant.ErrZeroScope
	}
	return l.db.InTx(ctx, func(tx store.Tx) error {
		_, err := l.log.Emit(tx, s, events.Event{Type: events.SessionDeleted, ResourceKind: "session", ResourceID: sessionID, Actor: actor, Audited: true},
			map[string]any{"session_id": sessionID, "namespace": namespace, "run_ids": append([]string{}, runIDs...), "ledger_runs": 0, "approvals": 0})
		return err
	})
}

// The run metadata keys that make a run a session's turn (weft's own).
const (
	MetaSessionID = "weft.session.id"
	MetaTurn      = "weft.turn"
)

// metaSessionNamespace is weft's key for the namespace of a session an
// app keeps itself. The ledger's sessions are the empty namespace, so
// Admit refuses a run that carries it.
const metaSessionNamespace = "weft.session.namespace"

// sessionIdle refuses (ErrSessionBusy) a turn of a session the ledger
// holds a run of that is queued, running, or parked and not resumed.
func (l *Ledger) sessionIdle(tx store.Tx, s tenant.Scope, sessionID string) error {
	where, args := exact(s)
	var id, status string
	err := store.QueryRow(tx, `SELECT id, status FROM runs WHERE `+where+` AND session_id = ?
		AND (status IN (?, ?) OR (status = ? AND resumed_by = '')) ORDER BY created_at DESC LIMIT 1`,
		append(args, sessionID, StatusQueued, StatusRunning, StatusParked)...).Scan(&id, &status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	word := status
	if status == StatusParked {
		word = "waiting on a person"
	}
	return fmt.Errorf("%w: session %s: its run %s is %s; a new turn starts when it has ended", ErrSessionBusy, sessionID, id, word)
}

// lastTurn is the highest turn the ledger holds of the session (0 for
// none).
func (l *Ledger) lastTurn(tx store.Tx, s tenant.Scope, sessionID string) (int, error) {
	where, args := exact(s)
	var n int
	err := store.QueryRow(tx, `SELECT COALESCE(MAX(turn), 0) FROM runs WHERE `+where+` AND session_id = ?`, append(args, sessionID)...).Scan(&n)
	return n, err
}

// SessionLast is the newest run of the session the ledger holds (s's own
// tenant) once the skip newest are passed over, ok false when there is
// none: what the next turn's history waits on.
func (l *Ledger) SessionLast(ctx context.Context, s tenant.Scope, sessionID string, skip int) (run Run, ok bool, err error) {
	if s.IsZero() {
		return Run{}, false, tenant.ErrZeroScope
	}
	err = l.db.Read(ctx, func(tx store.Tx) error {
		where, args := exact(s)
		run, err = scanRun(store.QueryRow(tx, selectRun+` WHERE `+where+` AND session_id = ? ORDER BY created_at DESC, id DESC LIMIT 1 OFFSET ?`,
			append(args, sessionID, skip)...))
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		ok = err == nil
		return err
	})
	return run, ok, err
}

// SessionRuns are the ids of the session's runs the ledger holds (s's
// own tenant), oldest first: every one, a queued run no trace names
// yet included.
func (l *Ledger) SessionRuns(ctx context.Context, s tenant.Scope, sessionID string) ([]string, error) {
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	var out []string
	err := l.db.Read(ctx, func(tx store.Tx) error {
		where, args := exact(s)
		rows, err := store.Query(tx, `SELECT id FROM runs WHERE `+where+` AND session_id = ? ORDER BY created_at, id`, append(args, sessionID)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, err
}

// DispatchedToBuild reports, for each of runIDs, whether the run — or,
// for a subagent child (an id "<parent>/<step>/<call>"), the root run
// it descends from — is a run the ledger dispatched to a worker of the
// build with that digest: its AgentVersion's build is digest, and it
// was handed to a worker (a command was sent, or it started). What
// OTLP ingest checks a worker key's records against: a build's key
// writes its own runs' records only. One read for the batch; s's
// project and env, every tenant (a worker serves them all).
func (l *Ledger) DispatchedToBuild(ctx context.Context, s tenant.Scope, digest string, runIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(runIDs))
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	roots := map[string]bool{}
	for _, id := range runIDs {
		out[id] = false
		roots[RootRunID(id)] = true
	}
	if len(roots) == 0 || digest == "" {
		return out, nil
	}
	ids := make([]string, 0, len(roots))
	for id := range roots {
		ids = append(ids, id)
	}
	ok := map[string]bool{}
	err := l.db.Read(ctx, func(tx store.Tx) error {
		for len(ids) > 0 {
			n := min(len(ids), 200)
			args := []any{s.Project(), s.Env(), digest}
			for _, id := range ids[:n] {
				args = append(args, id)
			}
			rows, err := store.Query(tx, `SELECT r.id FROM runs AS r JOIN agent_versions AS v ON v.id = r.agent_version
				WHERE r.project_id = ? AND r.env = ? AND v.build_digest = ? AND (r.command_id <> '' OR r.started_at IS NOT NULL)
				AND r.id IN (`+placeholders(n)+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return err
				}
				ok[id] = true
			}
			if err := rows.Close(); err != nil {
				return err
			}
			ids = ids[n:]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range runIDs {
		out[id] = ok[RootRunID(id)]
	}
	return out, nil
}

// RootRunID is the run a run id descends from: weft names a subagent
// child "<parent>/<step>/<call>" (and a child's resume
// "<parent>/resume/<call>"), so the root is the id up to its first '/'.
func RootRunID(id string) string {
	if i := strings.IndexByte(id, '/'); i > 0 {
		return id[:i]
	}
	return id
}

// hasMeta is that a run's metadata has a key with a value.
const hasMeta = `EXISTS (SELECT 1 FROM json_each(metadata) WHERE json_each.key = ? AND json_each.value = ?)`

// SessionQuery keeps the runs of one agent ("" any) whose metadata holds
// every pair, and of their sessions those with a run in hand or one last
// heard of (Run.LastHeard) since Since.
type SessionQuery struct {
	Agent string
	Meta  map[string]string
	Since time.Time
}

// Sessions are the sessions of the runs q keeps (s can read), each with
// when the ledger last changed one of those runs.
func (l *Ledger) Sessions(ctx context.Context, s tenant.Scope, q SessionQuery) (map[string]time.Time, error) {
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	out := map[string]time.Time{}
	err := l.db.Read(ctx, func(tx store.Tx) error {
		where, args := within(s, "")
		if q.Agent != "" {
			where, args = where+` AND agent = ?`, append(args, q.Agent)
		}
		for k, v := range q.Meta {
			where += ` AND ` + hasMeta
			args = append(args, k, v)
		}
		rows, err := store.Query(tx, `SELECT session_id, MAX(updated_at) FROM runs WHERE `+where+` AND session_id <> ''
			GROUP BY session_id HAVING MAX(`+lastHeard+`) >= ? OR MAX(status IN ('queued', 'running') OR status = 'parked' AND resumed_by = '')`,
			append(args, q.Since.UTC().Format(tsFormat))...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, at string
			if err := rows.Scan(&id, &at); err != nil {
				return err
			}
			out[id] = parseTS(at)
		}
		return rows.Err()
	})
	return out, err
}

// RunsOf are the sessions' runs the ledger holds (s can read), oldest
// first.
func (l *Ledger) RunsOf(ctx context.Context, s tenant.Scope, sessionIDs []string) ([]Run, error) {
	if s.IsZero() {
		return nil, tenant.ErrZeroScope
	}
	var out []Run
	err := l.db.Read(ctx, func(tx store.Tx) error {
		for ids := range slices.Chunk(sessionIDs, 200) {
			sql, args := runsOf(s, ids)
			rows, err := store.Query(tx, sql, args...)
			if err != nil {
				return err
			}
			if err := scanRuns(rows, func(r Run) { out = append(out, r) }); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// runsOf is RunsOf's query. <> ” is what lets it read runs_session, a
// partial index.
func runsOf(s tenant.Scope, sessionIDs []string) (string, []any) {
	where, args := within(s, "")
	for _, id := range sessionIDs {
		args = append(args, id)
	}
	return selectRun + ` WHERE ` + where + ` AND session_id <> '' AND session_id IN (` + placeholders(len(sessionIDs)) + `) ORDER BY created_at, id`, args
}

// Over are those of the runs, whoever's, whose chain has ended: what the
// retention of the traces asks of runs whose trace stops at a wait. A run
// the ledger does not hold is not one.
func (l *Ledger) Over(ctx context.Context, ids []string) (over []string, err error) {
	err = l.db.Read(ctx, func(tx store.Tx) error {
		for chunk := range slices.Chunk(ids, 200) {
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			rows, err := store.Query(tx, `SELECT id FROM runs AS r WHERE id IN (`+placeholders(len(chunk))+`) AND NOT EXISTS (
				SELECT 1 FROM runs AS o WHERE o.project_id = r.project_id AND o.env = r.env AND o.chain_id = r.chain_id
				AND (o.status IN ('queued', 'running') OR o.status = 'parked' AND o.resumed_by = ''))`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return err
				}
				over = append(over, id)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		return nil
	})
	return over, err
}
