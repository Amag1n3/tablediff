package diff

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

type column struct {
	name string
	typ  string // pg_type.typname, e.g. int8, timestamptz
	decl string // format_type(), e.g. numeric(18,2), used in casts and shape checks
}

type schema struct {
	encoding string   // server_encoding: the bytes text hashes are taken over
	table    string   // regclass text: schema-qualified when needed, quoted
	cols     []column // sorted by name, so column order on disk doesn't matter
	keys     []column // primary key, in index order
}

// Key types whose order is the same on every server. Text keys are out:
// "C" and ICU sort them differently, which breaks range bisection.
var keyTypes = []string{"int2", "int4", "int8", "uuid"}

func loadSchema(ctx context.Context, s Side) (schema, error) {
	var sc schema
	var version int
	if err := s.Pool.QueryRow(ctx, "SELECT current_setting('server_version_num')::int, current_setting('server_encoding')").Scan(&version, &sc.encoding); err != nil {
		return sc, err
	}
	// 14 is where extract(epoch) became exact numeric and bit_xor appeared.
	if version < 140000 {
		return sc, fmt.Errorf("server version %d is below 14: %w", version, ErrUnsupported)
	}
	var oid uint32
	if err := s.Pool.QueryRow(ctx, "SELECT $1::regclass::oid, $1::regclass::text", s.Table).Scan(&oid, &sc.table); err != nil {
		return sc, err
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT a.attname, t.typname, format_type(a.atttypid, a.atttypmod)
		FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attname`, oid)
	if err != nil {
		return sc, err
	}
	sc.cols, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (c column, err error) {
		return c, r.Scan(&c.name, &c.typ, &c.decl)
	})
	if err != nil {
		return sc, err
	}
	rows, err = s.Pool.Query(ctx, `
		SELECT a.attname
		FROM pg_index i, unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord), pg_attribute a
		WHERE i.indrelid = $1 AND i.indisprimary AND a.attrelid = i.indrelid AND a.attnum = k.attnum
		ORDER BY k.ord`, oid)
	if err != nil {
		return sc, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return sc, err
	}
	if len(names) == 0 {
		return sc, fmt.Errorf("%s has no primary key: %w", sc.table, ErrUnsupported)
	}
	for _, n := range names {
		i := slices.IndexFunc(sc.cols, func(c column) bool { return c.name == n })
		k := sc.cols[i]
		if !slices.Contains(keyTypes, k.typ) {
			return sc, fmt.Errorf("%s: key column %s has type %s; v1 supports %v: %w", sc.table, k.name, k.decl, keyTypes, ErrUnsupported)
		}
		sc.keys = append(sc.keys, k)
	}
	for _, c := range sc.cols {
		if _, err := encode(c); err != nil {
			return sc, fmt.Errorf("%s: %w", sc.table, err)
		}
	}
	return sc, nil
}

func sameShape(a, b schema) error {
	if a.encoding != b.encoding {
		return fmt.Errorf("server encodings differ (%s vs %s), so equal text would hash differently: %w", a.encoding, b.encoding, ErrUnsupported)
	}
	same := func(x, y []column) bool {
		return slices.EqualFunc(x, y, func(p, q column) bool { return p.name == q.name && p.decl == q.decl })
	}
	if !same(a.keys, b.keys) {
		return fmt.Errorf("primary keys differ: %v vs %v", a.keys, b.keys)
	}
	if !same(a.cols, b.cols) {
		return fmt.Errorf("columns differ: %v vs %v", a.cols, b.cols)
	}
	return nil
}

// encode returns a text expression for one column that is equal on two
// servers exactly when Postgres considers the values equal, whatever each
// session's TimeZone, DateStyle or extra_float_digits. row::text would
// render through all of those settings.
func encode(c column) (string, error) {
	q := pgx.Identifier{c.name}.Sanitize()
	var v string
	switch c.typ {
	case "int2", "int4", "int8", "bool", "uuid", "text", "varchar", "bpchar":
		v = q + "::text"
	case "numeric":
		v = "trim_scale(" + q + ")::text" // 1.0 = 1.00
	case "float4", "float8":
		// Exact bits, except that 0 = -0 and every NaN = NaN in Postgres.
		v = fmt.Sprintf("CASE WHEN %[1]s = 0 THEN '0' WHEN %[1]s = 'NaN' THEN 'NaN' ELSE encode(float8send(%[1]s::float8), 'hex') END", q)
	case "timestamptz", "timestamp", "date":
		v = "extract(epoch FROM " + q + ")::text" // numeric, microsecond-exact, zone-free
	case "bytea":
		v = "encode(" + q + ", 'hex')"
	default:
		return "", fmt.Errorf("column %s has type %s: %w", c.name, c.decl, ErrUnsupported)
	}
	// Length-prefix each value so the concatenation can't be ambiguous, and
	// mark NULL apart from ''.
	return fmt.Sprintf("CASE WHEN %[1]s IS NULL THEN 'N' ELSE 'V' || octet_length(%[2]s) || ':' || %[2]s END", q, v), nil
}

// sqlText holds the SQL fragments for one side, built once.
type sqlText struct {
	table   string
	keys    []column
	keyList string // "a", "b"
	keyText string // "a"::text, "b"::text
	rowHash string
}

func newSQL(sc schema) sqlText {
	s := sqlText{table: sc.table, keys: sc.keys}
	var list, txt, enc []string
	for _, k := range sc.keys {
		q := pgx.Identifier{k.name}.Sanitize()
		list = append(list, q)
		txt = append(txt, q+"::text")
	}
	for _, c := range sc.cols {
		e, _ := encode(c) // checked in loadSchema
		enc = append(enc, e)
	}
	s.keyList, s.keyText = strings.Join(list, ", "), strings.Join(txt, ", ")
	// COLLATE "C" so a nondeterministic column collation can't change the hash.
	s.rowHash = "hashtextextended((" + strings.Join(enc, " || ") + `) COLLATE "C", 0)`
	return s
}

// rangeWhere renders lo <= key < hi as row comparisons, which Postgres
// answers from the primary key index.
func (s sqlText) rangeWhere(r keyRange) (string, []any) {
	conds := []string{"true"}
	var args []any
	bound := func(op string, key []string) {
		ps := make([]string, len(key))
		for i, v := range key {
			args = append(args, v)
			ps[i] = fmt.Sprintf("$%d::%s", len(args), s.keys[i].decl)
		}
		conds = append(conds, fmt.Sprintf("(%s) %s (%s)", s.keyList, op, strings.Join(ps, ", ")))
	}
	if r.lo != nil {
		bound(">=", r.lo)
	}
	if r.hi != nil {
		bound("<", r.hi)
	}
	return strings.Join(conds, " AND "), args
}

// keysIn selects (key, hash) for a list of keys, passed as one text array
// per key column.
func (s sqlText) keysIn(keys [][]string) (string, []any) {
	args := make([]any, len(s.keys))
	casts := make([]string, len(s.keys))
	cols := make([]string, len(s.keys))
	for i, k := range s.keys {
		col := make([]string, len(keys))
		for j, key := range keys {
			col[j] = key[i]
		}
		args[i] = col
		casts[i] = fmt.Sprintf("$%d::text[]", i+1)
		cols[i] = fmt.Sprintf("u%d::%s", i, k.decl)
	}
	names := make([]string, len(s.keys))
	for i := range names {
		names[i] = fmt.Sprintf("u%d", i)
	}
	q := fmt.Sprintf("SELECT %s, %s FROM %s WHERE (%s) IN (SELECT %s FROM unnest(%s) AS u(%s))",
		s.keyText, s.rowHash, s.table, s.keyList, strings.Join(cols, ", "), strings.Join(casts, ", "), strings.Join(names, ", "))
	return q, args
}
