package wire

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFrameStream(t *testing.T) {
	var buf bytes.Buffer
	run, _ := NewFrame(EventRun, cmdID, Command{CommandID: cmdID, Kind: KindStart, RunID: "r", Agent: "a", AgentVersion: "agv",
		Input: &Input{Prompt: "line one\nline two"}})
	ack, _ := AckFrame(Ack{CommandID: cmdID, State: AckAccepted})
	for _, f := range []Frame{{Event: EventPing}, run, ack} {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(buf.String(), "\n"); n != 3 {
		t.Fatalf("%d lines for 3 frames: %q", n, buf.String())
	}
	buf.WriteString("\n") // a blank line is skipped
	fr := NewFrameReader(&buf)
	var got []string
	for {
		f, err := fr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, f.Event)
		if f.Event == EventRun {
			var c Command
			if err := f.Decode(&c); err != nil || c.Input.Prompt != "line one\nline two" || f.ID != cmdID {
				t.Errorf("run frame = %+v (%v)", c, err)
			}
		}
	}
	if strings.Join(got, ",") != "ping,run,ack" {
		t.Errorf("frames = %v", got)
	}
}

func TestFrameStreamBounds(t *testing.T) {
	big := strings.Repeat("x", MaxFrameBytes+10) + "\n"
	if _, err := NewFrameReader(strings.NewReader(big)).Read(); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("an oversized line: %v", err)
	}
	if _, err := NewFrameReader(strings.NewReader(`{"event":"ping"`)).Read(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a frame cut by EOF: %v", err)
	}
	if _, err := NewFrameReader(strings.NewReader("not json\n")).Read(); err == nil {
		t.Error("a line that is not a frame was read")
	}
	if _, err := NewFrameReader(strings.NewReader(`{"id":"x"}` + "\n")).Read(); err == nil {
		t.Error("a frame without an event was read")
	}
	if err := WriteFrame(io.Discard, Frame{Event: EventRun, Data: []byte(`"` + strings.Repeat("x", MaxFrameBytes) + `"`)}); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("writing an oversized frame: %v", err)
	}
}

// TestAckFrameReportsWhatItCannotCarry: an ack that does not encode, or
// is over the frame limit, is an error, never an empty frame; the limit
// is WriteFrame's, to the byte.
func TestAckFrameReportsWhatItCannotCarry(t *testing.T) {
	a := Ack{CommandID: cmdID, State: AckFinished, Status: StatusParked,
		Pending: []PendingCall{{CallID: "c", Tool: "refund", Args: []byte(`{"order":4`)}}}
	if f, err := AckFrame(a); err == nil {
		t.Errorf("arguments that are not JSON made the frame %+v", f)
	}
	a.Pending = nil
	small, err := AckFrame(a)
	if err != nil {
		t.Fatal(err)
	}
	var line bytes.Buffer
	if err := WriteFrame(&line, small); err != nil {
		t.Fatal(err)
	}
	room := MaxFrameBytes - (line.Len() - 1) - len(`,"error":""`)
	a.Error = strings.Repeat("x", room)
	f, err := AckFrame(a)
	if err != nil {
		t.Fatalf("a frame of exactly the limit: %v", err)
	}
	line.Reset()
	if err := WriteFrame(&line, f); err != nil || line.Len() != MaxFrameBytes+1 {
		t.Errorf("writing it: %v, %d bytes", err, line.Len())
	}
	if _, err := NewFrameReader(&line).Read(); err != nil {
		t.Errorf("reading it: %v", err)
	}
	a.Error += "x"
	if _, err := AckFrame(a); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("one byte over: %v", err)
	}
}
