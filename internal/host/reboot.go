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

type RebootInitiator interface {
	Reboot(ctx context.Context, delay time.Duration, comment string) error
}
