// Command tablediff reports which rows differ between a table in one
// Postgres database and the same table in another.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Amag1n3/tablediff/internal/diff"
)

// Exit codes follow diff(1): 0 same, 1 different, 2 trouble.
const (
	exitSame  = 0
	exitDiff  = 1
	exitError = 2
)

type config struct {
	sourceURL string
	targetURL string
	table     string
	opt       diff.Options
}

func main() {
	// Cancelling the context makes pgx send a cancel request, so a Ctrl-C
	// doesn't leave a long scan running on a production server.
	ctx, stop := stopOnFirst(context.Background())
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// stopOnFirst unregisters the SIGINT/SIGTERM handlers as soon as the first
// signal arrives, so a second Ctrl-C uses Go's default and kills the process.
// NotifyContext alone would keep swallowing signals until stop() ran after
// run returned, and a hung pool.Close() would ignore Ctrl-C.
func stopOnFirst(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	go func() { <-ctx.Done(); stop() }()
	return ctx, stop
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cfg, err := parseArgs(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitSame
	}
	if err != nil {
		fmt.Fprintln(stderr, "tablediff:", err)
		return exitError
	}
	rows, err := compare(ctx, cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tablediff:", err)
		return exitError
	}
	counts := map[diff.Kind]int{}
	for _, r := range rows {
		counts[r.Kind]++
		fmt.Fprintf(stdout, "%s %s\n", marks[r.Kind], strings.Join(r.Key, ","))
	}
	fmt.Fprintf(stderr, "%d rows differ: %d missing, %d extra, %d changed, %d unstable\n", len(rows),
		counts[diff.Missing], counts[diff.Extra], counts[diff.Changed], counts[diff.Unstable])
	if len(rows) > 0 {
		return exitDiff
	}
	return exitSame
}

// marks reads like a patch from source to target.
var marks = map[diff.Kind]string{diff.Missing: "-", diff.Extra: "+", diff.Changed: "~", diff.Unstable: "?"}

func compare(ctx context.Context, cfg config) ([]diff.Row, error) {
	src, err := openPool(ctx, cfg.sourceURL, cfg.opt.Workers)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	defer src.Close()
	dst, err := openPool(ctx, cfg.targetURL, cfg.opt.Workers)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	defer dst.Close()
	return diff.Tables(ctx, diff.Side{Pool: src, Table: cfg.table}, diff.Side{Pool: dst, Table: cfg.table}, cfg.opt)
}

// Each worker holds at most one connection per side.
func openPool(ctx context.Context, url string, workers int) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	pc.MaxConns = int32(workers)
	return pgxpool.NewWithConfig(ctx, pc)
}

func parseArgs(args []string, stderr io.Writer) (config, error) {
	fs := flag.NewFlagSet("tablediff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: tablediff -table NAME [flags] SOURCE_URL TARGET_URL")
		fmt.Fprintln(stderr, "output: '-' only in source, '+' only in target, '~' changed, '?' kept changing")
		fs.PrintDefaults()
	}
	cfg := config{opt: diff.Defaults}
	fs.StringVar(&cfg.table, "table", "", "table to compare, optionally schema-qualified (required)")
	fs.IntVar(&cfg.opt.Workers, "workers", cfg.opt.Workers, "range checks in flight; also connections per side")
	fs.IntVar(&cfg.opt.Factor, "factor", cfg.opt.Factor, "pieces per split of a mismatched range")
	fs.IntVar(&cfg.opt.Leaf, "leaf", cfg.opt.Leaf, "row count at which a range is compared row by row")
	fs.IntVar(&cfg.opt.Rechecks, "rechecks", cfg.opt.Rechecks, "re-reads of a differing row before it is reported as unstable; by default the first is a second pass over mismatched ranges")
	fs.BoolVar(&cfg.opt.NoRangeRecheck, "no-range-recheck", cfg.opt.NoRangeRecheck, "skip the second pass over mismatched ranges; all -rechecks re-reads are by key, for rows already flagged in the first pass")
	fs.DurationVar(&cfg.opt.RecheckDelay, "recheck-delay", cfg.opt.RecheckDelay, "pause before each re-read round; use about 1s when the target is a replica")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if err := cfg.opt.Validate(); err != nil {
		return config{}, err
	}
	if fs.NArg() != 2 {
		return config{}, fmt.Errorf("want SOURCE_URL and TARGET_URL, got %d argument(s)", fs.NArg())
	}
	if cfg.table == "" {
		return config{}, errors.New("-table is required")
	}
	cfg.sourceURL, cfg.targetURL = fs.Arg(0), fs.Arg(1)
	return cfg, nil
}
