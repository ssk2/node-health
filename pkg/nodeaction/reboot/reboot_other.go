//go:build !linux

package reboot

import "errors"

func kernelReboot() error { return errors.New("only supported on Linux") }

func hostReboot(string) error { return errors.New("only supported on Linux") }
