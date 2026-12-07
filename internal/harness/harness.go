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
	TargetZone     string          // time zone the target's timestamptz literals were written in
	Planted        map[string]Kind // KeyString(key) -> kind
	// Noise counts, per trap, the unchanged rows whose stored target value is
	// equal to the source's but not identical to it (numeric 1.5 vs 1.50, float
	// -0 vs 0, bpchar 'a' vs 'a  '). A gate that sees none of a trap has not
	// tested it, so the gate fails on a zero here.
	Noise map[string]int

	targetDDL string
}

// KeyString joins key column values, each in its Postgres ::text form.
func KeyString(cols []string) string { return strings.Join(cols, "\t") }

const (
	sourceCollation = "C"
	targetCollation = "en-x-icu"
)

// Zones with half-hour, quarter-hour and DST offsets. Postgres stores a
// timestamptz as a UTC instant, so the zone a literal was written in leaves no
// trace in storage; it only tests that input parsing honours the offset. The
// session-TimeZone hazard is covered in internal/diff by giving the two sides'
// connections different TimeZone settings.
var targetZones = []string{"Asia/Kolkata", "America/St_Johns", "Pacific/Chatham", "UTC"}

// Noise trap names, as they appear in Pair.Noise.
const (
	TrapNumericScale  = "numeric-scale"
	TrapFloat8NegZero = "float8-negzero"
	TrapFloat4NegZero = "float4-negzero"
	TrapBpcharPad     = "bpchar-padding"
)

// Traps lists every noise trap the harness plants.
var Traps = []string{TrapNumericScale, TrapFloat8NegZero, TrapFloat4NegZero, TrapBpcharPad}

// UnfiredTraps returns the traps with a zero count in noise, in Traps order.
// A harness that stopped planting a trap would otherwise pass every gate.
func UnfiredTraps(noise map[string]int) []string {
	var out []string
	for _, t := range Traps {
		if noise[t] == 0 {
			out = append(out, t)
		}
	}
	return out
}

type row struct {
	key  []string
	num  string // numeric literal exactly as written
	f8   float64
	ts   time.Time
	txt  string
	f4   float32
	tsn  string // timestamp literal
	d    string // date literal
	b    string // bytea as hex digits, no \x
	bNil bool   // b is NULL
	bp   string // bpchar, never ends in a space
	vc   string // varchar
	bl   bool
	i2   int64
	i4   int64
	i8   int64
	u    string  // uuid, non-key
	note *string // nil is NULL
}

// form is how a row is written to the target: equal in value to row, but
// with a different stored representation where Postgres allows one.
type form struct {
	num   string
	negF8 bool
	negF4 bool
	bpPad string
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
	p.Noise = map[string]int{}
	zone, err := time.LoadLocation(p.TargetZone)
	if err != nil {
		return nil, err
	}

	src := make([]row, c.Rows)
	for i := range src {
		src[i] = g.row()
	}
	if c.Rows >= 100 {
		// Keys at the ends of their types, where range bounds and casts break first.
		for i, k := range g.extremeKeys() {
			g.used[KeyString(k)] = true
			src[i].key = k
		}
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
	var forms []form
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
		f := form{num: t.num}
		if g.r.IntN(2) == 0 {
			f.num = rescale(t.num, 1+g.r.IntN(3))
		}
		f.negF8 = t.f8 == 0 && g.r.IntN(2) == 0
		f.negF4 = t.f4 == 0 && g.r.IntN(2) == 0
		if g.r.IntN(2) == 0 {
			f.bpPad = strings.Repeat(" ", 1+g.r.IntN(3))
		}
		if !updated[i] {
			// An updated row's differences are real, so it says nothing about noise.
			if f.num != t.num {
				p.Noise[TrapNumericScale]++
			}
			if f.negF8 {
				p.Noise[TrapFloat8NegZero]++
			}
			if f.negF4 {
				p.Noise[TrapFloat4NegZero]++
			}
			if f.bpPad != "" {
				p.Noise[TrapBpcharPad]++
			}
		}
		dst, forms = append(dst, t), append(forms, f)
	}
	for range nIns {
		r := g.row()
		if c.Key == KeyInt {
			r.key = g.intKeyBelow(g.nextID + 1000) // land inserts inside the key range too, not only past the end
		}
		p.Planted[KeyString(r.key)] = Extra
		dst, forms = append(dst, r), append(forms, form{num: r.num})
	}
	// Physical order should not matter to a differ, so don't let it match.
	order := g.r.Perm(len(dst))

	var srcBuf, dstBuf bytes.Buffer
	for _, r := range src {
		writeRow(&srcBuf, r, form{num: r.num}, time.UTC)
	}
	for _, i := range order {
		writeRow(&dstBuf, dst[i], forms[i], zone)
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
		if c == "txt" || c == "vc" || c == "bp" || (c == "id" && p.Key == KeyText) {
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
	for _, c := range []string{"num", "f8", "ts", "txt", "f4", "tsn", "d", "b", "bp", "vc", "bl", "i2", "i4", "i8", "u", "note"} {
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
	copyErr := make(chan error, 1)
	go func() {
		_, err := from.PgConn().CopyTo(ctx, pw, "COPY "+p.Target+" TO STDOUT (FORMAT binary)")
		pw.CloseWithError(err)
		copyErr <- err
	}()
	_, inErr := to.PgConn().CopyFrom(ctx, pr, "COPY "+p.Target+" FROM STDIN (FORMAT binary)")
	// If CopyFrom stopped early, keep reading so CopyTo can finish cleanly, then
	// wait for it: until it returns it owns `from`, and a caller that reuses
	// `from` after an error would race with it.
	io.Copy(io.Discard, pr)
	outErr := <-copyErr
	if outErr != nil { // the root cause: CopyFrom's error is usually just the broken pipe
		return fmt.Errorf("copy out of %s: %w", p.Target, outErr)
	}
	return inErr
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
	// One column per type encode() accepts, so each branch of it is scored.
	return fmt.Sprintf(`CREATE TABLE %s (%s, num numeric, f8 double precision, ts timestamptz, txt text COLLATE %q,
		f4 real, tsn timestamp, d date, b bytea, bp bpchar, vc varchar, bl boolean, i2 smallint, i4 integer, i8 bigint, u uuid, note text)`,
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
	r := row{key: g.key(), num: g.num(), f8: g.f8(), ts: g.ts(), txt: g.text(12),
		f4: g.f4(), tsn: g.tsn(), d: g.date(), b: g.bytea(), bp: strings.TrimRight(g.text(4), " "), vc: g.text(10),
		bNil: g.r.IntN(8) == 0, bl: g.r.IntN(2) == 0, i2: g.int(math.MaxInt16), i4: g.int(math.MaxInt32), i8: g.int(math.MaxInt64), u: g.uuid()}
	switch g.r.IntN(4) {
	case 0: // NULL
	case 1:
		r.note = new(string)
	case 2:
		s := "~" // the NULL marker as text
		r.note = &s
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

// extremeKeys returns keys at the ends of the key type's range.
func (g *gen) extremeKeys() [][]string {
	const nilUUID, maxUUID = "00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff"
	switch g.kind {
	case KeyInt:
		return [][]string{{strconv.FormatInt(math.MinInt64, 10)}, {strconv.FormatInt(math.MaxInt64, 10)}, {"-1"}, {"0"}}
	case KeyUUID:
		return [][]string{{nilUUID}, {maxUUID}}
	case KeyComposite:
		return [][]string{{strconv.Itoa(math.MinInt32), nilUUID}, {strconv.Itoa(math.MaxInt32), maxUUID}, {"0", nilUUID}, {"-1", maxUUID}}
	}
	return nil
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

// Letters whose order differs between "C" and ICU, a precomposed é, and the
// row encoding's separator, NULL marker, length delimiter and a digit.
var alphabet = []string{"a", "A", "b", "B", "z", "Z", "é", "E", "ß", "ä", "0", " ", "-", ",", "~", ":", "1"}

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

func (g *gen) f4() float32 {
	switch g.r.IntN(9) {
	case 0:
		return 0
	case 1:
		return float32(math.NaN())
	case 2:
		return float32(math.Inf(1 - 2*g.r.IntN(2)))
	case 3:
		return math.SmallestNonzeroFloat32
	case 4:
		return math.MaxFloat32
	default:
		return float32(g.r.NormFloat64() * 1e3)
	}
}

const (
	tsLayout   = "2006-01-02 15:04:05.999999"
	dateLayout = "2006-01-02"
)

// Specials are written as Postgres spells them, so they stay strings.
var tsSpecials = []string{"infinity", "-infinity", "4713-01-01 00:00:00 BC"}
var dateSpecials = []string{"infinity", "-infinity", "4713-01-01 BC"}

func (g *gen) tsn() string {
	if g.r.IntN(12) == 0 {
		return tsSpecials[g.r.IntN(len(tsSpecials))]
	}
	return g.ts().Format(tsLayout)
}

func (g *gen) date() string {
	if g.r.IntN(12) == 0 {
		return dateSpecials[g.r.IntN(len(dateSpecials))]
	}
	return g.ts().Format(dateLayout)
}

func (g *gen) bytea() string {
	b := make([]byte, g.r.IntN(6)) // includes empty
	for i := range b {
		b[i] = byte(g.r.UintN(256))
	}
	return fmt.Sprintf("%x", b)
}

// int returns 0, +-1, an extreme, or a random value within +-max.
func (g *gen) int(max int64) int64 {
	switch g.r.IntN(8) {
	case 0:
		return max
	case 1:
		return -max - 1
	case 2:
		return 0
	}
	return g.r.Int64N(max/2) * (1 - 2*int64(g.r.IntN(2)))
}

// update changes one column to a value Postgres considers different, by the
// smallest step that type allows.
func (g *gen) update(r *row) {
	switch g.r.IntN(17) {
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
	case 4:
		f := float64(r.f4)
		switch {
		case math.IsNaN(f):
			r.f4 = 1
		case math.IsInf(f, 0):
			r.f4 = float32(math.Copysign(math.MaxFloat32, f))
		default:
			r.f4 = math.Nextafter32(r.f4, float32(math.Inf(1)))
		}
	case 5:
		if i := slices.Index(tsSpecials, r.tsn); i >= 0 {
			r.tsn = "2000-01-01 00:00:00"
		} else {
			t, _ := time.Parse(tsLayout, r.tsn)
			r.tsn = t.Add(time.Microsecond).Format(tsLayout)
		}
	case 6:
		if slices.Contains(dateSpecials, r.d) {
			r.d = "2000-01-01"
		} else {
			t, _ := time.Parse(dateLayout, r.d)
			r.d = t.AddDate(0, 0, 1).Format(dateLayout)
		}
	case 7:
		switch {
		case r.bNil:
			r.bNil, r.b = false, "" // NULL -> empty
		case r.b == "" && g.r.IntN(2) == 0:
			r.bNil = true // empty -> NULL
		default:
			r.b += "00" // one more byte; from empty this is the first byte
		}
	case 8:
		r.bp += "q"
	case 9:
		r.vc += "v"
	case 10:
		r.bl = !r.bl
	case 11:
		r.i2 = stepInt(r.i2, math.MaxInt16)
	case 12:
		r.i4 = stepInt(r.i4, math.MaxInt32)
	case 13:
		r.i8 = stepInt(r.i8, math.MaxInt64)
	case 14:
		r.u = flipFirst(r.u)
	case 15:
		// i2 and i4 are adjacent in the encoding; move digits across the
		// boundary so only the separator tells the rows apart.
		if !shiftDigits(g, r) {
			r.i2 = stepInt(r.i2, math.MaxInt16)
		}
	default:
		if r.note == nil {
			r.note = new(string) // NULL -> ''
		} else {
			r.note = nil // '' or a word -> NULL
		}
	}
}

// shiftDigits re-splits i2||i4 at another point that still gives canonical
// int2 and int4 literals.
func shiftDigits(g *gen, r *row) bool {
	a := strconv.FormatInt(r.i2, 10)
	s := a + strconv.FormatInt(r.i4, 10)
	var splits [][2]int64
	for k := 1; k < len(s); k++ {
		x, err1 := strconv.ParseInt(s[:k], 10, 16)
		y, err2 := strconv.ParseInt(s[k:], 10, 32)
		if k != len(a) && err1 == nil && err2 == nil &&
			strconv.FormatInt(x, 10) == s[:k] && strconv.FormatInt(y, 10) == s[k:] {
			splits = append(splits, [2]int64{x, y})
		}
	}
	if len(splits) == 0 {
		return false
	}
	p := splits[g.r.IntN(len(splits))]
	r.i2, r.i4 = p[0], p[1]
	return true
}

func stepInt(v, max int64) int64 {
	if v == max {
		return v - 1
	}
	return v + 1
}

func flipFirst(u string) string {
	if u[0] == '0' {
		return "1" + u[1:]
	}
	return "0" + u[1:]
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

func writeRow(w *bytes.Buffer, r row, f form, zone *time.Location) {
	f8, f4 := formatFloat(r.f8, 64), formatFloat(float64(r.f4), 32)
	if f.negF8 {
		f8 = "-0"
	}
	if f.negF4 {
		f4 = "-0"
	}
	fields := append(slices.Clone(r.key), f.num, f8, r.ts.In(zone).Format("2006-01-02 15:04:05.999999-07:00"), r.txt,
		f4, r.tsn, r.d, `\x`+r.b, r.bp+f.bpPad, r.vc, strconv.FormatBool(r.bl),
		strconv.FormatInt(r.i2, 10), strconv.FormatInt(r.i4, 10), strconv.FormatInt(r.i8, 10), r.u)
	for i := range fields {
		fields[i] = copyEscape(fields[i])
	}
	if r.bNil {
		fields[len(r.key)+7] = `\N`
	}
	for _, s := range fields {
		w.WriteString(s)
		w.WriteByte('\t')
	}
	if r.note == nil {
		w.WriteString(`\N`)
	} else {
		w.WriteString(copyEscape(*r.note))
	}
	w.WriteByte('\n')
}

func formatFloat(f float64, bits int) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(f, 'g', -1, bits) // shortest form that round-trips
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
