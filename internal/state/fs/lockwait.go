package statefs

import (
	"fmt"
	"time"
)

type LockWaitClass string

const (
	LockWaitInProcess  LockWaitClass = "in-process-token"
	LockWaitWin32Mutex LockWaitClass = "win32-mutex"
)

type LockWaitError struct {
	Class   LockWaitClass
	Elapsed time.Duration
	Err     error
}

func (e *LockWaitError) Error() string {
	return fmt.Sprintf("waited %s on the %s: %v", e.Elapsed.Round(time.Millisecond), e.Class, e.Err)
}

func (e *LockWaitError) Unwrap() error { return e.Err }

func lockWaitError(class LockWaitClass, started time.Time, err error) *LockWaitError {
	return &LockWaitError{Class: class, Elapsed: time.Since(started), Err: err}
}
