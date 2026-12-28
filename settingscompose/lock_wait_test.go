package settingscompose

import (
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// setLockWait shortens the launch path's lock wait for one test.
func setLockWait(d time.Duration) (restore func()) {
	old := paths.LockWait
	paths.LockWait = d
	return func() { paths.LockWait = old }
}
