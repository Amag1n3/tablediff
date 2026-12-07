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
	"slices"
	"strings"
	"sync"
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
}

var Defaults = Options{Workers: 8, Factor: 16, Leaf: 1024, Rechecks: 3}

// ErrUnsupported means the tables can't be compared correctly by this version.
var ErrUnsupported = errors.New("unsupported")

// Side is one table on one server.
type Side struct {
	Pool  *pgxpool.Pool
	Table string // as the user wrote it; resolved through regclass
}

// Tables returns the rows that differ between src and dst, sorted by key.
func Tables(ctx context.Context, src, dst Side, opt Options) ([]Row, error) {
	if opt.Workers < 1 || opt.Factor < 2 || opt.Leaf < 1 || opt.Rechecks < 1 {
		return nil, fmt.Errorf("invalid options %+v", opt)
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

	mu   sync.Mutex
	obs  map[string]obs // candidate rows from leaf ranges
	keys map[string][]string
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
	// Split on the bigger side so every child shrinks; splitting on the
	// smaller side could leave all of the bigger side's rows in one child.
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

// reverify re-reads every candidate row until it converges.
func (d *differ) reverify(ctx context.Context) ([]Row, error) {
	read := func(ctx context.Context, keys []string) (map[string]obs, error) {
		cols := make([][]string, len(keys))
		for i, k := range keys {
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
		return merge(a, b).obs, err
	}
	kinds, err := converge(ctx, d.obs, d.opt.Rechecks, d.opt.RecheckDelay, read)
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

// converge decides each candidate key. A key is settled when a re-read sees
// exactly what the previous read saw; it is then a difference if that view
// differs, or dropped if the two sides now agree. A key still moving after
// rounds re-reads is Unstable.
func converge(ctx context.Context, first map[string]obs, rounds int, delay time.Duration,
	read func(context.Context, []string) (map[string]obs, error)) (map[string]Kind, error) {
	prev := first
	out := map[string]Kind{}
	for round := 0; round < rounds && len(prev) > 0; round++ {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		keys := make([]string, 0, len(prev))
		for k := range prev {
			keys = append(keys, k)
		}
		cur, err := read(ctx, keys)
		if err != nil {
			return nil, err
		}
		next := map[string]obs{}
		for _, k := range keys {
			o := cur[k] // absent on both sides reads as the zero obs
			switch {
			case o != prev[k]:
				next[k] = o
			case o.kind() != "":
				out[k] = o.kind()
			}
		}
		prev = next
	}
	for k := range prev {
		out[k] = Unstable
	}
	return out, nil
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
	err := s.pool.QueryRow(ctx, "SELECT count(*), coalesce(bit_xor("+s.q.rowHash+"), 0) FROM "+s.q.table+" WHERE "+where, args...).Scan(&c.n, &c.xor)
	return c, err
}

// quantiles returns up to factor-1 keys that cut the range into pieces of
// about n/factor rows each, in key order.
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
