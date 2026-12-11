package reboot

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// kernelReboot syncs and asks for a restart. From inside a container's PID
// namespace the kernel does not reboot the machine: it kills that
// namespace's init, which stops the container. From the host's PID
// namespace it restarts the machine at once, with no shutdown.
func kernelReboot() error {
	syscall.Sync()
	return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
}

// hostReboot asks the host's systemd for an orderly reboot: `systemctl
// reboot`, run chrooted into the host's root as seen through PID 1 (the pod
// is privileged and in the host's PID namespace). Units are stopped and
// filesystems unmounted, and the kubelet gets its graceful shutdown period.
// It returns once the reboot is queued; the shutdown then kills this
// process.
//
// If systemd cannot be asked, it falls back to the kernel call. The node is
// already cordoned and drained by then, so the cost of an abrupt restart is
// the node's own daemons.
func hostReboot(root string) error {
	cmd := exec.Command("/usr/bin/systemctl", "reboot")
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root}
	cmd.Dir = "/"
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	fmt.Fprintf(os.Stderr, "host-reboot: systemctl reboot failed (%v: %s); asking the kernel directly\n", err, strings.TrimSpace(string(out)))
	return kernelReboot()
}
