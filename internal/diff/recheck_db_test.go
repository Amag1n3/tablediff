package diff

import (
	"context"
	"maps"
	"testing"

	"github.com/Amag1n3/tablediff/internal/harness"
	"github.com/Amag1n3/tablediff/internal/pgtest"
)

// TestRecheckBetweenPasses changes the target after the first pass and before
// the range recheck: one differing row heals (replication caught up) and one
// equal row starts to differ. The answer must be the ground truth afterwards:
// the healed row is not reported, the new difference and every untouched one are.
func TestRecheckBetweenPasses(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	src, dst := pool(t, ua, srcSession), pool(t, ub, dstSession)
	requireSessions(t, src, dst)

	var p *harness.Pair
	var healed string
	for seed := uint64(1); healed == ""; seed++ {
		var err error
		if p, err = harness.Build(ctx, a, harness.Case{Key: harness.KeyInt, Seed: seed, Rows: 1500}); err != nil {
			t.Fatal(err)
		}
		for k, kind := range p.Planted {
			if kind == harness.Changed {
				healed = k
				break
			}
		}
		if healed == "" {
			harness.Drop(ctx, a, p)
		}
	}
	t.Cleanup(func() { harness.Drop(ctx, a, p); harness.Drop(ctx, b, p) })
	if err := harness.Mirror(ctx, a, b, p); err != nil {
		t.Fatal(err)
	}
	var arrived string
	err := a.QueryRow(ctx, "SELECT id::text FROM "+p.Target+" t WHERE NOT (id::text = ANY($1)) ORDER BY id LIMIT 1", keysOf(p.Planted)).Scan(&arrived)
	if err != nil {
		t.Fatal(err)
	}

	betweenPasses = func() {
		cols := "num=s.num, f8=s.f8, ts=s.ts, txt=s.txt, f4=s.f4, tsn=s.tsn, d=s.d, b=s.b, bp=s.bp, vc=s.vc, bl=s.bl, i2=s.i2, i4=s.i4, i8=s.i8, u=s.u, note=s.note"
		for _, q := range []string{
			"UPDATE " + p.Target + " t SET " + cols + " FROM " + p.Source + " s WHERE t.id = s.id AND t.id::text = '" + healed + "'",
			"UPDATE " + p.Target + " SET note = coalesce(note, '') || 'zz' WHERE id::text = '" + arrived + "'",
		} {
			if _, err := a.Exec(ctx, q); err != nil {
				t.Error(err)
			}
		}
		if err := harness.Mirror(ctx, a, b, p); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { betweenPasses = nil })

	// One leaf holds the whole table, so the arriving row is inside a
	// mismatched range; rows in ranges that matched are not rechecked.
	opt := Defaults
	opt.Leaf = 1 << 20
	rows, err := Tables(ctx, Side{src, p.Source}, Side{dst, p.Target}, opt)
	if err != nil {
		t.Fatal(err)
	}
	truth, err := harness.Oracle(ctx, a, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := truth[healed]; ok {
		t.Fatalf("test setup: row %s should have healed", healed)
	}
	if truth[arrived] != harness.Changed {
		t.Fatalf("test setup: row %s should now differ", arrived)
	}
	got := map[string]harness.Kind{}
	for _, r := range rows {
		got[harness.KeyString(r.Key)] = harness.Kind(r.Kind)
	}
	if !maps.Equal(got, truth) {
		t.Errorf("got %d rows, want %d; healed %s reported=%v, arrived %s reported=%v",
			len(got), len(truth), healed, got[healed] != "", arrived, got[arrived] != "")
	}
}

func keysOf(m map[string]harness.Kind) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestNoRangeRecheckOnQuiescedCopy compares a pair nobody changes between
// passes: the default, the flag, and the FULL OUTER JOIN must agree, and the
// flag must not run the second pass.
func TestNoRangeRecheckOnQuiescedCopy(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	src, dst := pool(t, ua, srcSession), pool(t, ub, dstSession)

	var p *harness.Pair
	run := func(noRange bool) (map[string]harness.Kind, int64) {
		opt := Defaults
		opt.NoRangeRecheck = noRange
		before := rangePasses.Load()
		rows, err := Tables(ctx, Side{src, p.Source}, Side{dst, p.Target}, opt)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]harness.Kind{}
		for _, r := range rows {
			got[harness.KeyString(r.Key)] = harness.Kind(r.Kind)
		}
		return got, rangePasses.Load() - before
	}
	for _, k := range harness.KeyKinds {
		if k == harness.KeyText {
			continue
		}
		var err error
		p, err = harness.Build(ctx, a, harness.Case{Key: k, Seed: 2, Rows: 1500})
		if err != nil {
			t.Fatal(err)
		}
		if err := harness.Mirror(ctx, a, b, p); err != nil {
			t.Fatal(err)
		}
		truth, err := harness.Oracle(ctx, a, p)
		if err != nil {
			t.Fatal(err)
		}
		def, defPasses := run(false)
		flag, flagPasses := run(true)
		if len(truth) == 0 {
			t.Errorf("%s: nothing differs, the case proves nothing", k)
		}
		if !maps.Equal(def, truth) || !maps.Equal(flag, truth) {
			t.Errorf("%s: truth %d, default %d, flag %d rows", k, len(truth), len(def), len(flag))
		}
		if defPasses != 1 || flagPasses != 0 {
			t.Errorf("%s: second passes: default %d, flag %d; want 1 and 0", k, defPasses, flagPasses)
		}
		harness.Drop(ctx, a, p)
		harness.Drop(ctx, b, p)
	}
}
