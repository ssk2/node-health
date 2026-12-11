//go:build linux

package nvidia

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A regular file is not /dev/kmsg (it has no records, no EPIPE), but it
// exercises the open, seek, read and end-of-data paths of the device reader
// without needing the device. The device itself is on the real-node
// checklist.
func TestKmsgDeviceOnAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kmsg")
	line := "4,1532,1205433481293,-;NVRM: Xid (PCI:0000:3b:00): 79, GPU has fallen off the bus.\n"
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := DeviceKmsg(path).Open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := r.ReadRecord(); err != nil || got != line {
		t.Errorf("ReadRecord = %q, %v", got, err)
	}
	if _, err := r.ReadRecord(); !errors.Is(err, ErrKmsgEmpty) {
		t.Errorf("at the end: %v, want ErrKmsgEmpty", err)
	}

	end, err := DeviceKmsg(path).Open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer end.Close()
	if _, err := end.ReadRecord(); !errors.Is(err, ErrKmsgEmpty) {
		t.Errorf("opened at the end: %v, want ErrKmsgEmpty", err)
	}

	if _, err := DeviceKmsg(filepath.Join(t.TempDir(), "missing")).Open(false); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing device: %v", err)
	}
}
