package v1

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/obsdb"
)

// conversationDoc is GET /v1/sessions/{id}/conversation: the session as
// a person reads it, one entry per turn in the order they began. Paged
// by turn: limit (20, at most 100), offset and tail.
type conversationDoc struct {
	sessionHead
	turnCursor
	Turns []conversationTurn `json:"turns"`
	// SkippedTurns are the turn numbers missing between the page's
	// turns, and ahead of its first.
	SkippedTurns []skippedTurn `json:"skipped_turns"`
	// SessionMarks are the session's marks filed under no turn: the same
	// on every page.
	SessionMarks []sessionEntry `json:"session_marks"`
	// MarksCapped: there are more marks than one answer reads.
	MarksCapped bool `json:"marks_capped,omitempty"`
}

// skippedTurn is a range of turn numbers, Turn to To, no turn has.
type skippedTurn struct {
	Turn   int    `json:"turn"`
	To     int    `json:"to"`
	Reason string `json:"reason"` // not_recorded, or forked: SessionID, the fork's origin, has them
	Note   string `json:"note"`
	// SessionID is the session that has them, absent when none is known to.
	SessionID string `json:"session_id,omitempty"`
}

type conversationTurn struct {
	turnRow
	// Input is the user's message; InputKnown false when it was not
	// recorded (content off, a dropped message): Input is then the
	// prompt preview, or empty.
	Input      string `json:"input"`
	InputKnown bool   `json:"input_known"`
	// Reply is the final assistant text; null while there is none (the
	// turn failed, waits, or still runs).
	Reply *string `json:"reply"`
	// ApprovalsOutcome: as on a run row (pending, expired, denied,
	// approved), when the turn waited on a person.
	ApprovalsOutcome string `json:"approvals_outcome,omitempty"`
	DurationMS       int64  `json:"duration_ms"`
	WaitingMS        int64  `json:"waiting_ms"`
	ToolCalls        int    `json:"tool_calls"`
	// Marks are the session's records filed under the turn, as the
	// timeline has them.
	Marks []sessionEntry `json:"marks"`
}

// conversationMarkCap bounds the marks one conversation answer reads.
const conversationMarkCap = 2000

// serveSessionConversation is GET /v1/sessions/{id}/conversation.
func (s *Server) serveSessionConversation(w http.ResponseWriter, r *http.Request, id string) {
	p, ok := s.readTurns(w, r, id, 20, 100)
	if !ok {
		return
	}
	doc := conversationDoc{sessionHead: p.head, turnCursor: p.cursor, Turns: make([]conversationTurn, len(p.turns)),
		SessionMarks: []sessionEntry{}}
	var before *obsdb.Turn
	if p.cursor.Offset > 0 && len(p.turns) > 0 {
		prev, err := s.db.Turns(r.Context(), obsdb.TurnQuery{Session: p.row.Key(), Offset: p.cursor.Offset - 1, Limit: 1})
		if err != nil {
			dbError(w, r, "session", id, err)
			return
		}
		before = &prev.Turns[0]
	}
	origin, err := s.originOf(r.Context(), p.row)
	if err != nil {
		dbError(w, r, "session", id, err)
		return
	}
	doc.SkippedTurns = skippedTurns(before, p.turns, origin)
	var runs, first []string
	for _, t := range p.turns {
		for k, run := range t.Runs {
			if runs = append(runs, run.ID); k == 0 {
				first = append(first, run.ID)
			}
		}
	}
	said, err := s.db.Transcripts(r.Context(), runs, first)
	if err != nil {
		dbError(w, r, "session", id, err)
		return
	}
	at := make(map[string]int, len(p.turns))
	for i, t := range p.turns {
		at[t.Key], doc.Turns[i] = i, s.conversationTurn(p, i, said)
	}
	if er, ok := s.db.(obsdb.SessionEventReader); ok {
		read, marks := 0, s.marksOf(p.row.Key(), p.turns)
		q := obsdb.SessionEventQuery{Session: p.row.Key(), TurnKeys: append(p.keys(), "")}
		total, err := eachEvent(r.Context(), er, q, conversationMarkCap, func(e obsdb.SessionEvent) {
			read++
			if m := marks.mark(r.Context(), e); e.TurnKey == "" {
				doc.SessionMarks = append(doc.SessionMarks, m)
			} else {
				t := &doc.Turns[at[e.TurnKey]]
				t.Marks = append(t.Marks, m)
			}
		})
		if err != nil {
			dbError(w, r, "session events", id, err)
			return
		}
		doc.MarksCapped = read < total
	}
	if p.ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// conversationTurn is the page's turn i; said are its runs' transcripts,
// the first's with its input.
func (s *Server) conversationTurn(p *turnPage, i int, said map[string][]obsdb.TranscriptBatch) conversationTurn {
	runs := p.runs[i]
	t := conversationTurn{turnRow: p.rows[i], Input: p.rows[i].PromptPreview, Marks: []sessionEntry{}}
	end := s.now()
	if t.Finished != nil {
		end = *t.Finished
	} else if t.Status == string(obsdb.TurnUnknown) || t.Status == statusInterrupted || t.Status == string(obsdb.TurnDropped) {
		end = t.LastSeen // nothing says when it ended, only when it was last heard of
	}
	t.DurationMS = max(end.Sub(t.Started).Milliseconds(), 0)
	if len(runs) == 0 {
		if in := p.ctl.ledger[p.turns[i].Key].Input; in != nil {
			t.Input, t.InputKnown = inputText(*in), true
		}
		return t
	}
	t.ApprovalsOutcome = outcomeOf(t.Waits)
	if ch := p.ctl.chain(p.cost, runs[0]); ch != nil {
		t.WaitingMS = ch.WaitingMS // from the parks: an answer may lie before its resume
	} else {
		t.WaitingMS = waitedMS(t.Waits, s.now())
	}

	// The words: the user's message from the first run's input, the
	// reply from the last run's last assistant text.
	args := map[[2]string]json.RawMessage{} // by run and call
	for k, run := range runs {
		for _, b := range said[run.ID] {
			var msgs []core.Message
			if json.Unmarshal(b.Messages, &msgs) != nil {
				continue
			}
			for _, m := range msgs {
				switch {
				case b.Input && m.Role == core.RoleUser:
					t.Input, t.InputKnown = m.Text(), true // the last user message of the input wins
				case !b.Input && m.Role == core.RoleAssistant:
					for _, part := range m.Content {
						if c, ok := part.(core.ToolCallPart); ok {
							t.ToolCalls++
							args[[2]string{run.ID, c.ID}] = c.Args
						}
					}
					if text := m.Text(); text != "" && k == len(runs)-1 {
						t.Reply = &text
					}
				}
			}
		}
	}
	for i := range t.Waits {
		h := &t.Waits[i]
		if h.Args == nil && h.HelperCallID == "" && h.RevisionOf == "" {
			if h.Args = args[[2]string{h.RunID, h.CallID}]; h.Args == nil && !slices.Contains(h.NotRecorded, partArgs) {
				h.NotRecorded = append(h.NotRecorded, partArgs)
			}
		}
	}
	if t.Status != statusSucceeded {
		t.Reply = nil // text before a failure, a park or a cancel is not the turn's answer
	}
	return t
}
