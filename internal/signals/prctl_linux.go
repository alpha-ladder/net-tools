//go:build linux

package signals

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func setParentDeathSignal() {
	_ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGTERM), 0, 0, 0)
}
