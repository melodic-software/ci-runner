package app

import (
	"context"
	"errors"
)

func (a *Application) menu(ctx context.Context) int {
	for {
		writeln(a.out, `
ci-runner host
  1. Status and health
  2. Enable/resume CI
  3. Drain and disable CI
  4. Gaming mode
  5. Doctor
  6. Logs
  7. Temporary capacity
  8. Force stop
  9. Exit`)
		write(a.out, "Select an option: ")
		choice, err := a.readLine()
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return ExitOK
			}
			writef(a.errOut, "read menu selection: %v\n", err)
			return ExitRuntime
		}
		switch choice {
		case "1":
			a.status(ctx, nil)
		case "2":
			a.enable(ctx, []string{"--wait"})
		case "3":
			a.disable(ctx, []string{"--wait"})
		case "4":
			a.game(ctx, []string{"--wait"})
		case "5":
			a.doctor(ctx, nil)
		case "6":
			a.logs(ctx, nil)
		case "7":
			a.temporaryCapacity(ctx)
		case "8":
			a.forceStop(ctx, nil)
		case "9", "q", "quit", "exit":
			return ExitOK
		default:
			writeln(a.errOut, "Choose a number from 1 through 9.")
		}
	}
}

func (a *Application) temporaryCapacity(ctx context.Context) int {
	desired, code := a.loadDesiredOrDefault(ctx)
	if code != ExitOK {
		return code
	}
	if desired.TemporaryCapacityOverride == nil {
		writeln(a.out, "Temporary capacity currently uses the checked-in configuration.")
	} else {
		writef(a.out, "Temporary capacity is %d.\n", *desired.TemporaryCapacityOverride)
	}
	write(a.out, "Enter a non-negative capacity, or reset: ")
	value, err := a.readLine()
	if err != nil {
		writef(a.errOut, "read capacity: %v\n", err)
		return ExitRuntime
	}
	capacity, err := parseCapacity(value)
	if err != nil {
		writeln(a.errOut, err)
		return ExitUsage
	}
	desired.TemporaryCapacityOverride = capacity
	if _, code := a.saveDesired(ctx, desired); code != ExitOK {
		return code
	}
	if capacity == nil {
		writeln(a.out, "Temporary capacity reset to the checked-in value.")
	} else {
		writef(a.out, "Temporary capacity set to %d; admission and pressure gates still apply.\n", *capacity)
	}
	return ExitOK
}
