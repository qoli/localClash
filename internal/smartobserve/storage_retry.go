package smartobserve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Capacity refusals preserve source data and can be retried after retention or
// an operator's policy change. I/O errors and invalid data are not this class.
type storageCapacityError struct{ message string }

func (e *storageCapacityError) Error() string     { return e.message }
func (e *storageCapacityError) storageCapacity()  {}
func (e *catalogWorkspaceError) storageCapacity() {}

func capacityError(message string) error { return &storageCapacityError{message: message} }

func isStorageCapacityError(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !isStorageCapacityError(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return isStorageCapacityError(wrapped.Unwrap())
	}
	_, ok := err.(interface{ storageCapacity() })
	return ok
}

type StorageRetryStatus struct {
	SchemaVersion int       `json:"schema_version"`
	Operation     string    `json:"operation"`
	State         string    `json:"state"`
	StartedAt     time.Time `json:"started_at"`
	At            time.Time `json:"at"`
	Attempts      uint64    `json:"attempts"`
	InitialError  string    `json:"initial_error"`
	LastError     string    `json:"last_error,omitempty"`
	NextRetryAt   time.Time `json:"next_retry_at,omitzero"`
	RecoveredAt   time.Time `json:"recovered_at,omitzero"`
}

// RetryStorageOperation keeps the collector in-process on capacity refusal.
// The first retry is immediate, so fn can reclaim orphan/expired files after
// the failed transaction has released its locks. Further attempts use the
// existing polling interval; caller cancellation ends the wait. fn must retain
// its original source/cursor, and retry=true must run maintenance before writes.
// Separate operation diagnostics prevent an ingestion recovery from hiding a
// retirement callback that is still waiting for capacity.
func RetryStorageOperation(ctx context.Context, dir, operation string, interval time.Duration, fn func(time.Time, bool) error) error {
	if interval <= 0 {
		return errors.New("storage retry interval must be positive")
	}
	var status *StorageRetryStatus
	var initial error
	persist := func(state string, cause error) error {
		status.State, status.At, status.NextRetryAt = state, time.Now(), time.Time{}
		if cause != nil {
			status.LastError = cause.Error()
		}
		if state == "waiting_capacity" {
			status.NextRetryAt = status.At.Add(interval)
		}
		if state == "recovered" {
			status.RecoveredAt = status.At
		}
		if err := writeStorageJSON(filepath.Join(dir, "storage-retry-"+operation+".json"), status); err != nil {
			return fmt.Errorf("persist %s storage retry status: %w", operation, err)
		}
		fmt.Fprintf(os.Stderr, "observation storage %s: state=%s attempts=%d cause=%s\n", operation, state, status.Attempts, status.LastError)
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			if status != nil {
				return errors.Join(err, persist("cancelled", nil))
			}
			return err
		}
		retry := status != nil
		if retry {
			status.Attempts++
		}
		err := fn(time.Now(), retry)
		if err == nil {
			if status != nil {
				return persist("recovered", nil)
			}
			return nil
		}
		if !isStorageCapacityError(err) {
			if status != nil {
				return errors.Join(initial, err, persist("failed", err))
			}
			return err
		}
		if status == nil {
			initial = err
			status = &StorageRetryStatus{SchemaVersion: 1, Operation: operation, StartedAt: time.Now(), Attempts: 1, InitialError: err.Error()}
			if diagnosticErr := persist("retrying", err); diagnosticErr != nil {
				return errors.Join(err, diagnosticErr)
			}
			continue
		}
		if diagnosticErr := persist("waiting_capacity", err); diagnosticErr != nil {
			return errors.Join(initial, err, diagnosticErr)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(ctx.Err(), persist("cancelled", nil))
		case <-timer.C:
		}
	}
}
