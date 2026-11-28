package host

import (
	"context"
	"strconv"
	"time"
)

const plannedOtherRestart = "p:0:0"

func rebootArgs(delay time.Duration, comment string) []string {
	args := []string{"/r", "/t", strconv.Itoa(int(delay / time.Second))}
	if comment != "" {
		args = append(args, "/d", plannedOtherRestart, "/c", comment)
	}
	return args
}

// RebootInitiator restarts the operator host after a completed capacity-zero
// drain. The delay is the shutdown.exe /t value, not the drain bound.
type RebootInitiator interface {
	Reboot(ctx context.Context, delay time.Duration, comment string) error
}
