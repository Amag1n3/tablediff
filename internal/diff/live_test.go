package diff

import (
	"context"
	"maps"
	"testing"

	"github.com/Amag1n3/tablediff/internal/harness"
	"github.com/Amag1n3/tablediff/internal/pgtest"
)

// A row rewritten nonstop on the target while the diff runs must come out
// Unstable (or Changed, if two re-reads happened to land between writes),
// and must not disturb the verdict on any other row.
func TestRowChangingDuringDiff(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	p, err := harness.Build(ctx, a, harness.Case{Key: harness.KeyInt, Seed: 7, Rows: 1500})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { harness.Drop(ctx, a, p); harness.Drop(ctx, b, p) })
	if err := harness.Mirror(ctx, a, b, p); err != nil {
		t.Fatal(err)
	}

	var hot string
	if err := a.QueryRow(ctx, "SELECT id::text FROM "+p.Target+" ORDER BY id LIMIT 1").Scan(&hot); err != nil {
		t.Fatal(err)
	}
	if _, planted := p.Planted[hot]; planted {
		t.Fatalf("hot key %s is already planted; pick another seed", hot)
	}

	writer := pool(t, ub, nil)
	wctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for wctx.Err() == nil {
			writer.Exec(wctx, "UPDATE "+p.Target+" SET num = coalesce(num, 0) + 1 WHERE id = $1", hot)
		}
	}()
	opt := Defaults
	opt.Leaf = 64
	rows, err := Tables(ctx, Side{pool(t, ua, nil), p.Source}, Side{pool(t, ub, nil), p.Target}, opt)
	stop()
	<-done
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]harness.Kind{}
	var hotKind Kind
	for _, r := range rows {
		k := harness.KeyString(r.Key)
		if k == hot {
			hotKind = r.Kind
			continue
		}
		got[k] = harness.Kind(r.Kind)
	}
	if hotKind != Unstable && hotKind != Changed {
		t.Errorf("hot row %s reported as %q, want unstable or changed", hot, hotKind)
	}
	if !maps.Equal(got, p.Planted) {
		t.Errorf("other rows: got %d differences, planted %d", len(got), len(p.Planted))
	}
	t.Logf("hot row %s: %s", hot, hotKind)
}
