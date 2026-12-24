//go:build !windows

package host

import (
	"context"
	"time"
)

type ShutdownReboot struct{}

func (ShutdownReboot) Reboot(context.Context, time.Duration, string) error {
	return errWindowsHostRequired
}
