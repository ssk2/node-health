package fake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/xid"
)

// DefaultPoll is how often the injector detector looks at the log file.
const DefaultPoll = 500 * time.Millisecond

// maxRead bounds how much of the log one poll reads.
const maxRead = 1 << 20

// Injector is the fake node's kmsg detector. It tails the synthetic kernel
// log and turns each NVRM: Xid line into an event through pkg/profile/xid,
// the same parser the NVIDIA profile uses on /dev/kmsg.
//
// It remembers how far it has read in a file next to the log, so a restart
// resumes where it stopped: an Xid injected while node-monitor was down is
// reported once it is back, and one already reported is not repeated. With
// no saved position it starts at the end of whatever is already there.
type Injector struct {
	node *Node
	// Poll is the interval between reads. Zero means DefaultPoll.
	Poll time.Duration
}

// NewInjector returns the detector for a node.
func NewInjector(n *Node) *Injector { return &Injector{node: n} }

func (d *Injector) Name() string { return DetectorInjector }

// Run tails the log until ctx is cancelled. A missing log file is not an
// error: it appears with the first injected fault.
func (d *Injector) Run(ctx context.Context, emit profile.Emit) error {
	poll := d.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	offset, err := d.startOffset()
	if err != nil {
		return err
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		next, err := d.readNew(offset, emit)
		if err != nil {
			return err
		}
		if next != offset {
			offset = next
			if err := d.node.writeFile(offsetFile, []byte(strconv.FormatInt(offset, 10)+"\n")); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// startOffset returns where to start reading: the saved position, or the
// current end of the log if there is none.
func (d *Injector) startOffset() (int64, error) {
	b, err := os.ReadFile(d.node.path(offsetFile))
	if err == nil {
		if off, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && off >= 0 {
			return off, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("fake: %w", err)
	}
	fi, err := os.Stat(d.node.LogPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("fake: %w", err)
	}
	// Save it now, or a restart before the first new line would skip
	// anything injected in between.
	if err := d.node.writeFile(offsetFile, []byte(strconv.FormatInt(fi.Size(), 10)+"\n")); err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// readNew emits an event for each complete Xid line after offset and returns
// the new offset. A file shorter than offset was truncated and is read from
// the start. A last line with no newline yet is left for the next poll.
func (d *Injector) readNew(offset int64, emit profile.Emit) (int64, error) {
	f, err := os.Open(d.node.LogPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return offset, fmt.Errorf("fake: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return offset, fmt.Errorf("fake: %w", err)
	}
	if fi.Size() < offset {
		offset = 0
	}
	if fi.Size() == offset {
		return offset, nil
	}
	buf, err := io.ReadAll(io.NewSectionReader(f, offset, maxRead))
	if err != nil {
		return offset, fmt.Errorf("fake: %w", err)
	}
	end := bytes.LastIndexByte(buf, '\n')
	if end < 0 {
		if len(buf) < maxRead {
			return offset, nil // a partial line; wait for the rest
		}
		end = len(buf) - 1 // one enormous line: skip it
	}
	// The identity maps PCI addresses to GPU indexes. Read it per batch: it
	// changes when the host is replaced.
	id, _ := d.node.Identity()
	for _, line := range strings.Split(string(buf[:end]), "\n") {
		if ev, ok := lineEvent(line, id, d.node.now()); ok {
			emit(ev)
		}
	}
	return offset + int64(end) + 1, nil
}

// lineEvent turns one log line into an event, or returns false if it is not
// an Xid line. Source, machine and event ID are node-monitor's to set.
func lineEvent(line string, id Identity, now time.Time) (events.Event, bool) {
	l, ok := xid.Parse(line)
	if !ok {
		return events.Event{}, false
	}
	n := l.Xid
	info := xid.Lookup(n)
	ev := events.Event{
		Time:       lineTime(line, now),
		Signature:  l.Signature(),
		Severity:   l.Severity(),
		Xid:        &n,
		BurstCount: 1,
		Message:    l.Message,
		Attributes: map[string]any{"pci_bus_id": l.PCIBusID, "meaning": info.Meaning},
	}
	if ev.Message == "" {
		ev.Message = info.Meaning
	}
	if i, ok := id.GPUByPCI(l.PCIBusID); ok {
		ev.DeviceID = DeviceID(i)
	}
	if l.HasPID {
		ev.Attributes["pid"] = l.PID
	}
	if l.Process != "" {
		ev.Attributes["process"] = l.Process
	}
	if action, ok := xid.RecoveryAction(l.Message); ok && info.PerAction {
		ev.Attributes["recovery_action"] = action
	}
	return ev, true
}

// lineTime returns the timestamp a line starts with, if it has one in the
// journald ISO form, and otherwise now.
func lineTime(line string, now time.Time) time.Time {
	first, _, _ := strings.Cut(line, " ")
	if t, err := time.Parse(time.RFC3339Nano, first); err == nil {
		return t.UTC()
	}
	return now.UTC()
}
