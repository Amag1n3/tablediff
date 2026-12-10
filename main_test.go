package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Amag1n3/tablediff/internal/diff"
)

func TestParseArgs(t *testing.T) {
	cfg, err := parseArgs([]string{"-table", "public.tx", "postgres://a", "postgres://b"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := config{sourceURL: "postgres://a", targetURL: "postgres://b", table: "public.tx", opt: diff.Defaults}
	if cfg != want {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestParseArgsRejectsBadInput(t *testing.T) {
	for name, args := range map[string][]string{
		"no table":     {"postgres://a", "postgres://b"},
		"one url":      {"-table", "tx", "postgres://a"},
		"three urls":   {"-table", "tx", "a", "b", "c"},
		"unknown flag": {"-nope", "a", "b"},
	} {
		if _, err := parseArgs(args, io.Discard); err == nil {
			t.Errorf("%s: want error, got nil", name)
		}
	}
}

func TestRunExitCodes(t *testing.T) {
	if got := run(context.Background(), []string{"-h"}, io.Discard, io.Discard); got != exitSame {
		t.Errorf("-h: exit %d, want %d", got, exitSame)
	}
	if got := run(context.Background(), nil, io.Discard, io.Discard); got != exitError {
		t.Errorf("no args: exit %d, want %d", got, exitError)
	}
}

func TestParseArgsTuning(t *testing.T) {
	cfg, err := parseArgs([]string{"-table", "tx", "-workers", "2", "-leaf", "10", "a", "b"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.opt.Workers != 2 || cfg.opt.Leaf != 10 || cfg.opt.Factor != diff.Defaults.Factor {
		t.Fatalf("got %+v", cfg.opt)
	}
}

func TestParseArgsRejectsBadOptions(t *testing.T) {
	for name, flags := range map[string][]string{
		"zero workers":     {"-workers", "0"},
		"workers overflow": {"-workers", "3000000000"},
		"factor of one":    {"-factor", "1"},
		"zero leaf":        {"-leaf", "0"},
		"zero rechecks":    {"-rechecks", "0"},
		"negative delay":   {"-recheck-delay", "-1s"},
	} {
		args := append(append([]string{"-table", "tx"}, flags...), "a", "b")
		_, err := parseArgs(args, io.Discard)
		if err == nil {
			t.Errorf("%s: want error, got nil", name)
		} else if strings.Contains(err.Error(), "MaxSize") {
			t.Errorf("%s: got a pgx error, want a flag error: %v", name, err)
		}
	}
}

// Ctrl-C reaches the differ as a cancelled context; the CLI must stop with
// the error exit code instead of carrying on.
func TestRunStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr strings.Builder
	got := run(ctx, []string{"-table", "tx", "postgres://127.0.0.1:1/x", "postgres://127.0.0.1:1/y"}, io.Discard, &stderr)
	if got != exitError || !strings.Contains(stderr.String(), "context canceled") {
		t.Fatalf("exit %d, stderr %q; want exit %d and \"context canceled\"", got, stderr.String(), exitError)
	}
}

// A second Ctrl-C must kill the process once shutdown has started, instead
// of being swallowed by NotifyContext until run returns.
func TestSecondSignalKillsAfterShutdownStarts(t *testing.T) {
	if os.Getenv("TABLEDIFF_TEST_SIGNAL") == "1" {
		w := os.NewFile(3, "sync")
		ctx, stop := stopOnFirst(context.Background())
		w.Write([]byte("ready\n"))
		<-ctx.Done()
		stop() // already called from stopOnFirst; wait until handlers are gone
		w.Write([]byte("canceled\n"))
		select {}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSecondSignalKillsAfterShutdownStarts$")
	cmd.Env = append(os.Environ(), "TABLEDIFF_TEST_SIGNAL=1")
	cmd.ExtraFiles = []*os.File{w}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { cmd.Process.Kill() })

	br := bufio.NewReader(r)
	r.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("helper start: %q %v", line, err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	line, err = br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "canceled" {
		t.Fatalf("after first SIGINT: %q %v", line, err)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("got %v, want death by SIGINT", err)
		}
		st, ok := exit.Sys().(syscall.WaitStatus)
		if !ok || !st.Signaled() || st.Signal() != os.Interrupt {
			t.Fatalf("got %v, want signal interrupt", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second SIGINT to kill helper")
	}
}

func TestParseArgsNoRangeRecheck(t *testing.T) {
	cfg, err := parseArgs([]string{"-table", "tx", "a", "b"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.opt.NoRangeRecheck {
		t.Error("range rechecks should be on by default")
	}
	cfg, err = parseArgs([]string{"-table", "tx", "-no-range-recheck", "a", "b"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.opt.NoRangeRecheck {
		t.Error("-no-range-recheck did not reach Options")
	}
}
