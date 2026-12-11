package reboot

import "syscall"

// kernelReboot syncs and asks for a restart. From inside a container's PID
// namespace the kernel does not reboot the machine: it kills that
// namespace's init, which stops the container.
func kernelReboot() error {
	syscall.Sync()
	return syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
}
