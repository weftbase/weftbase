// Command approvals walks one weft/thread session through the approval
// flow: a gated call waits for a person, the process "restarts" (the
// session is reopened from its SQLite file), a decision arrives signed
// by an approver's key, and the conversation goes on under it. The
// session requires signed decisions, a rule its header keeps across the
// restart. Everything is offline through a scripted model.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/weftbase/weft"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weft/wefttest"
)

// approver is the demo key the "web UI" signs with; a real deployment
// takes the secret from its secret store. The session file never sees
// the key's bytes.
var approver = thread.ApproverKey{ID: "k1", Secret: []byte("example-keyring-secret-32-bytes-ok!")}

func main() {
	dir := flag.String("dir", filepath.Join(os.TempDir(), "weft-approvals-example"), "directory for the session file")
	flag.Parse()
	if err := run(os.Stdout, *dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// process is one run of the app: the session file opened, and a Worker
// that runs its sessions.
type process struct {
	st   *thread.Storage
	stop func() error
}

func startProcess(path string, def *thread.Definition) (*process, error) {
	ring, err := thread.NewKeyring(approver)
	if err != nil {
		return nil, err
	}
	// InsecureDerivedKeys is for a demo: a real app passes thread.Keys.
	st, err := thread.SQLite(path, thread.InsecureDerivedKeys(), thread.ApproverKeys(ring))
	if err != nil {
		return nil, err
	}
	w, err := thread.NewWorker(st, def)
	if err != nil {
		return nil, errors.Join(err, st.Close())
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- w.Run(ctx) }()
	return &process{st: st, stop: func() error {
		cancel()
		return errors.Join(<-ran, st.Close())
	}}, nil
}

func run(out io.Writer, dir string) error {
	ctx := context.Background()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, "sessions.db")

	// The gated tool: deploying needs a human.
	model := wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "deploy", Args: `{"env":"prod"}`}),
		wefttest.Say("Deployed. The change is live."),
	)
	agent := weft.New(model,
		weft.Name("approvals-example"),
		weft.Tool("deploy", "Deploy the service.",
			func(_ context.Context, in struct {
				Env string `json:"env"`
			}) (string, error) {
				return "deployed to " + in.Env, nil
			},
			weft.RequireApproval()),
	)
	def, err := thread.Define("approvals-example", agent, thread.RequireSignedDecisions(),
		thread.Compaction(thread.CompactionConfig{ModelWindows: map[weft.ModelInfo]int64{model.Info(): 0}})) // short: never compacted
	if err != nil {
		return err
	}

	say(out, "== a session's gated call waits for a person")
	first, err := startProcess(path, def)
	if err != nil {
		return err
	}
	key := thread.SessionKey{ID: thread.NewSessionID()}
	turnID, err := ask(ctx, out, first.st.Session(key), def)
	if err := errors.Join(err, first.stop()); err != nil {
		return err
	}

	say(out, "== the process restarts; the waiting approval survived")
	second, err := startProcess(path, def)
	if err != nil {
		return err
	}
	err = decide(ctx, out, second.st, second.st.Session(key).Turn(turnID))
	if err == nil {
		err = printAudit(ctx, out, second.st.Session(key))
	}
	return errors.Join(err, second.stop())
}

// ask starts the session and sends the request; its turn stops on the
// gated call. It returns the turn's id.
func ask(ctx context.Context, out io.Writer, s *thread.Session, def *thread.Definition) (string, error) {
	if _, err := s.Start(ctx, def); err != nil {
		return "", err
	}
	turn, err := s.Send(ctx, weft.User("Deploy to prod."))
	if err != nil {
		return "", err
	}
	res, err := turn.Wait(ctx)
	if err != nil {
		return "", err
	}
	if len(res.ToolApprovals) != 1 {
		return "", fmt.Errorf("the turn is %s, want one waiting call", res.State)
	}
	call := res.ToolApprovals[0].Call
	say(out, "waiting:", call.Name, "as", call.ID)
	return turn.ID(), nil
}

// decide answers the turn's waiting call with a signed decision and
// waits for the turn to end.
func decide(ctx context.Context, out io.Writer, st *thread.Storage, turn *thread.Turn) error {
	res, err := turn.Wait(ctx)
	if err != nil {
		return err
	}
	if len(res.ToolApprovals) != 1 {
		return fmt.Errorf("the turn is %s, want one waiting call", res.State)
	}
	waiting := res.ToolApprovals[0]
	approval := st.ToolApproval(waiting.ID)
	say(out, "unsigned refused:", errors.Is(approval.Approve(ctx), thread.ErrSignatureRequired))

	say(out, "== the UI signs a decision")
	// The signing side needs its key and the approval it was shown,
	// nothing of the store.
	signed, err := approver.Sign(waiting, weft.ApproveToolCall(waiting.Call.ID))
	if err != nil {
		return err
	}
	if err := approval.Submit(ctx, signed); err != nil {
		return err
	}
	if res, err = turn.Wait(ctx); err != nil {
		return err
	}
	say(out, "answered:", res.Run.Text())

	say(out, "== a redelivered decision is a no-op; another one comes too late")
	// The same signed bytes again (a retried webhook, say) change nothing.
	if err := approval.Submit(ctx, signed); err != nil {
		return err
	}
	say(out, "redelivered: ok")
	other, err := approver.Sign(waiting, weft.DenyToolCall(waiting.Call.ID, "changed my mind"))
	if err != nil {
		return err
	}
	say(out, "too late:", errors.Is(approval.Submit(ctx, other), thread.ErrApprovalClosed))
	return nil
}

func printAudit(ctx context.Context, out io.Writer, s *thread.Session) error {
	say(out, "== the audit trail")
	for e, err := range s.ApprovalAudit(ctx) {
		if err != nil {
			return err
		}
		switch e.Kind {
		case thread.AuditRequested:
			say(out, "requested:", e.Tool)
		case thread.AuditDecision:
			say(out, "decision:", e.Outcome, "by", e.Actor, "signed", e.Signed)
		case thread.AuditClosed:
			say(out, "closed:", e.Outcome)
		}
	}
	return nil
}

// say prints one line of the walk-through.
func say(out io.Writer, a ...any) { _, _ = fmt.Fprintln(out, a...) }
