package diff

import (
	"context"
	"maps"
	"testing"
)

func TestConverge(t *testing.T) {
	same := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 1}
	changed := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 2}
	changedAgain := obs{inSrc: true, inDst: true, srcHash: 1, dstHash: 3}
	missing := obs{inSrc: true}

	// reads[i] is what re-read round i sees; a key absent from a round
	// is absent on both sides.
	reads := []map[string]obs{
		{"stable": changed, "healed": same, "moving": changedAgain, "late": changed, "gone": missing},
		{"moving": changed, "late": changedAgain},
		{"moving": changedAgain, "late": changedAgain},
	}
	first := map[string]obs{"stable": changed, "healed": changed, "moving": changed, "late": changed, "gone": missing, "vanished": changed}
	round := 0
	read := func(_ context.Context, keys []string) (map[string]obs, error) {
		out := map[string]obs{}
		for _, k := range keys {
			if o, ok := reads[round][k]; ok {
				out[k] = o
			}
		}
		round++
		return out, nil
	}
	got, err := converge(context.Background(), first, len(reads), 0, read)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Kind{
		"stable": Changed,  // same view twice: a real difference
		"gone":   Missing,  // same view twice
		"late":   Changed,  // moved once, then held
		"moving": Unstable, // never held
		// "healed" settles as equal and "vanished" left both sides: neither is reported.
	}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
