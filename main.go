// Command tablediff reports which rows differ between a table in one
// Postgres database and the same table in another.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseArgs(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitSame
	}
	if err != nil {
		fmt.Fprintln(stderr, "tablediff:", err)
		return exitError
	}
	fmt.Fprintf(stderr, "tablediff: diffing %s is not implemented yet\n", cfg.table)
	return exitError
}

func parseArgs(args []string, stderr io.Writer) (config, error) {
	fs := flag.NewFlagSet("tablediff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: tablediff -table NAME SOURCE_URL TARGET_URL")
		fs.PrintDefaults()
	}
	var cfg config
	fs.StringVar(&cfg.table, "table", "", "table to compare, optionally schema-qualified (required)")
	if err := fs.Parse(args); err != nil {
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
