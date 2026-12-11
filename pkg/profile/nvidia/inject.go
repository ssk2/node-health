package nvidia

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/ssk2/node-health/pkg/profile"
)

// XidInjectDetector turns lines appended to a file on the node into Xid
// events. It exists to exercise the fault loop on real hardware with a fault
// that is not there, and only runs where the deployment sets
// EnvXidInjectFile.
//
// Why a file and not the kernel log: on a GCE Spot a3-highgpu VM, a line
// reading "NVRM: Xid (PCI:...): 79, ... GPU has fallen off the bus." written
// to /dev/kmsg got the VM preempted by Compute Engine about four seconds
// later, twice out of two tries (2026-12-11). The kernel log is also read by
// others (DCGM reported the Xid too) and keeps the line until the next
// boot, which fails the xid_clean check. The file is read by nothing else.
//
// Each line is the text the driver would log, e.g.
//
//	NVRM: Xid (PCI:0000:04:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus.
//
// and goes through the same parser as a kernel log record. Lines that are
// not Xid lines are ignored. The event carries kmsg_origin=injected, so an
// injected fault can always be told from a real one. Like the kmsg detector
// it starts at the end: what is already in the file is not replayed.
type XidInjectDetector struct{ sys *System }

func (d *XidInjectDetector) Name() string { return DetectorXidInject }

// Run tails the file until ctx is cancelled. A file that does not exist yet
// is waited for and then read from its start.
func (d *XidInjectDetector) Run(ctx context.Context, emit profile.Emit) error {
	s := d.sys
	path := s.XidInjectFile
	if path == "" {
		return errors.New("nvidia: xid-inject detector has no file to read")
	}
	var offset int64
	if fi, err := os.Stat(path); err == nil {
		offset = fi.Size()
	}
	s.log().Warn("fault injection is enabled: lines appended to the injection file are treated as Xids", "file", path)
	var partial []byte
	wait := time.NewTicker(s.kmsgPoll())
	defer wait.Stop()
	for {
		chunk, next, err := readFrom(path, offset)
		if err != nil {
			s.log().Warn("xid-inject: cannot read the injection file", "file", path, "err", err)
		}
		if next < offset {
			partial = nil // the file was truncated or replaced
		}
		offset = next
		partial = append(partial, chunk...)
		for {
			i := bytes.IndexByte(partial, '\n')
			if i < 0 {
				break
			}
			line := string(partial[:i])
			partial = partial[i+1:]
			if ev, ok := s.xidLineEvent(line); ok {
				ev.Attributes[AttrKmsgOrigin] = KmsgOriginInjected
				s.log().Warn("xid-inject: injected fault", "signature", ev.Signature, "device", ev.DeviceID, "line", line)
				emit(ev)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wait.C:
		}
	}
}

// readFrom returns what the file holds after offset and the new offset. A
// missing file reads as empty at offset 0, and so does one that has shrunk:
// it is then read again from its start.
func readFrom(path string, offset int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, offset, err
	}
	if fi.Size() < offset {
		offset = 0
	}
	if fi.Size() == offset {
		return nil, offset, nil
	}
	b, err := io.ReadAll(io.NewSectionReader(f, offset, fi.Size()-offset))
	return b, offset + int64(len(b)), err
}
