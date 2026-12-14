package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"strings"
	"testing"
	"time"
)

var (
	pairsScale = flag.Int("pairs-scale", 0, "inputs for TestPairsAtScale")
	pairsDB    = flag.String("pairs-db", "", "a copy of an installation's store for TestPairsOnAStore (it is migrated in place)")
)

// How long triage/cycle v2's pairs take on a copy of a real store, whole and in the windows a caller used. Off unless -pairs-db names one.
func TestPairsOnAStore(t *testing.T) {
	if *pairsDB == "" {
		t.Skip("-args -pairs-db=<a copy of a store> to time the pairs on it")
	}
	s, err := Open(*pairsDB)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, w := range []struct{ since, until string }{{"", ""}, {"2026-12-12T00:00:00.000000000Z", ""}, {"2026-12-11T00:00:00.000000000Z", "2026-12-13T00:00:00.000000000Z"}, {"2026-11-21T00:00:00.000000000Z", "2026-11-23T00:00:00.000000000Z"}} {
		t0 := time.Now()
		ps, err := s.Pairs(ctx, PairQuery{Routine: "triage/cycle", Version: 2, Since: w.since, Until: w.until})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("PAIRS_DB since=%q until=%q pairs=%d: %s", w.since, w.until, len(ps.Pairs), time.Since(t0).Round(time.Millisecond))
	}
	t0 := time.Now()
	n, err := s.PairsFor(ctx, "triage/cycle", 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("PAIRS_DB PairsFor v2=%d: %s", n, time.Since(t0).Round(time.Millisecond))
}

// How long a shadow version's pairs take at an installation's size (2026-12-14: triage/cycle's v2 had 3,361 inputs and versions and pairs
// went past the CLI's 30 s). Off unless -pairs-scale names the inputs; it times, it asserts nothing.
func TestPairsAtScale(t *testing.T) {
	n := *pairsScale
	if n < 1 {
		t.Skip("-args -pairs-scale=<inputs> to time the pairs at scale")
	}
	s, ctx := openTest(t), context.Background()
	shared := strings.Repeat("You triage one signal. ", 200)
	text := func(body string) CallText {
		h := sha256.Sum256([]byte(body))
		return CallText{Name: "task", SHA256: hex.EncodeToString(h[:]), Bytes: int64(len(body)), Text: &body, Redacted: true}
	}
	start := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		in, sh := fmt.Sprintf("in-%05d", i), fmt.Sprintf("sh-%05d", i)
		at := start.Add(time.Duration(i) * 10 * time.Minute).Format(TimeFormat)
		if err := s.NewInput(ctx, Input{Key: in, Routine: "triage/cycle", Kind: InputTick, Version: 1, StartedAt: at}); err != nil {
			t.Fatal(err)
		}
		shadowDone(t, s, in, 2, sh, ShadowDone)
		for _, fp := range []string{"fp-a", "fp-b"} {
			if _, err := s.AppendEntry(ctx, "triage/cycle", "decision", map[string]string{"fingerprint": fp + in, "disposition": "file", "reason": "r"}, in); err != nil {
				t.Fatal(err)
			}
			shadowRec(t, s, in, sh, fp+in, "decision", `{"disposition":"dismiss","reason":"r"}`)
		}
		var calls []ModelCall
		for _, run := range []struct{ id, routine string }{{in, "triage/cycle"}, {sh, "triage/cycle@v2"}} {
			for c := 0; c < 3; c++ {
				calls = append(calls, ModelCall{RunID: run.id, Routine: run.routine, At: at, Alias: "a", Station: "decide",
					TextBodies: []CallText{text(shared), text(fmt.Sprintf("signal %s %d %s", run.id, c, strings.Repeat("x", 2000)))}})
			}
		}
		if err := s.RecordCalls(ctx, calls); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now()
	ps, err := s.Pairs(ctx, PairQuery{Routine: "triage/cycle", Version: 2})
	if err != nil {
		t.Fatal(err)
	}
	full := time.Since(t0)
	t0 = time.Now()
	count, err := s.PairsFor(ctx, "triage/cycle", 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("PAIRS_SCALE inputs=%d pairs=%d paired=%d: Pairs %s, PairsFor %s", n, len(ps.Pairs), count, full.Round(time.Millisecond), time.Since(t0).Round(time.Millisecond))
}
