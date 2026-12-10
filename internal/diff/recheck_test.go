package diff

import (
	"context"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
)

func ik(n int) []string { return []string{strconv.Itoa(n)} }

// span builds [lo, hi) over int keys; -1 is unbounded.
func span(lo, hi int) keyRange {
	r := keyRange{}
	if lo >= 0 {
		r.lo = ik(lo)
	}
	if hi >= 0 {
		r.hi = ik(hi)
	}
	return r
}

func ends(r keyRange) [2]int {
	e := [2]int{-1, -1}
	if r.lo != nil {
		e[0], _ = strconv.Atoi(r.lo[0])
	}
	if r.hi != nil {
		e[1], _ = strconv.Atoi(r.hi[0])
	}
	return e
}

func sortedEnds(rs []keyRange) [][2]int {
	var out [][2]int
	for _, r := range rs {
		out = append(out, ends(r))
	}
	slices.SortFunc(out, func(a, b [2]int) int { return a[0] - b[0] })
	return out
}

func TestMergeRanges(t *testing.T) {
	cases := []struct {
		name string
		in   []keyRange
		want [][2]int
	}{
		{"none", nil, nil},
		{"one", []keyRange{span(3, 5)}, [][2]int{{3, 5}}},
		{"chain, out of order", []keyRange{span(10, 20), span(0, 10), span(20, 30)}, [][2]int{{0, 30}}},
		{"gap stays", []keyRange{span(0, 10), span(11, 20), span(20, 30)}, [][2]int{{0, 10}, {11, 30}}},
		{"repeat", []keyRange{span(0, 10), span(0, 10)}, [][2]int{{0, 10}}},
		{"open ends", []keyRange{span(-1, 5), span(5, 9), span(20, -1)}, [][2]int{{-1, 9}, {20, -1}}},
		{"whole table", []keyRange{span(-1, 5), span(5, -1)}, [][2]int{{-1, -1}}},
		{"unbounded hi is not a lo", []keyRange{span(5, -1), span(-1, 5)}, [][2]int{{-1, -1}}},
	}
	for _, c := range cases {
		if got := sortedEnds(mergeRanges(c.in)); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// The second pass must read exactly what the first found mismatched: no key
// gained, none lost, and nothing left to merge.
func TestMergeRangesKeepsTheUnion(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var in []keyRange
		covered := map[int]bool{}
		for lo := 0; lo < 100; {
			hi := lo + 1 + r.IntN(8)
			if r.IntN(3) > 0 { // leave some gaps
				in = append(in, span(lo, hi))
				for k := lo; k < hi; k++ {
					covered[k] = true
				}
			}
			lo = hi
		}
		r.Shuffle(len(in), func(i, j int) { in[i], in[j] = in[j], in[i] })
		out := mergeRanges(in)
		got := map[int]bool{}
		for _, e := range sortedEnds(out) {
			for k := e[0]; k < e[1]; k++ {
				if got[k] {
					t.Fatalf("key %d in two merged ranges: %v", k, out)
				}
				got[k] = true
			}
		}
		if !maps.Equal(got, covered) {
			t.Fatalf("union changed: in %v, out %v", sortedEnds(in), sortedEnds(out))
		}
		hi := map[int]bool{}
		for _, e := range sortedEnds(out) {
			hi[e[1]] = true
		}
		for _, e := range sortedEnds(out) {
			if hi[e[0]] {
				t.Fatalf("adjacent ranges left unmerged: %v", sortedEnds(out))
			}
		}
	}
}

func TestRecheck(t *testing.T) {
	same := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 1}
	changed := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 2}
	changedAgain := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 3}

	first := map[string]obs{"real": changed, "settled": changed, "moved": changed, "gone": changed}
	ranges := []keyRange{span(0, 10), span(10, 20), span(30, 40)}

	// What the second pass sees. "settled" is no longer in it (the sides
	// agree), "gone" left both sides, "arrived" is new, "moved" changed again.
	var gotRanges []keyRange
	readRanges := func(_ context.Context, rs []keyRange) (map[string]obs, error) {
		gotRanges = rs
		return map[string]obs{"real": changed, "moved": changedAgain, "arrived": changed}, nil
	}
	keyReads := 0
	// Key re-reads: everything they are asked about holds still, except
	// "settled" and "gone", which are equal / absent.
	readKeys := func(_ context.Context, keys []string) (map[string]obs, error) {
		keyReads++
		out := map[string]obs{}
		for _, k := range keys {
			switch k {
			case "moved":
				out[k] = changedAgain
			case "arrived":
				out[k] = changed
			case "settled":
				out[k] = same
			}
		}
		return out, nil
	}
	got, err := recheck(context.Background(), first, ranges, 2, 0, readRanges, readKeys)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Kind{
		"real":    Changed, // differs in both passes
		"moved":   Changed, // changed once, then held
		"arrived": Changed, // first seen by pass 2, confirmed by a key re-read
		// "settled" and "gone" were differing in pass 1 only: not reported.
	}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if want := [][2]int{{0, 20}, {30, 40}}; !slices.Equal(sortedEnds(gotRanges), want) {
		t.Errorf("second pass read %v, want only the merged mismatched ranges %v", sortedEnds(gotRanges), want)
	}
	if keyReads != 1 {
		t.Errorf("key re-reads = %d, want 1 (the range pass is round 1 of 2)", keyReads)
	}
}

func TestRecheckBoundsRounds(t *testing.T) {
	changed := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 2}
	hash := int64(10)
	ranges := []keyRange{span(0, 10)}
	reads := 0
	readRanges := func(context.Context, []keyRange) (map[string]obs, error) {
		reads++
		hash++
		return map[string]obs{"k": {inSrc: true, inDst: true, srcHash: 1, dstHash: hash}}, nil
	}
	readKeys := func(context.Context, []string) (map[string]obs, error) {
		reads++
		hash++
		return map[string]obs{"k": {inSrc: true, inDst: true, srcHash: 1, dstHash: hash}}, nil
	}
	got, err := recheck(context.Background(), map[string]obs{"k": changed}, ranges, 3, 0, readRanges, readKeys)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, map[string]Kind{"k": Unstable}) || reads != 3 {
		t.Errorf("a row that never holds: got %v after %d reads, want unstable after exactly 3", got, reads)
	}

	// One round only: the range pass is the only re-read, so a row it sees
	// for the first time can't be confirmed.
	got, err = recheck(context.Background(), map[string]obs{}, ranges, 1,
		0, func(context.Context, []keyRange) (map[string]obs, error) { return map[string]obs{"new": changed}, nil },
		func(context.Context, []string) (map[string]obs, error) {
			t.Fatal("no key re-read expected")
			return nil, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, map[string]Kind{"new": Unstable}) {
		t.Errorf("row first seen in the last round: got %v, want unstable", got)
	}
}

func TestRecheckWithoutMismatchedRangesReadsNothing(t *testing.T) {
	read := func(context.Context, []keyRange) (map[string]obs, error) { t.Fatal("read"); return nil, nil }
	got, err := recheck(context.Background(), nil, nil, 3, 0, read, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestNoRangeRecheckWiring(t *testing.T) {
	// Pure: the flag path is the branch in reverify that calls converge
	// directly. Here we only check that both paths agree on a quiesced view
	// through the fake readers, and that the range reader is not called.
	changed := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 2}
	first := map[string]obs{"a": changed, "b": changed}
	ranges := []keyRange{span(0, 10)}
	rangeCalls := 0
	readRanges := func(context.Context, []keyRange) (map[string]obs, error) {
		rangeCalls++
		return map[string]obs{"a": changed, "b": changed}, nil
	}
	keyCalls := 0
	readKeys := func(_ context.Context, keys []string) (map[string]obs, error) {
		keyCalls++
		out := map[string]obs{}
		for _, k := range keys {
			out[k] = changed
		}
		return out, nil
	}
	withPass, err := recheck(context.Background(), first, ranges, 3, 0, readRanges, readKeys)
	if err != nil {
		t.Fatal(err)
	}
	if rangeCalls != 1 {
		t.Fatalf("default path: range reads = %d, want 1", rangeCalls)
	}
	keyCalls = 0
	noPass, err := converge(context.Background(), first, 3, 0, readKeys)
	if err != nil {
		t.Fatal(err)
	}
	if rangeCalls != 1 {
		t.Errorf("flag path read ranges: %d", rangeCalls)
	}
	if keyCalls != 1 {
		t.Errorf("flag path key reads = %d, want 1 (rows held on the first key re-read)", keyCalls)
	}
	if !maps.Equal(withPass, noPass) {
		t.Errorf("quiesced: default %v, flag path %v", withPass, noPass)
	}
}
