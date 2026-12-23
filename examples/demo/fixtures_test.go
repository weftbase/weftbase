package main

import (
	"encoding/json"
	"testing"
)

// Ids are numbered by first appearance, keep prefix and length, and stay
// one id over several files.
func TestFixtureIDs(t *testing.T) {
	n := numbering{seen: map[string]string{}, next: map[string]int{}}
	const run, child = "run_01MAJ0W9VVZ2PDN59XBR9AZND1", "run_01MAJ0WA6BX0M6WA462XZW7T1W"
	for _, file := range [][2]string{
		{`{"id":"` + run + `","children":["` + run + `/0/call_billing_13"],"trace":"7a7ecf59dd04700977f19da6462bdb1a"}`,
			`{"id":"run_00000000000000000000000001","children":["run_00000000000000000000000001/0/call_billing_13"],"trace":"00000000000000000000000000000001"}`},
		{`["` + child + `","` + run + `","s_agrkidykfqsf5bpim2qxwsulou#6","wt2tdhxxi3d6hkape6a5avgzxju"]`,
			`["run_00000000000000000000000002","run_00000000000000000000000001","s_aaaaaaaaaaaaaaaaaaaaaaaaab#6","waaaaaaaaaaaaaaaaaaaaaaaaab"]`},
	} {
		if got := string(n.apply([]byte(file[0]))); got != file[1] {
			t.Errorf("ids of %s\n = %s\nwant %s", file[0], got, file[1])
		}
	}
}

// The check passes over times and durations, and over nothing else.
func TestFixtureDifference(t *testing.T) {
	const file = `{"at":"2026-12-23T18:00:00.5Z","q":"since=2026-12-23T17%3A17%3A12.6Z&n=1","duration_ms":{"p50":3,"n":2},"wait_ms":null,"runs":[{"steps":2}]}`
	for taken, want := range map[string]string{
		`{"at":"2027-01-02T03:04:05Z","q":"since=2027-01-02T03%3A04%3A05Z&n=1","duration_ms":{"p50":9,"n":2},"wait_ms":null,"runs":[{"steps":2}]}`:     "",
		`{"at":"2026-12-23T18:00:00.5Z","q":"since=2026-12-23T17%3A17%3A12.6Z&n=2","duration_ms":{"p50":3,"n":2},"wait_ms":null,"runs":[{"steps":2}]}`: `.q: since=2026-12-23T17%3A17%3A12.6Z&n=1 in the file, since=2026-12-23T17%3A17%3A12.6Z&n=2 in /v1`,
		`{"at":null,"q":"since=2026-12-23T17%3A17%3A12.6Z&n=1","duration_ms":{"p50":3,"n":2},"wait_ms":null,"runs":[{"steps":2}]}`:                     `.at: 2026-12-23T18:00:00.5Z in the file, <nil> in /v1`,
		`{"at":"2026-12-23T18:00:00.5Z","q":"since=2026-12-23T17%3A17%3A12.6Z&n=1","duration_ms":{"p50":3,"n":1},"wait_ms":null,"runs":[{"steps":2}]}`: `.duration_ms.n: 2 in the file, 1 in /v1`,
		`{"at":"2026-12-23T18:00:00.5Z","q":"since=2026-12-23T17%3A17%3A12.6Z&n=1","duration_ms":{"p50":3,"n":2},"wait_ms":4,"runs":[{"steps":2}]}`:    `.wait_ms: <nil> in the file, 0 in /v1`,
		`{"at":"2026-12-23T18:00:00.5Z","q":"since=2026-12-23T17%3A17%3A12.6Z&n=1","duration_ms":{"p50":3,"n":2},"wait_ms":null,"runs":[{"turns":2}]}`: `.runs[0].steps: in the file true, in /v1 false`,
		`{"at":"2026-12-23T18:00:00.5Z","q":"since=2026-12-23T17%3A17%3A12.6Z&n=1","duration_ms":{"p50":3,"n":2},"wait_ms":null,"runs":[]}`:            `.runs: 1 in the file, 0 in /v1`,
	} {
		var a, b any
		if err := json.Unmarshal([]byte(file), &a); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(taken), &b); err != nil {
			t.Fatal(err)
		}
		if got := difference(a, b, ""); got != want {
			t.Errorf("difference = %q, want %q", got, want)
		}
	}
}

// A file with the node's key or a path of this machine is refused.
func TestFixtureOwnsNothing(t *testing.T) {
	const key, dir = "wb_sk_test_abc", "/data/xyz"
	for body, ok := range map[string]bool{
		`{"agent":"support"}`: true, `{"k":"` + key + `"}`: false, `{"path":"` + dir + `/traces.db"}`: false, `{"url":"http://127.0.0.1:7331"}`: false,
	} {
		if err := ownsNothing("f.json", []byte(body), dir, key); (err == nil) != ok {
			t.Errorf("ownsNothing(%s) = %v", body, err)
		}
	}
}
