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

	nondeterministic string // collation name, set only when it is nondeterministic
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
	var relkind string
	var hasChildren bool
	err := s.Pool.QueryRow(ctx, `
		SELECT c.oid, c.oid::regclass::text, c.relkind::text, EXISTS (SELECT 1 FROM pg_inherits WHERE inhparent = c.oid)
		FROM pg_class c WHERE c.oid = $1::regclass`, s.Table).Scan(&oid, &sc.table, &relkind, &hasChildren)
	if err != nil {
		return sc, err
	}
	// "FROM parent" also reads every inheritance child, and a primary key on
	// the parent does not make keys unique across them. Duplicate keys would
	// collapse into one row and hide differences. Declarative partitions
	// (relkind 'p') have a global primary key, so they are fine.
	if hasChildren && relkind != "p" {
		return sc, fmt.Errorf("%s has inheritance children, so its primary key is not unique across them: %w", sc.table, ErrUnsupported)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT a.attname, t.typname, format_type(a.atttypid, a.atttypmod),
		       CASE WHEN coll.collisdeterministic IS FALSE THEN coll.collname ELSE '' END
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_collation coll ON coll.oid = a.attcollation
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attname`, oid)
	if err != nil {
		return sc, err
	}
	sc.cols, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (c column, err error) {
		return c, r.Scan(&c.name, &c.typ, &c.decl, &c.nondeterministic)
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
		if c.nondeterministic != "" {
			return sc, fmt.Errorf("%s: column %s uses nondeterministic collation %q, under which different byte strings compare equal; tablediff compares exact bytes, so it would report equal values as changed: %w",
				sc.table, c.name, c.nondeterministic, ErrUnsupported)
		}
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
	byName := func(cols []column) map[string]column {
		m := map[string]column{}
		for _, c := range cols {
			m[c.name] = c
		}
		return m
	}
	src, dst := byName(a.cols), byName(b.cols)
	var onlySrc, onlyDst []string
	for _, c := range a.cols {
		d, ok := dst[c.name]
		switch {
		case !ok:
			onlySrc = append(onlySrc, c.name)
		case c.decl != d.decl:
			// Refused on purpose, even when the values would compare equal
			// (numeric(18,2) 1.50 vs numeric 1.5): a conversion between the
			// types can round or overflow, so a match here would not prove
			// the two columns hold the same data. Make the types equal first.
			return fmt.Errorf("column %s is %s on the source but %s on the target; tablediff will not compare columns of different declared types, because values converted between them can be rounded or truncated (numeric(18,2) keeps 2 decimals, numeric keeps all). Alter one side so the types match: %w",
				c.name, c.decl, d.decl, ErrUnsupported)
		}
	}
	for _, c := range b.cols {
		if _, ok := src[c.name]; !ok {
			onlyDst = append(onlyDst, c.name)
		}
	}
	if len(onlySrc) > 0 || len(onlyDst) > 0 {
		var parts []string
		if len(onlySrc) > 0 {
			parts = append(parts, fmt.Sprintf("%s only on the source", quotedColumns(onlySrc)))
		}
		if len(onlyDst) > 0 {
			parts = append(parts, fmt.Sprintf("%s only on the target", quotedColumns(onlyDst)))
		}
		msg := strings.Join(parts, "; ")
		if caseFoldOverlap(onlySrc, onlyDst) {
			msg += " (column names are case-sensitive)"
		}
		return fmt.Errorf("%s: %w", msg, ErrUnsupported)
	}
	if !slices.EqualFunc(a.keys, b.keys, func(p, q column) bool { return p.name == q.name }) {
		return fmt.Errorf("primary keys differ: %v vs %v: %w", names(a.keys), names(b.keys), ErrUnsupported)
	}
	return nil
}

func names(cols []column) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.name
	}
	return out
}

func quotedColumns(names []string) string {
	qs := make([]string, len(names))
	for i, n := range names {
		qs[i] = fmt.Sprintf("%q", n)
	}
	if len(names) == 1 {
		return "column " + qs[0] + " exists"
	}
	return "columns " + strings.Join(qs, ", ") + " exist"
}

func caseFoldOverlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if strings.EqualFold(x, y) {
				return true
			}
		}
	}
	return false
}

// Canonical text for each supported type: equal on two servers exactly when
// Postgres considers the values equal, whatever each session's TimeZone,
// DateStyle or extra_float_digits. row::text would render through all of
// those settings.
//
// newSQL joins the columns with ',' and maps NULL to '~'. A type goes in
// separatorFree only if its canonical text is always drawn from
// [0-9A-Za-z.-] (TestSeparatorFreeAlphabet checks each one); anything else
// goes in lengthPrefixed. With the column types fixed by sameShape, the
// joined string then parses back one way.
var (
	asText = func(q string) string { return q + "::text" }

	lengthPrefixed = map[string]func(string) string{
		"text": asText, "varchar": asText,
		"bpchar": asText, // drops trailing blanks, as bpchar's = does
	}

	separatorFree = map[string]func(string) string{
		"int2": asText, "int4": asText, "int8": asText, "bool": asText, "uuid": asText,
		"numeric": func(q string) string { return "trim_scale(" + q + ")::text" }, // 1.0 = 1.00
		// Exact bits, except that 0 = -0 and every NaN = NaN in Postgres.
		"float4": floatBits, "float8": floatBits,
		// numeric, microsecond-exact, zone-free
		"timestamptz": epoch, "timestamp": epoch, "date": epoch,
		"bytea": func(q string) string { return "encode(" + q + ", 'hex')" },
	}
)

func floatBits(q string) string {
	return fmt.Sprintf("CASE WHEN %[1]s = 0 THEN '0' WHEN %[1]s = 'NaN' THEN 'NaN' ELSE encode(float8send(%[1]s::float8), 'hex') END", q)
}

func epoch(q string) string { return "extract(epoch FROM " + q + ")::text" }

// encode returns the expression for one column's part of the row hash.
func encode(c column) (string, error) {
	q := pgx.Identifier{c.name}.Sanitize()
	if f, ok := separatorFree[c.typ]; ok {
		return "coalesce(" + f(q) + ", '~')", nil
	}
	if f, ok := lengthPrefixed[c.typ]; ok {
		return fmt.Sprintf("coalesce(octet_length(%[1]s) || ':' || %[1]s, '~')", f(q)), nil
	}
	return "", fmt.Errorf("column %s has type %s: %w", c.name, c.decl, ErrUnsupported)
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
	s.rowHash = "hashtextextended((" + strings.Join(enc, " || ',' || ") + `) COLLATE "C", 0)`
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
