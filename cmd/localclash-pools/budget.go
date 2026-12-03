package main

import (
	"errors"
	"flag"

	"localclash/internal/poolprepare"
)

func testBudgetFlags(flags *flag.FlagSet) func() (poolprepare.Budget, error) {
	duration := flags.Duration("test-time-budget", poolprepare.DefaultTestDuration, "total elapsed-time budget per communication test")
	exits := flags.Int("test-exit-budget", 0, "use a distinct-exit budget instead of elapsed time")
	return func() (poolprepare.Budget, error) {
		var hasTime, hasExits bool
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "test-time-budget" {
				hasTime = true
			}
			if f.Name == "test-exit-budget" {
				hasExits = true
			}
		})
		if hasExits {
			if hasTime || *exits <= 0 {
				return poolprepare.Budget{}, errors.New("choose either a positive test-time-budget or a positive test-exit-budget")
			}
			return poolprepare.Budget{Mode: poolprepare.ExitBudget, Exits: *exits}, nil
		}
		if *duration <= 0 {
			return poolprepare.Budget{}, errors.New("test-time-budget must be positive")
		}
		return poolprepare.Budget{Mode: poolprepare.TimeBudget, Duration: *duration}, nil
	}
}
