// Package diff finds the rows that differ between two Postgres tables.
//
// Each side computes count(*) and an XOR of per-row 64-bit hashes over a key
// range. Ranges whose checksums agree are done. Ranges that disagree are
// split at key quantiles and checked again, until a range is small enough to
// fetch its (key, hash) pairs and compare them directly. Only hashes cross
// the network, never row data.
//
// There is no snapshot shared by both servers, so a row that changes during
// the run can look different. Every candidate row is therefore re-read from
// both sides until two reads in a row agree; rows that never settle are
// reported as Unstable instead of being guessed at.
package diff

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

// Kind says how a row differs. Names take the source's point of view.
type Kind string

const (
	Missing  Kind = "missing"  // only in the source
	Extra    Kind = "extra"    // only in the target
	Changed  Kind = "changed"  // in both, some column differs
	Unstable Kind = "unstable" // kept changing while being re-read
)

// Row is one differing row. Key holds each primary key column as ::text.
type Row struct {
	Key  []string
	Kind Kind
}

// Options tune the search. Zero values are invalid; start from Defaults.
type Options struct {
	Workers      int           // range checks in flight at once
	Factor       int           // children per split
	Leaf         int           // ranges with at most this many rows on both sides are fetched, not split
	Rechecks     int           // re-reads allowed per candidate row before it is Unstable
	RecheckDelay time.Duration // pause before each re-read round
	// NoRangeRecheck skips the second pass over mismatched ranges; every
	// re-read is by key, as before range rechecks existed.
	NoRangeRecheck bool
}

// Defaults are the settings the gate was tuned on. RecheckDelay is 0: on one
// primary and its replica, set it to about 1s so replication lag has time to
// close before a row is re-read.
var Defaults = Options{Workers: 8, Factor: 16, Leaf: 1024, Rechecks: 3}

// Validate reports the first setting that can't be used.
func (o Options) Validate() error {
	switch {
	case o.Workers < 1 || o.Workers > math.MaxInt32:
		return fmt.Errorf("workers must be between 1 and %d, got %d", math.MaxInt32, o.Workers)
	case o.Factor < 2:
		return fmt.Errorf("factor must be at least 2, got %d", o.Factor)
	case o.Leaf < 1:
		return fmt.Errorf("leaf must be at least 1, got %d", o.Leaf)
	case o.Rechecks < 1:
		return fmt.Errorf("rechecks must be at least 1, got %d", o.Rechecks)
	case o.RecheckDelay < 0:
		return fmt.Errorf("recheck-delay must not be negative, got %s", o.RecheckDelay)
	}
	return nil
}

// ErrUnsupported means the tables can't be compared correctly by this version.
var ErrUnsupported = errors.New("unsupported")

// Side is one table on one server.
type Side struct {
	Pool  *pgxpool.Pool
	Table string // as the user wrote it; resolved through regclass
}

// Tables returns the rows that differ between src and dst, sorted by key.
func Tables(ctx context.Context, src, dst Side, opt Options) ([]Row, error) {
	if err := opt.Validate(); err != nil {
		return nil, err
	}
	ts, err := loadSchema(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	td, err := loadSchema(ctx, dst)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	if err := sameShape(ts, td); err != nil {
		return nil, err
	}
	d := &differ{
		src:  queries{pool: src.Pool, q: newSQL(ts)},
		dst:  queries{pool: dst.Pool, q: newSQL(td)},
		opt:  opt,
		sem:  make(chan struct{}, opt.Workers),
		obs:  map[string]obs{},
		keys: map[string][]string{},
	}
	g, gctx := errgroup.WithContext(ctx)
	d.spawn(gctx, g, keyRange{})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return d.reverify(ctx)
}

type keyRange struct{ lo, hi []string } // [lo, hi); nil is unbounded

// obs is what one read saw for one key on both sides.
type obs struct {
	inSrc, inDst     bool
	srcHash, dstHash int64
}

func (o obs) kind() Kind {
	switch {
	case !o.inSrc && !o.inDst:
		return "" // deleted on both sides while we looked
	case !o.inDst:
		return Missing
	case !o.inSrc:
		return Extra
	case o.srcHash != o.dstHash:
		return Changed
	}
	return ""
}

type differ struct {
	src, dst queries
	opt      Options
	sem      chan struct{} // bounds queries in flight per side

	mu     sync.Mutex
	obs    map[string]obs // candidate rows from leaf ranges
	keys   map[string][]string
	ranges []keyRange // every leaf range whose checksums differed, even if its rows read equal
}

func (d *differ) spawn(ctx context.Context, g *errgroup.Group, r keyRange) {
	g.Go(func() error { return d.check(ctx, g, r) })
}

func (d *differ) check(ctx context.Context, g *errgroup.Group, r keyRange) error {
	var a, b checksum
	err := d.both(ctx, func(ctx context.Context) (err error) {
		a, err = d.src.checksum(ctx, r)
		return err
	}, func(ctx context.Context) (err error) {
		b, err = d.dst.checksum(ctx, r)
		return err
	})
	if err != nil || a == b {
		return err
	}
	if max(a.n, b.n) <= int64(d.opt.Leaf) {
		return d.leaf(ctx, r)
	}
	// Why this terminates. Let n be the row count of the bigger side. Splitting
	// on the bigger side's quantiles (see quantiles) leaves at most
	// ceil(n/Factor) of its rows in every child, which is less than n because
	// n > Leaf >= 1 and Factor >= 2. The smaller side has no such guarantee:
	// all of its rows can land in one child, so that child may still have
	// max(counts) = n. But there the old smaller side is now the bigger one, so
	// the next level splits it, and after that level both sides are at most
	// ceil(n/Factor). So within two levels the larger count drops by a factor of
	// Factor, down to Leaf, where we stop splitting and compare rows. Splitting
	// on the smaller side instead could leave every row of the bigger side in
	// one child forever.
	big, n := d.src, a.n
	if b.n > a.n {
		big, n = d.dst, b.n
	}
	var splits [][]string
	err = d.one(ctx, func(ctx context.Context) (err error) {
		splits, err = big.quantiles(ctx, r, n, d.opt.Factor)
		return err
	})
	if err != nil {
		return err
	}
	if len(splits) == 0 { // the range shrank under us; just compare it
		return d.leaf(ctx, r)
	}
	lo := r.lo
	for _, s := range splits {
		d.spawn(ctx, g, keyRange{lo, s})
		lo = s
	}
	d.spawn(ctx, g, keyRange{lo, r.hi})
	return nil
}

func (d *differ) leaf(ctx context.Context, r keyRange) error {
	var a, b []keyHash
	err := d.both(ctx, func(ctx context.Context) (err error) {
		a, err = d.src.rowHashes(ctx, r)
		return err
	}, func(ctx context.Context) (err error) {
		b, err = d.dst.rowHashes(ctx, r)
		return err
	})
	if err != nil {
		return err
	}
	seen := merge(a, b)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ranges = append(d.ranges, r)
	for k, o := range seen.obs {
		if o.kind() != "" {
			d.obs[k] = o
			d.keys[k] = seen.keys[k]
		}
	}
	return nil
}

// both runs one query per side concurrently, holding one worker slot.
func (d *differ) both(ctx context.Context, src, dst func(context.Context) error) error {
	return d.one(ctx, func(ctx context.Context) error {
		g, gctx := errgroup.WithContext(ctx)
		g.Go(func() error { return src(gctx) })
		g.Go(func() error { return dst(gctx) })
		return g.Wait()
	})
}

func (d *differ) one(ctx context.Context, f func(context.Context) error) error {
	select {
	case d.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-d.sem }()
	return f(ctx)
}

// reverifyBatch is how many keys one re-read query carries. A table that is
// almost entirely different (an empty target, a bad migration) has millions of
// candidates, and one array parameter that size is hundreds of MB. A var so a
// test can shrink it.
var reverifyBatch = 10000

// reverify re-reads every candidate row until it converges.
func (d *differ) reverify(ctx context.Context) ([]Row, error) {
	read := func(ctx context.Context, keys []string) (map[string]obs, error) {
		out := make(map[string]obs, len(keys))
		for batch := range slices.Chunk(keys, reverifyBatch) {
			cols := make([][]string, len(batch))
			for i, k := range batch {
				cols[i] = d.keys[k]
			}
			var a, b []keyHash
			err := d.both(ctx, func(ctx context.Context) (err error) {
				a, err = d.src.rowHashesFor(ctx, cols)
				return err
			}, func(ctx context.Context) (err error) {
				b, err = d.dst.rowHashesFor(ctx, cols)
				return err
			})
			if err != nil {
				return nil, err
			}
			maps.Copy(out, merge(a, b).obs)
		}
		return out, nil
	}
	readRanges := func(ctx context.Context, ranges []keyRange) (map[string]obs, error) {
		d2 := &differ{src: d.src, dst: d.dst, opt: d.opt, sem: d.sem, obs: map[string]obs{}, keys: map[string][]string{}}
		g, gctx := errgroup.WithContext(ctx)
		for _, r := range ranges {
			d2.spawn(gctx, g, r)
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		maps.Copy(d.keys, d2.keys)
		return d2.obs, nil
	}
	if betweenPasses != nil {
		betweenPasses()
	}
	var kinds map[string]Kind
	var err error
	if d.opt.NoRangeRecheck {
		kinds, err = converge(ctx, d.obs, d.opt.Rechecks, d.opt.RecheckDelay, read)
	} else {
		kinds, err = recheck(ctx, d.obs, d.ranges, d.opt.Rechecks, d.opt.RecheckDelay, readRanges, read)
	}
	if err != nil {
		return nil, err
	}
	rows := make([]Row, 0, len(kinds))
	for k, kind := range kinds {
		rows = append(rows, Row{Key: d.keys[k], Kind: kind})
	}
	slices.SortFunc(rows, func(a, b Row) int { return strings.Compare(keyString(a.Key), keyString(b.Key)) })
	return rows, nil
}

// rangePasses counts second passes that ran. Tests read it.
var rangePasses atomic.Int64

// betweenPasses runs after the first pass and before the range recheck. Tests
// use it to change rows at that moment.
var betweenPasses func()

// recheck confirms what the first pass saw. It spends at most rounds re-reads
// per candidate; the first is a second pass over the ranges that mismatched in
// the first, and any later ones are by key (see converge).
//
// The second pass checksums those ranges again (adjacent ones merged, see
// mergeRanges) and bisects the ones that still differ, so it reads nothing
// outside what the first pass found different. Ranges whose checksums matched
// the first time are never read again: a row that changes inside one of them
// after it was read is not caught.
//
// A row is reported when two reads in a row see the same difference. One the
// second pass no longer sees is dropped once a re-read confirms it is equal. A
// row only the second pass sees (it changed, or arrived, in a mismatched range
// after that range was read) is a candidate like any other: a key re-read must
// confirm it, and with no re-read left it comes back Unstable.
func recheck(ctx context.Context, first map[string]obs, ranges []keyRange, rounds int, delay time.Duration,
	readRanges func(context.Context, []keyRange) (map[string]obs, error),
	readKeys func(context.Context, []string) (map[string]obs, error)) (map[string]Kind, error) {
	merged := mergeRanges(ranges)
	if len(merged) == 0 {
		return map[string]Kind{}, nil
	}
	if err := sleep(ctx, delay); err != nil {
		return nil, err
	}
	rangePasses.Add(1)
	cur, err := readRanges(ctx, merged)
	if err != nil {
		return nil, err
	}
	out, pending := settle(first, cur)
	rest, err := converge(ctx, pending, rounds-1, delay, readKeys)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, rest)
	return out, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// settle compares one read of the candidates with the one before it. A key is
// done when both reads saw the same thing: a difference if that view differs,
// nothing if the sides agree. A key whose view moved, or that this read saw
// differing for the first time, stays pending with its latest view. A key
// absent from cur reads as absent from both sides. Views in which the sides
// agree all count as one view, because a row the second pass no longer lists
// and one a key re-read finds equal are the same news.
func settle(prev, cur map[string]obs) (done map[string]Kind, pending map[string]obs) {
	agreed := func(o obs) obs {
		if o.kind() == "" {
			return obs{}
		}
		return o
	}
	done, pending = map[string]Kind{}, map[string]obs{}
	for k, p := range prev {
		switch o := agreed(cur[k]); {
		case o != agreed(p):
			pending[k] = o
		case o.kind() != "":
			done[k] = o.kind()
		}
	}
	for k, o := range cur {
		if _, seen := prev[k]; !seen && o.kind() != "" {
			pending[k] = o
		}
	}
	return done, pending
}

// converge re-reads candidate keys, up to rounds times, until each settles. A
// key still moving after the last round is Unstable.
func converge(ctx context.Context, first map[string]obs, rounds int, delay time.Duration,
	read func(context.Context, []string) (map[string]obs, error)) (map[string]Kind, error) {
	prev := first
	out := map[string]Kind{}
	for round := 0; round < rounds && len(prev) > 0; round++ {
		if err := sleep(ctx, delay); err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(prev))
		for k := range prev {
			keys = append(keys, k)
		}
		cur, err := read(ctx, keys)
		if err != nil {
			return nil, err
		}
		done, next := settle(prev, cur)
		maps.Copy(out, done)
		prev = next
	}
	for k := range prev {
		out[k] = Unstable
	}
	return out, nil
}

// bound is one end of a range as a map key. Unbounded ends (nil) are told
// apart from each other and from real keys.
type bound struct {
	key  string
	open int // 0 real key, -1 unbounded below, +1 unbounded above
}

func loBound(k []string) bound {
	if k == nil {
		return bound{open: -1}
	}
	return bound{key: keyString(k)}
}

func hiBound(k []string) bound {
	if k == nil {
		return bound{open: 1}
	}
	return bound{key: keyString(k)}
}

// mergeRanges joins ranges that touch (one's hi is the next one's lo) and
// drops repeats. The first pass leaves disjoint ranges, and merging keeps
// their union exactly, so the second pass can't read outside it. Keys can't
// be ordered here (they are text), so ranges are chained by matching ends.
func mergeRanges(rs []keyRange) []keyRange {
	byLo := make(map[bound]keyRange, len(rs))
	his := make(map[bound]bool, len(rs))
	for _, r := range rs {
		byLo[loBound(r.lo)] = r
		his[hiBound(r.hi)] = true
	}
	var out []keyRange
	for lo, r := range byLo {
		if lo.open == 0 && his[lo] {
			continue // some range ends here: it is not the start of a chain
		}
		for {
			next, ok := byLo[hiBound(r.hi)]
			if !ok {
				break
			}
			r.hi = next.hi
		}
		out = append(out, r)
	}
	return out
}

type keyHash struct {
	key  []string
	hash int64
}

type merged struct {
	obs  map[string]obs
	keys map[string][]string
}

func merge(src, dst []keyHash) merged {
	m := merged{obs: map[string]obs{}, keys: map[string][]string{}}
	for _, r := range src {
		k := keyString(r.key)
		m.obs[k] = obs{inSrc: true, srcHash: r.hash}
		m.keys[k] = r.key
	}
	for _, r := range dst {
		k := keyString(r.key)
		o := m.obs[k]
		o.inDst, o.dstHash = true, r.hash
		m.obs[k] = o
		m.keys[k] = r.key
	}
	return m
}

// keyString joins key columns with a byte that int and uuid text never contain.
func keyString(cols []string) string { return strings.Join(cols, "\x00") }

type checksum struct{ n, xor int64 }

type queries struct {
	pool *pgxpool.Pool
	q    sqlText
}

func (s queries) checksum(ctx context.Context, r keyRange) (checksum, error) {
	where, args := s.q.rangeWhere(r)
	var c checksum
	// QueryExecModeExec sends an unnamed statement, so Postgres plans every call
	// with its own bounds. A cached statement would turn generic after a few
	// calls and plan the whole-table parallel scan for 150-row ranges (about
	// 14x slower). The mode is per query, so no pooler setting is needed.
	args = append([]any{pgx.QueryExecModeExec}, args...)
	err := s.pool.QueryRow(ctx, "SELECT count(*), coalesce(bit_xor("+s.q.rowHash+"), 0) FROM "+s.q.table+" WHERE "+where, args...).Scan(&c.n, &c.xor)
	return c, err
}

// quantiles returns up to factor-1 keys that cut the range into pieces of
// at most ceil(n/factor) rows each, in key order.
//
// The math. Number the n rows of the range 1..n in key order (row_number) and
// let step = ceil(n/factor). The split keys are the rows numbered
// step+1, 2*step+1, 3*step+1, ... (rn % step = 1, skipping rn = 1, which would
// make an empty first child). Child j is [split j-1, split j), so it holds
// rows (j-1)*step+1 .. j*step: exactly step rows. The last child holds what is
// left, which is at most step too, because the last split k*step+1 is <= n,
// so k = floor((n-1)/step) and n - k*step <= step. The number of splits is k,
// and k <= (n-1)/step < n/step <= factor, so k <= factor-1 and there are at
// most factor children. If step = 1 (n <= factor) the test rn % 1 = 1 is never
// true, no split comes back, and the caller compares the range row by row.
func (s queries) quantiles(ctx context.Context, r keyRange, n int64, factor int) ([][]string, error) {
	where, args := s.q.rangeWhere(r)
	step := (n + int64(factor) - 1) / int64(factor)
	q := fmt.Sprintf("SELECT %s FROM (SELECT %s, row_number() OVER (ORDER BY %s) AS rn FROM %s WHERE %s) s WHERE rn %% %d = 1 AND rn > 1 ORDER BY rn",
		s.q.keyText, s.q.keyList, s.q.keyList, s.q.table, where, step)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) ([]string, error) {
		key := make([]string, len(s.q.keys))
		dest := make([]any, len(key))
		for i := range key {
			dest[i] = &key[i]
		}
		return key, row.Scan(dest...)
	})
}

func (s queries) rowHashes(ctx context.Context, r keyRange) ([]keyHash, error) {
	where, args := s.q.rangeWhere(r)
	return s.collect(ctx, "SELECT "+s.q.keyText+", "+s.q.rowHash+" FROM "+s.q.table+" WHERE "+where, args...)
}

func (s queries) rowHashesFor(ctx context.Context, keys [][]string) ([]keyHash, error) {
	q, args := s.q.keysIn(keys)
	return s.collect(ctx, q, args...)
}

func (s queries) collect(ctx context.Context, q string, args ...any) ([]keyHash, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (keyHash, error) {
		kh := keyHash{key: make([]string, len(s.q.keys))}
		dest := make([]any, 0, len(kh.key)+1)
		for i := range kh.key {
			dest = append(dest, &kh.key[i])
		}
		return kh, row.Scan(append(dest, &kh.hash)...)
	})
}
