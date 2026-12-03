package main

import (
	"flag"
	"testing"

	"localclash/internal/poolprepare"
)

func TestCommunicationBudgetCLI(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		mode    poolprepare.BudgetMode
		invalid bool
	}{
		{nil, poolprepare.TimeBudget, false},
		{[]string{"--test-exit-budget", "27"}, poolprepare.ExitBudget, false},
		{[]string{"--test-time-budget", "0s"}, "", true},
		{[]string{"--test-exit-budget", "0"}, "", true},
		{[]string{"--test-time-budget", "2m", "--test-exit-budget", "5"}, "", true},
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
		if err == nil && budget.Mode != tc.mode {
			t.Fatalf("%v: %+v", tc.args, budget)
		}
		if tc.args == nil && budget.Duration != poolprepare.DefaultTestDuration {
			t.Fatalf("default budget: %+v", budget)
		}
	}
}
