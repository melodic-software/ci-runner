package statefs

import "time"

func retryTransientReplace(
	attempt func() error,
	isTransient func(error) bool,
	sleep func(time.Duration),
	backoff []time.Duration,
) error {
	err := attempt()
	for i := 0; err != nil && i < len(backoff) && isTransient(err); i++ {
		sleep(backoff[i])
		err = attempt()
	}
	return err
}
