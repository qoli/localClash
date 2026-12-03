package main

import (
	"flag"
	"io"
	"strings"
	"testing"
	"time"

	"localclash/internal/poolprepare"
)

func TestCommunicationBudgetCLI(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		duration time.Duration
		invalid  bool
	}{
		{nil, poolprepare.DefaultTestDuration, false},
		{[]string{"--test-time-budget", "2m"}, 2 * time.Minute, false},
		{[]string{"--test-time-budget", "0s"}, 0, true},
		{[]string{"--test-time-budget", "-1s"}, 0, true},
	} {
		flags := flag.NewFlagSet("budget", flag.ContinueOnError)
		read := testBudgetFlags(flags)
		if err := flags.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		budget, err := read()
		if (err != nil) != tc.invalid {
			t.Fatalf("%v: %+v, %v", tc.args, budget, err)
		}
		if err == nil && budget.Duration != tc.duration {
			t.Fatalf("%v: %+v", tc.args, budget)
		}
	}
}

func TestCommunicationBudgetRejectsExitLimit(t *testing.T) {
	flags := flag.NewFlagSet("budget", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	testBudgetFlags(flags)
	if err := flags.Parse([]string{"--test-exit-budget", "27"}); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
		t.Fatalf("exit budget was not rejected: %v", err)
	}
}
