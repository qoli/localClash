package main

import (
	"errors"
	"flag"

	"localclash/internal/poolprepare"
)

func testBudgetFlags(flags *flag.FlagSet) func() (poolprepare.Budget, error) {
	duration := flags.Duration("test-time-budget", poolprepare.DefaultTestDuration, "total elapsed-time budget per communication test")
	return func() (poolprepare.Budget, error) {
		if *duration <= 0 {
			return poolprepare.Budget{}, errors.New("test-time-budget must be positive")
		}
		return poolprepare.Budget{Duration: *duration}, nil
	}
}
