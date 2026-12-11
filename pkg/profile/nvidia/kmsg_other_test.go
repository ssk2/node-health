//go:build !linux

package nvidia

import (
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/events"
)

// Off Linux the kernel log cannot be opened, and the detector says so
// instead of spinning.
func TestKmsgStub(t *testing.T) {
	if _, err := DeviceKmsg("/dev/kmsg").Open(false); err == nil || !strings.Contains(err.Error(), "only readable on Linux") {
		t.Errorf("Open: %v", err)
	}
	e := newTestEnv(t)
	e.sys.Kmsg = DeviceKmsg("/dev/kmsg")
	err := (&KmsgDetector{sys: e.sys}).Run(ctx, func(events.Event) {})
	if err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Errorf("Run: %v", err)
	}
}
