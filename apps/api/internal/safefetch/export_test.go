package safefetch

import "time"

// SetMaxTimeout shortens the timeout cap for a test and returns a restore func.
func SetMaxTimeout(d time.Duration) func() {
	old := maxTimeout
	maxTimeout = d
	return func() { maxTimeout = old }
}
