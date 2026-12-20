//go:build windows

package statefs

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

var atomicReplaceBackoff = []time.Duration{
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
	80 * time.Millisecond,
	160 * time.Millisecond,
	160 * time.Millisecond,
	160 * time.Millisecond,
}

func atomicReplace(source, target string) error {
	sourcePointer, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	targetPointer, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	flags := uint32(windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH)
	err = retryTransientReplace(
		func() error {
			return windows.MoveFileEx(sourcePointer, targetPointer, flags)
		},
		isTransientReplaceError,
		time.Sleep,
		atomicReplaceBackoff,
	)
	if err != nil {
		return fmt.Errorf("MoveFileExW: %w", err)
	}
	return nil
}

func isTransientReplaceError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// MoveFileExW with MOVEFILE_WRITE_THROUGH does not return until the move is on disk:
// https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-movefileexw
func syncDirectory(string) error { return nil }
