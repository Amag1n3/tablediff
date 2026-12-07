package main

import (
	"io"
	"testing"
)

func TestParseArgs(t *testing.T) {
	cfg, err := parseArgs([]string{"-table", "public.tx", "postgres://a", "postgres://b"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := config{sourceURL: "postgres://a", targetURL: "postgres://b", table: "public.tx"}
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
	if got := run([]string{"-h"}, io.Discard, io.Discard); got != exitSame {
		t.Errorf("-h: exit %d, want %d", got, exitSame)
	}
	if got := run(nil, io.Discard, io.Discard); got != exitError {
		t.Errorf("no args: exit %d, want %d", got, exitError)
	}
}
