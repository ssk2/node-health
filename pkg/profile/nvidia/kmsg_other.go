//go:build !linux

package nvidia

import (
	"fmt"
	"runtime"
)

// openKmsg is the stub for platforms with no /dev/kmsg, so the package
// builds and its tests run on a developer's machine.
func openKmsg(path string, _ bool) (KmsgReader, error) {
	return nil, fmt.Errorf("open %s: the kernel log is only readable on Linux, not %s", path, runtime.GOOS)
}
