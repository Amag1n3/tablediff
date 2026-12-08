package diff

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Amag1n3/tablediff/internal/harness"
	"github.com/Amag1n3/tablediff/internal/pgtest"
)

// sameServer returns a pool on server A and a helper that runs SQL there and
// drops the named objects when the test ends. Both sides of the diff are
// tables on that one server, which is all these schema checks need.
func sameServer(t *testing.T, drops ...string) (*pgxpool.Pool, func(sql ...string)) {
	t.Helper()
	ua, _ := pgtest.URLs(t)
	p := pool(t, ua, nil)
	ctx := context.Background()
	run := func(sql ...string) {
		t.Helper()
		for _, q := range sql {
			if _, err := p.Exec(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	t.Cleanup(func() {
		for _, d := range drops {
			p.Exec(ctx, d)
		}
	})
	return p, run
}

func wantRefusal(t *testing.T, err error, contains ...string) {
	t.Helper()
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("want ErrUnsupported, got %v", err)
	}
	for _, c := range contains {
		if !strings.Contains(err.Error(), c) {
			t.Errorf("error %q should mention %q", err, c)
		}
	}
}

// D4: under a nondeterministic collation 'a' = 'A' is true, so byte-wise
// hashing would call equal values different. Refuse instead.
func TestRefusesNondeterministicCollation(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_nd", "DROP COLLATION IF EXISTS td_diff_ci")
	run("DROP TABLE IF EXISTS td_diff_nd", "DROP COLLATION IF EXISTS td_diff_ci",
		"CREATE COLLATION td_diff_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)",
		"CREATE TABLE td_diff_nd (id bigint PRIMARY KEY, name text COLLATE td_diff_ci)")
	_, err := Tables(context.Background(), Side{p, "td_diff_nd"}, Side{p, "td_diff_nd"}, Defaults)
	wantRefusal(t, err, "nondeterministic", "td_diff_ci", "name")
}

// D8: a type mismatch is refused, and the error says which column and why.
func TestRefusesNumericTypeMismatch(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_na, td_diff_nb")
	run("DROP TABLE IF EXISTS td_diff_na, td_diff_nb",
		"CREATE TABLE td_diff_na (id bigint PRIMARY KEY, amount numeric(18,2))",
		"CREATE TABLE td_diff_nb (id bigint PRIMARY KEY, amount numeric)",
		"INSERT INTO td_diff_na VALUES (1, 1.50)", "INSERT INTO td_diff_nb VALUES (1, 1.5)")
	_, err := Tables(context.Background(), Side{p, "td_diff_na"}, Side{p, "td_diff_nb"}, Defaults)
	wantRefusal(t, err, "amount", "numeric(18,2) on the source but numeric on the target", "rounded")
}

func TestRefusesColumnOnlyOnOneSide(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_ca, td_diff_cb")
	run("DROP TABLE IF EXISTS td_diff_ca, td_diff_cb",
		"CREATE TABLE td_diff_ca (id bigint PRIMARY KEY, a text)",
		"CREATE TABLE td_diff_cb (id bigint PRIMARY KEY, a text, extra text)")
	_, err := Tables(context.Background(), Side{p, "td_diff_ca"}, Side{p, "td_diff_cb"}, Defaults)
	wantRefusal(t, err, "extra", "only on the target")
}

// D2: numeric 1.0 and 1.00 are equal by default.
func TestNumericScaleIsNotADifference(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_sa, td_diff_sb")
	run("DROP TABLE IF EXISTS td_diff_sa, td_diff_sb",
		"CREATE TABLE td_diff_sa (id bigint PRIMARY KEY, amount numeric)",
		"CREATE TABLE td_diff_sb (id bigint PRIMARY KEY, amount numeric)",
		"INSERT INTO td_diff_sa VALUES (1, 1.0), (2, 2)", "INSERT INTO td_diff_sb VALUES (1, 1.00), (2, 2.000)")
	rows, err := Tables(context.Background(), Side{p, "td_diff_sa"}, Side{p, "td_diff_sb"}, Defaults)
	if err != nil || len(rows) != 0 {
		t.Fatalf("got %v, %v; want no differences", rows, err)
	}
}

// D3: the same text as one code point (é) and as two (e + combining accent)
// is a difference. Equal-looking, unequal bytes.
func TestNormalizationFormIsADifference(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_ua, td_diff_ub")
	run("DROP TABLE IF EXISTS td_diff_ua, td_diff_ub",
		"CREATE TABLE td_diff_ua (id bigint PRIMARY KEY, name text)",
		"CREATE TABLE td_diff_ub (id bigint PRIMARY KEY, name text)",
		"INSERT INTO td_diff_ua VALUES (1, E'\\u00e9')", "INSERT INTO td_diff_ub VALUES (1, E'e\\u0301')")
	rows, err := Tables(context.Background(), Side{p, "td_diff_ua"}, Side{p, "td_diff_ub"}, Defaults)
	if err != nil || len(rows) != 1 || rows[0].Kind != Changed {
		t.Fatalf("got %v, %v; want one changed row", rows, err)
	}
}

// F-3: FROM parent also reads the children, and the parent's primary key
// doesn't make keys unique across them, so duplicate keys would collapse.
func TestRefusesInheritanceParent(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_ic, td_diff_ip, td_diff_it")
	run("DROP TABLE IF EXISTS td_diff_ic, td_diff_ip, td_diff_it",
		"CREATE TABLE td_diff_ip (id bigint PRIMARY KEY, v text)",
		"CREATE TABLE td_diff_ic () INHERITS (td_diff_ip)",
		"CREATE TABLE td_diff_it (id bigint PRIMARY KEY, v text)",
		"INSERT INTO td_diff_ip VALUES (1, 'a')",
		"INSERT INTO td_diff_ic VALUES (1, 'a'), (2, 'b'), (2, 'b')",
		"INSERT INTO td_diff_it VALUES (1, 'a')")
	_, err := Tables(context.Background(), Side{p, "td_diff_ip"}, Side{p, "td_diff_it"}, Defaults)
	wantRefusal(t, err, "inheritance", "td_diff_ip")
	// The child on its own has no children, so it is fine to diff.
	if _, err := Tables(context.Background(), Side{p, "td_diff_it"}, Side{p, "td_diff_it"}, Defaults); err != nil {
		t.Fatalf("plain table refused: %v", err)
	}
}

// F-3's other half: declarative partitioning has a global primary key and is supported.
func TestPartitionedTableIsSupported(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_pp, td_diff_pt")
	run("DROP TABLE IF EXISTS td_diff_pp, td_diff_pt",
		"CREATE TABLE td_diff_pp (id bigint PRIMARY KEY, v text) PARTITION BY RANGE (id)",
		"CREATE TABLE td_diff_pp_lo PARTITION OF td_diff_pp FOR VALUES FROM (0) TO (100)",
		"CREATE TABLE td_diff_pp_hi PARTITION OF td_diff_pp FOR VALUES FROM (100) TO (200)",
		"CREATE TABLE td_diff_pt (id bigint PRIMARY KEY, v text)",
		"INSERT INTO td_diff_pp SELECT g, 'x' FROM generate_series(1, 199) g",
		"INSERT INTO td_diff_pt SELECT g, 'x' FROM generate_series(1, 199) g WHERE g <> 150")
	rows, err := Tables(context.Background(), Side{p, "td_diff_pp"}, Side{p, "td_diff_pt"}, Defaults)
	if err != nil || len(rows) != 1 || rows[0].Kind != Missing || rows[0].Key[0] != "150" {
		t.Fatalf("got %v, %v; want only 150 missing", rows, err)
	}
	t.Cleanup(func() { p.Exec(context.Background(), "DROP TABLE IF EXISTS td_diff_pp_lo, td_diff_pp_hi") })
}

// F-4: re-reads go out in batches. With a batch of 3, every candidate set
// of more than 3 rows takes several queries, and the answer must not change.
func TestReverifyInBatches(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	src, dst := pool(t, ua, nil), pool(t, ub, nil)

	old := reverifyBatch
	reverifyBatch = 3
	t.Cleanup(func() { reverifyBatch = old })

	var p *harness.Pair
	for seed := uint64(3_000_001); p == nil; seed++ {
		if seed > 3_000_020 {
			t.Fatal("no seed planted 20+ differences")
		}
		cand, err := harness.Build(ctx, a, harness.Case{Key: harness.KeyComposite, Seed: seed, Rows: 1500})
		if err != nil {
			t.Fatal(err)
		}
		if len(cand.Planted) >= 20 {
			p = cand
		} else {
			harness.Drop(ctx, a, cand)
		}
	}
	t.Cleanup(func() { harness.Drop(ctx, a, p); harness.Drop(ctx, b, p) })
	if err := harness.Mirror(ctx, a, b, p); err != nil {
		t.Fatal(err)
	}
	truth, err := harness.Oracle(ctx, a, p)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := Tables(ctx, Side{src, p.Source}, Side{dst, p.Target}, Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if fp, missed, wrong, unstable := score(rows, truth); fp+missed+wrong+unstable != 0 {
		t.Fatalf("batched re-read: fp=%d missed=%d wrongKind=%d unstable=%d of %d planted", fp, missed, wrong, unstable, len(truth))
	}
}

// Each pair of rows would hash the same if the joined encoding could be split
// more than one way: text without its length prefix (1, 2), columns without
// the separator (4; columns are joined in name order, so n and nb are
// adjacent), or a non-text NULL without its marker (5). Case 3 (empty text vs
// NULL) is a regression guard; the length prefix already separates it.
func TestEncodingIsUnambiguous(t *testing.T) {
	p, run := sameServer(t, "DROP TABLE IF EXISTS td_diff_ea, td_diff_eb")
	cols := "(id bigint PRIMARY KEY, t1 text, t2 text, n numeric, nb bytea, b bytea)"
	run("DROP TABLE IF EXISTS td_diff_ea, td_diff_eb",
		"CREATE TABLE td_diff_ea "+cols, "CREATE TABLE td_diff_eb "+cols,
		`INSERT INTO td_diff_ea VALUES
			(1, 'a,b', 'c', 1, NULL, NULL),
			(2, NULL, 'x', 1, NULL, NULL),
			(3, '', 'x', 1, NULL, NULL),
			(4, 'x', 'y', 12, '\x34', NULL),
			(5, 'x', 'y', 1, NULL, NULL)`,
		`INSERT INTO td_diff_eb VALUES
			(1, 'a', 'b,c', 1, NULL, NULL),
			(2, '~', 'x', 1, NULL, NULL),
			(3, NULL, 'x', 1, NULL, NULL),
			(4, 'x', 'y', 1234, '', NULL),
			(5, 'x', 'y', 1, NULL, '')`)
	rows, err := Tables(context.Background(), Side{p, "td_diff_ea"}, Side{p, "td_diff_eb"}, Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("got %d differences, want all 5 rows: %v", len(rows), rows)
	}
}

// Edge values for every separatorFree type. A type added to separatorFree
// without an entry here fails the test, so it can't skip the check.
var separatorFreeEdges = map[string][]string{
	"int2":        {"'-32768'", "'32767'", "'0'"},
	"int4":        {"'-2147483648'", "'2147483647'"},
	"int8":        {"'-9223372036854775808'", "'9223372036854775807'"},
	"bool":        {"true", "false"},
	"uuid":        {"'00000000-0000-0000-0000-000000000000'", "'ffffffff-ffff-ffff-ffff-ffffffffffff'"},
	"numeric":     {"'NaN'", "'Infinity'", "'-Infinity'", "'-0.000'", "'1e1000'", "'-1e-16383'", "'123.4500'"},
	"float4":      {"'NaN'", "'Infinity'", "'-Infinity'", "'-0'", "'1.4e-45'", "'3.4028235e38'"},
	"float8":      {"'NaN'", "'Infinity'", "'-Infinity'", "'-0'", "'5e-324'", "'1.7976931348623157e308'"},
	"timestamptz": {"'infinity'", "'-infinity'", "'4713-01-01 00:00:00+00 BC'", "'294276-12-31 23:59:59.999999+00'"},
	"timestamp":   {"'infinity'", "'-infinity'", "'4713-01-01 00:00:00 BC'", "'294276-12-31 23:59:59.999999'"},
	"date":        {"'infinity'", "'-infinity'", "'4713-01-01 BC'", "'5874897-12-31'"},
	"bytea":       {`'\x'`, `'\x00ff'`, `'\x2c7e3a'`},
}

// The joined row encoding is unambiguous only if no separatorFree type can
// produce ',', '~' or ':' (see separatorFree). Check every one at its edges.
func TestSeparatorFreeAlphabet(t *testing.T) {
	p, _ := sameServer(t)
	ok := regexp.MustCompile(`^[0-9A-Za-z.-]*$`)
	for typ, f := range separatorFree {
		if _, dup := lengthPrefixed[typ]; dup {
			t.Errorf("%s is in both separatorFree and lengthPrefixed", typ)
		}
		edges := separatorFreeEdges[typ]
		if len(edges) == 0 {
			t.Errorf("%s is in separatorFree but has no edge values in separatorFreeEdges", typ)
			continue
		}
		vals := make([]string, 0, len(edges)+1)
		for _, e := range append(edges, "NULL") {
			vals = append(vals, "("+e+"::"+typ+")")
		}
		q := "SELECT " + f(`"v"`) + " FROM (VALUES " + strings.Join(vals, ", ") + `) t("v")`
		rows, err := p.Query(context.Background(), q)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		var got []*string
		for rows.Next() {
			var s *string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		for i, s := range got {
			switch {
			case i == len(edges) && s != nil:
				t.Errorf("%s: NULL encodes as %q, want NULL (so it becomes '~')", typ, *s)
			case i < len(edges) && s == nil:
				t.Errorf("%s: %s encodes as NULL", typ, edges[i])
			case i < len(edges) && !ok.MatchString(*s):
				t.Errorf("%s: %s encodes as %q, outside [0-9A-Za-z.-]", typ, edges[i], *s)
			}
		}
	}
}
