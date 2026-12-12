//go:build !race

package tests

import (
	"runtime"
	"time"
)

// Windows runners can take longer to flush SQLite writes. Match the CLI
// tests' allowance there. The race build has its own, larger multiplier.
func raceScaled(d time.Duration) time.Duration {
	if runtime.GOOS == "windows" {
		return 4 * d
	}
	return d
}
