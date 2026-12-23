package obsdb

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SessionKey is a session's identity: weft's session key, the namespace
// (weft.session.namespace, "" for none) and the id (weft.session.id).
// Two namespaces may hold one id: they are two sessions, and no read,
// delete or retention of one touches the other. The server's own ledger
// keeps its sessions in the empty namespace alone.
type SessionKey struct {
	Namespace, ID string
}

// IsZero reports whether k names no session (a run outside any).
func (k SessionKey) IsZero() bool { return k.ID == "" }

// String is k for a message: the id, and the namespace when it has one.
func (k SessionKey) String() string {
	if k.Namespace == "" {
		return k.ID
	}
	return k.ID + " (namespace " + k.Namespace + ")"
}

// Compare orders keys by id, then namespace: the order a session page
// breaks a tie on LastSeen by.
func (k SessionKey) Compare(o SessionKey) int {
	if c := strings.Compare(k.ID, o.ID); c != 0 {
		return c
	}
	return strings.Compare(k.Namespace, o.Namespace)
}

// TurnTrace is the trace id weft/thread gives every span of the turn
// turnID (t:<32 hex>) of session k, on any worker: the first 16 bytes
// of a SHA-256 (weft's record contract §4, "One turn, one trace").
// weft keeps its own function internal; TestTurnKeyIsWefts holds this
// one to what a real session emits. The ClickHouse schema states the
// same rule (weft_session_events_mv).
func TurnTrace(k SessionKey, turnID string) string {
	sum := sha256.Sum256([]byte("weft.turn\x00" + k.Namespace + "\x00" + k.ID + "\x00" + turnID))
	return hex.EncodeToString(sum[:16])
}

// turnKey is Weft.TurnKey's rule.
func turnKey(w Weft, traceID string) string {
	if w.SessionID != "" && w.RunID != "" && IsSessionEventKind(w.Record) {
		// A thread record names its turn as its run and has no trace.
		return TurnTrace(w.Session(), w.RunID)
	}
	return runTurnKey(w.SessionID, w.RunID, traceID, w.Turn)
}

// runTurnKey is the turn a run, a span of it or a record of it is of: a
// numbered turn is one trace, an unnumbered one its run.
func runTurnKey(session, run, trace string, turn int) string {
	switch {
	case session == "" || run == "":
		return ""
	case turn > 0 && trace != "":
		return trace
	}
	return run
}

// TurnKey names the turn of its session the run belongs to by itself,
// "" outside a session: what the store keeps on its spans and records
// (Weft.TurnKey). A resume belongs to the turn of the run it resumed,
// which Turn.Runs says and this cannot.
func (r RunRow) TurnKey() string { return runTurnKey(r.SessionID, r.ID, r.TraceID, r.Turn) }
