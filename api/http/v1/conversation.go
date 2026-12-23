package v1

import (
	"encoding/json"
	"net/http"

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
	Reason string `json:"reason"` // not_recorded
	Note   string `json:"note"`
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
	// Waits are the turn's waits on a person, with the approvals and
	// who decided them (the ledger's records).
	Waits []waitDoc `json:"waits"`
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
	doc.SkippedTurns = skippedTurns(before, p.turns)
	at := make(map[string]int, len(p.turns))
	for i, t := range p.turns {
		at[t.Key] = i
		var err error
		if doc.Turns[i], err = s.conversationTurn(p, i); err != nil {
			dbError(w, r, "session", id, err)
			return
		}
	}
	if er, ok := s.db.(obsdb.SessionEventReader); ok {
		read := 0
		q := obsdb.SessionEventQuery{Session: p.row.Key(), TurnKeys: append(p.keys(), "")}
		total, err := eachEvent(r.Context(), er, q, conversationMarkCap, func(e obsdb.SessionEvent) {
			read++
			if m := markOf(e); e.TurnKey == "" {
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

func (s *Server) conversationTurn(p *turnPage, i int) (conversationTurn, error) {
	runs := p.runs[i]
	t := conversationTurn{turnRow: p.rows[i], Input: p.rows[i].PromptPreview, Waits: []waitDoc{}, Marks: []sessionEntry{}}
	if len(runs) == 0 {
		return t, nil
	}
	end := s.now()
	if t.Finished != nil {
		end = *t.Finished
	} else if t.Status == string(obsdb.TurnUnknown) || t.Status == statusInterrupted {
		end = t.LastSeen // nothing says when it ended, only when it was last heard of
	}
	t.DurationMS = max(end.Sub(t.Started).Milliseconds(), 0)
	if ch := p.ctl.chain(p.cost, runs[0]); ch != nil {
		t.Waits, t.WaitingMS, t.ApprovalsOutcome = ch.Waits, ch.WaitingMS, ch.ApprovalsOutcome
	}

	// The words: the user's message from the first run's input, the
	// reply from the last run's last assistant text.
	for k, run := range runs {
		batches, err := s.db.TranscriptBatches(p.cost.ctx, run.ID)
		if err != nil {
			return t, err
		}
		for _, b := range batches {
			if b.Input && k > 0 {
				continue
			}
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
						if _, ok := part.(core.ToolCallPart); ok {
							t.ToolCalls++
						}
					}
					if text := m.Text(); text != "" && k == len(runs)-1 {
						t.Reply = &text
					}
				}
			}
		}
	}
	if t.Status != statusSucceeded {
		t.Reply = nil // text before a failure, a park or a cancel is not the turn's answer
	}
	return t, nil
}
