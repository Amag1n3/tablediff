// Package harness builds pairs of Postgres tables with planted, known
// differences, so the diff engine can be scored against ground truth.
//
// Every pair is a source table and a target table on one server. The target
// is the source with rows deleted, inserted and updated, and with every row
// written in a different but equal form: numerics with extra trailing zeros,
// 0 as -0, timestamps rendered in another time zone, text under another
// collation. A correct differ reports the planted rows and nothing else.
package harness

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// KeyKind is the shape of a pair's primary key.
type KeyKind string

const (
	KeyInt       KeyKind = "int"       // id bigint
	KeyUUID      KeyKind = "uuid"      // id uuid
	KeyComposite KeyKind = "composite" // (tenant int, id uuid)
	KeyText      KeyKind = "text"      // id text, collated "C" on the source and ICU "en" on the target
)

var KeyKinds = []KeyKind{KeyInt, KeyUUID, KeyComposite, KeyText}

// Kind says how a row differs. Names take the source's point of view.
type Kind string

const (
	Missing Kind = "missing" // only in the source
	Extra   Kind = "extra"   // only in the target
	Changed Kind = "changed" // in both, some column differs
)

// Case identifies one reproducible pair: the same Case always builds the
// same rows and the same planted differences.
type Case struct {
	Key  KeyKind
	Seed uint64
	Rows int // source rows
}

func (c Case) String() string { return fmt.Sprintf("%s/seed=%d/rows=%d", c.Key, c.Seed, c.Rows) }

// Pair is a built Case.
type Pair struct {
	Case
	Source, Target string // table names on the build server
	KeyCols        []string
	TargetZone     string          // time zone the target's timestamps were written in
	Planted        map[string]Kind // KeyString(key) -> kind
	Noise          int             // unchanged target rows written in an equal-but-different form

	targetDDL string
}

// KeyString joins key column values, each in its Postgres ::text form.
func KeyString(cols []string) string { return strings.Join(cols, "\t") }

const (
	sourceCollation = "C"
	targetCollation = "en-x-icu"
)

// Zones with half-hour, quarter-hour and DST offsets.
var targetZones = []string{"Asia/Kolkata", "America/St_Johns", "Pacific/Chatham", "UTC"}

type row struct {
	key  []string
	num  string // numeric literal exactly as written
	f8   float64
	ts   time.Time
	txt  string
	note *string // nil is NULL
}

// Build creates the pair's two tables on conn, replacing any earlier copy.
func Build(ctx context.Context, conn *pgx.Conn, c Case) (*Pair, error) {
	if !slices.Contains(KeyKinds, c.Key) {
		return nil, fmt.Errorf("unknown key kind %q", c.Key)
	}
	if c.Rows < 1 {
		return nil, fmt.Errorf("rows must be positive, got %d", c.Rows)
	}
	g := &gen{r: rand.New(rand.NewPCG(c.Seed, uint64(slices.Index(KeyKinds, c.Key)))), kind: c.Key, used: map[string]bool{}}
	p := &Pair{
		Case:       c,
		Source:     fmt.Sprintf("td_%s_%d_src", c.Key, c.Seed),
		Target:     fmt.Sprintf("td_%s_%d_dst", c.Key, c.Seed),
		KeyCols:    []string{"id"},
		TargetZone: targetZones[g.r.IntN(len(targetZones))],
		Planted:    map[string]Kind{},
	}
	if c.Key == KeyComposite {
		p.KeyCols = []string{"tenant", "id"}
	}
	zone, err := time.LoadLocation(p.TargetZone)
	if err != nil {
		return nil, err
	}

	src := make([]row, c.Rows)
	for i := range src {
		src[i] = g.row()
	}
	if c.Key == KeyInt {
		// Index order is key order only for int keys; it lets clustered
		// deletes below cut a real gap in the key space.
		slices.SortFunc(src, func(a, b row) int { return cmpInt(a.key[0], b.key[0]) })
	}

	nDel, nUpd, nIns := g.count(c.Rows), g.count(c.Rows), g.count(c.Rows)
	nDel = min(nDel, c.Rows)
	nUpd = min(nUpd, c.Rows-nDel)
	idx := g.r.Perm(c.Rows)
	deleted := map[int]bool{}
	if g.r.IntN(3) == 0 { // a contiguous run of deletes: a key gap
		start := g.r.IntN(c.Rows - nDel + 1)
		for i := start; i < start+nDel; i++ {
			deleted[i] = true
		}
	} else {
		for _, i := range idx[:nDel] {
			deleted[i] = true
		}
	}
	updated := map[int]bool{}
	for _, i := range idx {
		if len(updated) == nUpd {
			break
		}
		if !deleted[i] {
			updated[i] = true
		}
	}

	var dst []row
	var dstNum []string // numeric literal as written on the target, may differ from row.num
	var dstNegZero []bool
	for i, r := range src {
		if deleted[i] {
			p.Planted[KeyString(r.key)] = Missing
			continue
		}
		t := r
		if updated[i] {
			g.update(&t)
			p.Planted[KeyString(r.key)] = Changed
		}
		num, negZero := t.num, false
		if g.r.IntN(2) == 0 {
			num = rescale(num, 1+g.r.IntN(3))
		}
		if t.f8 == 0 && g.r.IntN(2) == 0 {
			negZero = true
		}
		if !updated[i] && (num != t.num || negZero) {
			p.Noise++
		}
		dst, dstNum, dstNegZero = append(dst, t), append(dstNum, num), append(dstNegZero, negZero)
	}
	for range nIns {
		r := g.row()
		if c.Key == KeyInt {
			r.key = g.intKeyBelow(g.nextID + 1000) // land inserts inside the key range too, not only past the end
		}
		p.Planted[KeyString(r.key)] = Extra
		dst, dstNum, dstNegZero = append(dst, r), append(dstNum, r.num), append(dstNegZero, false)
	}
	// Physical order should not matter to a differ, so don't let it match.
	order := g.r.Perm(len(dst))

	var srcBuf, dstBuf bytes.Buffer
	for _, r := range src {
		writeRow(&srcBuf, r, r.num, false, time.UTC)
	}
	for _, i := range order {
		writeRow(&dstBuf, dst[i], dstNum[i], dstNegZero[i], zone)
	}

	srcDDL := ddl(p.Source, c.Key, sourceCollation)
	p.targetDDL = ddl(p.Target, c.Key, targetCollation)
	for _, stmt := range []string{"DROP TABLE IF EXISTS " + p.Source, "DROP TABLE IF EXISTS " + p.Target, srcDDL, p.targetDDL} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return nil, fmt.Errorf("%s: %w", stmt, err)
		}
	}
	if err := copyText(ctx, conn, p.Source, &srcBuf); err != nil {
		return nil, err
	}
	if err := copyText(ctx, conn, p.Target, &dstBuf); err != nil {
		return nil, err
	}
	return p, nil
}

// Oracle computes the answer key with a FULL OUTER JOIN on the build server,
// using Postgres equality per column: 1.0 = 1.00, -0 = 0, NaN = NaN, and
// timestamps compare as instants. Text compares byte-wise, so the two
// tables' collations don't matter.
func Oracle(ctx context.Context, conn *pgx.Conn, p *Pair) (map[string]Kind, error) {
	col := func(side, c string) string {
		if c == "txt" || (c == "id" && p.Key == KeyText) {
			return side + "." + c + ` COLLATE "C"`
		}
		return side + "." + c
	}
	var sel, on []string
	for _, side := range []string{"s", "t"} {
		for _, k := range p.KeyCols {
			sel = append(sel, side+"."+k+"::text")
		}
	}
	for _, k := range p.KeyCols {
		on = append(on, col("s", k)+" = "+col("t", k))
	}
	var differs []string
	for _, c := range []string{"num", "f8", "ts", "txt", "note"} {
		differs = append(differs, col("s", c)+" IS DISTINCT FROM "+col("t", c))
	}
	k0 := p.KeyCols[0]
	q := fmt.Sprintf("SELECT %s FROM %s s FULL OUTER JOIN %s t ON %s WHERE s.%s IS NULL OR t.%s IS NULL OR %s",
		strings.Join(sel, ", "), p.Source, p.Target, strings.Join(on, " AND "), k0, k0, strings.Join(differs, " OR "))

	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	n := len(p.KeyCols)
	vals := make([]*string, 2*n)
	dests := make([]any, 2*n)
	for i := range vals {
		dests[i] = &vals[i]
	}
	got := map[string]Kind{}
	for rows.Next() {
		if err := rows.Scan(dests...); err != nil {
			return nil, err
		}
		s, t := vals[:n], vals[n:]
		kind, key := Changed, s
		switch {
		case s[0] == nil:
			kind, key = Extra, t
		case t[0] == nil:
			kind = Missing
		}
		cols := make([]string, n)
		for i, v := range key {
			cols[i] = *v
		}
		got[KeyString(cols)] = kind
	}
	return got, rows.Err()
}

// Mirror copies the pair's target table from one server to another in
// binary COPY format, which preserves every value exactly.
func Mirror(ctx context.Context, from, to *pgx.Conn, p *Pair) error {
	for _, stmt := range []string{"DROP TABLE IF EXISTS " + p.Target, p.targetDDL} {
		if _, err := to.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	pr, pw := io.Pipe()
	go func() {
		_, err := from.PgConn().CopyTo(ctx, pw, "COPY "+p.Target+" TO STDOUT (FORMAT binary)")
		pw.CloseWithError(err)
	}()
	_, err := to.PgConn().CopyFrom(ctx, pr, "COPY "+p.Target+" FROM STDIN (FORMAT binary)")
	pr.CloseWithError(err) // unblocks the writer if CopyFrom stopped early
	return err
}

// Drop removes the pair's tables from conn.
func Drop(ctx context.Context, conn *pgx.Conn, p *Pair) error {
	_, err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+p.Source+", "+p.Target)
	return err
}

func ddl(table string, k KeyKind, collation string) string {
	key := map[KeyKind]string{
		KeyInt:       "id bigint, PRIMARY KEY (id)",
		KeyUUID:      "id uuid, PRIMARY KEY (id)",
		KeyComposite: "tenant int, id uuid, PRIMARY KEY (tenant, id)",
		KeyText:      fmt.Sprintf("id text COLLATE %q, PRIMARY KEY (id)", collation),
	}[k]
	// Unconstrained numeric keeps the scale as written, so 1.5 and 1.50 differ in storage.
	return fmt.Sprintf("CREATE TABLE %s (%s, num numeric, f8 double precision, ts timestamptz, txt text COLLATE %q, note text)",
		table, key, collation)
}

type gen struct {
	r      *rand.Rand
	kind   KeyKind
	used   map[string]bool
	nextID int64
}

// count picks how many rows to plant for one kind of difference. Zero is
// common on purpose: identical tables must also come out clean.
func (g *gen) count(rows int) int {
	rates := []float64{0, 0, 0.001, 0.01, 0.05, 0.3}
	return int(math.Round(rates[g.r.IntN(len(rates))] * float64(rows)))
}

func (g *gen) row() row {
	r := row{key: g.key(), num: g.num(), f8: g.f8(), ts: g.ts(), txt: g.text(12)}
	switch g.r.IntN(3) {
	case 0: // NULL
	case 1:
		r.note = new(string)
	default:
		s := g.text(6) + "x"
		r.note = &s
	}
	return r
}

func (g *gen) key() []string {
	for {
		var k []string
		switch g.kind {
		case KeyInt:
			g.nextID += 1 + g.r.Int64N(3)
			if g.r.IntN(5000) == 0 {
				g.nextID += 1_000_000
			}
			k = []string{strconv.FormatInt(g.nextID, 10)}
		case KeyUUID:
			k = []string{g.uuid()}
		case KeyComposite:
			k = []string{strconv.Itoa(1 + g.r.IntN(5)), g.uuid()}
		case KeyText:
			k = []string{g.text(8) + "k"}
		}
		if s := KeyString(k); !g.used[s] {
			g.used[s] = true
			return k
		}
	}
}

func (g *gen) intKeyBelow(n int64) []string {
	for {
		k := []string{strconv.FormatInt(1+g.r.Int64N(n), 10)}
		if s := KeyString(k); !g.used[s] {
			g.used[s] = true
			return k
		}
	}
}

func (g *gen) uuid() string {
	var b [16]byte
	for i := range b {
		b[i] = byte(g.r.UintN(256))
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Letters whose order differs between "C" and ICU, plus a precomposed é.
var alphabet = []string{"a", "A", "b", "B", "z", "Z", "é", "E", "ß", "ä", "0", " ", "-"}

func (g *gen) text(maxLen int) string {
	var sb strings.Builder
	for range g.r.IntN(maxLen + 1) {
		sb.WriteString(alphabet[g.r.IntN(len(alphabet))])
	}
	return sb.String()
}

// num returns a literal with no trailing fractional zeros, so rescale can
// add some without changing the value.
func (g *gen) num() string {
	switch g.r.IntN(4) {
	case 0:
		return "0"
	case 1:
		return strconv.FormatInt(g.r.Int64N(2_000_000)-1_000_000, 10)
	case 2:
		return "123456789012345678901234.5678901234567891"
	default:
		frac := strconv.FormatInt(1+g.r.Int64N(999_999), 10)
		return fmt.Sprintf("%d.%s", g.r.Int64N(100_000)-50_000, strings.TrimRight(frac, "0"))
	}
}

func (g *gen) f8() float64 {
	switch g.r.IntN(9) {
	case 0:
		return 0
	case 1:
		return math.NaN()
	case 2:
		return math.Inf(1 - 2*g.r.IntN(2))
	case 3:
		return math.Nextafter(0.3, 1) // 0.30000000000000004, what 0.1+0.2 gives at run time
	case 4:
		return 5e-324 // smallest subnormal
	case 5:
		return math.MaxFloat64
	default:
		return g.r.NormFloat64() * 1e6
	}
}

func (g *gen) ts() time.Time {
	const lo, hi = 946684800_000000, 1893456000_000000 // 2000-01-01 .. 2030-01-01 UTC, in µs
	return time.UnixMicro(lo + g.r.Int64N(hi-lo)).UTC()
}

// update changes one column to a value Postgres considers different, by the
// smallest step that type allows.
func (g *gen) update(r *row) {
	switch g.r.IntN(5) {
	case 0:
		if strings.Contains(r.num, ".") {
			r.num += "1"
		} else {
			r.num += ".1"
		}
	case 1:
		switch {
		case math.IsNaN(r.f8):
			r.f8 = 1
		case math.IsInf(r.f8, 0):
			r.f8 = math.Copysign(math.MaxFloat64, r.f8)
		default:
			r.f8 = math.Nextafter(r.f8, math.Inf(1)) // one ulp
		}
	case 2:
		r.ts = r.ts.Add(time.Microsecond)
	case 3:
		if strings.Contains(r.txt, "é") {
			r.txt = strings.Replace(r.txt, "é", "e\u0301", 1) // renders the same, different bytes
		} else {
			r.txt += "x"
		}
	default:
		if r.note == nil {
			r.note = new(string) // NULL -> ''
		} else {
			r.note = nil // '' or a word -> NULL
		}
	}
}

// rescale appends zeros to a numeric literal's fraction: same value, new scale.
func rescale(num string, zeros int) string {
	if !strings.Contains(num, ".") {
		num += "."
	}
	return num + strings.Repeat("0", zeros)
}

func cmpInt(a, b string) int {
	x, _ := strconv.ParseInt(a, 10, 64)
	y, _ := strconv.ParseInt(b, 10, 64)
	return cmp.Compare(x, y)
}

func writeRow(w *bytes.Buffer, r row, num string, negZero bool, zone *time.Location) {
	f := formatFloat(r.f8)
	if negZero {
		f = "-0"
	}
	fields := append(slices.Clone(r.key), num, f, r.ts.In(zone).Format("2006-01-02 15:04:05.999999-07:00"), r.txt)
	for _, s := range fields {
		w.WriteString(copyEscape(s))
		w.WriteByte('\t')
	}
	if r.note == nil {
		w.WriteString(`\N`)
	} else {
		w.WriteString(copyEscape(*r.note))
	}
	w.WriteByte('\n')
}

func formatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(f, 'g', -1, 64) // shortest form that round-trips
}

var copyEscaper = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`)

func copyEscape(s string) string { return copyEscaper.Replace(s) }

func copyText(ctx context.Context, conn *pgx.Conn, table string, data io.Reader) error {
	_, err := conn.PgConn().CopyFrom(ctx, data, "COPY "+table+" FROM STDIN")
	if err != nil {
		return fmt.Errorf("copy into %s: %w", table, err)
	}
	return nil
}
