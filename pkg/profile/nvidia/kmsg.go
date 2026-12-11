package nvidia

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/xid"
)

// KmsgSource opens the kernel log.
type KmsgSource interface {
	// Open returns a reader positioned at the oldest record still in the
	// ring buffer (fromStart) or after the newest one.
	Open(fromStart bool) (KmsgReader, error)
}

// KmsgReader reads /dev/kmsg records without blocking.
type KmsgReader interface {
	// ReadRecord returns the next record: one header and message line,
	// possibly followed by continuation lines. It returns ErrKmsgEmpty when
	// there is no record yet, and ErrKmsgOverrun when records were
	// overwritten before they were read; the next call then returns the
	// oldest record that is left.
	ReadRecord() (string, error)
	Close() error
}

var (
	// ErrKmsgEmpty means every record so far has been read.
	ErrKmsgEmpty = errors.New("nvidia: no kernel log record yet")
	// ErrKmsgOverrun means the reader fell behind and records were lost.
	ErrKmsgOverrun = errors.New("nvidia: kernel log records were overwritten before they were read")
)

// DeviceKmsg is the KmsgSource for the device at a path, normally /dev/kmsg.
type DeviceKmsg string

func (d DeviceKmsg) Open(fromStart bool) (KmsgReader, error) { return openKmsg(string(d), fromStart) }

// Record is one parsed /dev/kmsg record.
type Record struct {
	// Priority is the syslog priority: facility*8 + level.
	Priority int
	Seq      int64
	// Since is the record's timestamp: time since boot.
	Since   time.Duration
	Message string
}

// FromKernel reports whether the kernel itself logged the record (facility
// kern, 0), as the NVIDIA driver does. A line a process writes to /dev/kmsg
// never has that facility: the kernel files it under user (1) unless the
// writer names another, and it does not let a writer claim kern.
func (r Record) FromKernel() bool { return r.Priority>>3 == 0 }

// ParseRecord parses "<prio>,<seq>,<usec>,<flags>[,...];<message>". Lines
// after the first (" KEY=value" continuation lines) are dropped.
func ParseRecord(rec string) (Record, bool) {
	line, _, _ := strings.Cut(rec, "\n")
	head, msg, ok := strings.Cut(line, ";")
	if !ok {
		return Record{}, false
	}
	parts := strings.Split(head, ",")
	if len(parts) < 3 {
		return Record{}, false
	}
	prio, err1 := strconv.Atoi(parts[0])
	seq, err2 := strconv.ParseInt(parts[1], 10, 64)
	usec, err3 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return Record{}, false
	}
	return Record{Priority: prio, Seq: seq, Since: time.Duration(usec) * time.Microsecond, Message: strings.TrimRight(msg, "\r ")}, true
}

// AttrKmsgOrigin is set on an Xid event that did not come from a record the
// kernel logged itself: KmsgOriginUserspace for a line a process wrote to
// /dev/kmsg, KmsgOriginInjected for a line from the injection file
// (XidInjectDetector). The driver's own Xids carry no such attribute.
const (
	AttrKmsgOrigin      = "kmsg_origin"
	KmsgOriginUserspace = "userspace"
	KmsgOriginInjected  = "injected"
)

// KmsgDetector tails the kernel log and turns each NVRM: Xid line into an
// event through pkg/profile/xid, in the shape the fake profile's injector
// emits. It starts after the newest record, so a restart of node-monitor
// does not report the boot's earlier Xids a second time; the xid_clean
// preflight check reads those.
type KmsgDetector struct{ sys *System }

func (d *KmsgDetector) Name() string { return DetectorKmsg }

// Run tails the log until ctx is cancelled. It returns an error if the log
// cannot be opened (not Linux, the device is not mounted, no permission) or
// a read fails.
func (d *KmsgDetector) Run(ctx context.Context, emit profile.Emit) error {
	s := d.sys
	if s.Kmsg == nil {
		return errors.New("nvidia: kmsg detector cannot start: no kernel log source")
	}
	r, err := s.Kmsg.Open(false)
	if err != nil {
		return fmt.Errorf("nvidia: kmsg detector cannot start: %w", err)
	}
	defer r.Close()
	wait := time.NewTicker(s.kmsgPoll())
	defer wait.Stop()
	for {
		rec, err := r.ReadRecord()
		switch {
		case err == nil:
			if ev, ok := s.xidEvent(rec); ok {
				emit(ev)
			}
			continue
		case errors.Is(err, ErrKmsgOverrun):
			s.log().Warn("kmsg: records were lost before they were read; an Xid may have been missed")
			continue
		case !errors.Is(err, ErrKmsgEmpty):
			return fmt.Errorf("nvidia: kmsg: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wait.C:
		}
	}
}

// xidEvent turns one kmsg record into an event, or returns false if it is
// not an Xid line. Source, machine and event ID are node-monitor's to set.
// The event time is now: the record is read as it is written.
func (s *System) xidEvent(rec string) (events.Event, bool) {
	r, ok := ParseRecord(rec)
	if !ok {
		return events.Event{}, false
	}
	ev, ok := s.xidLineEvent(r.Message)
	if !ok {
		return events.Event{}, false
	}
	ev.Attributes["kmsg_seq"] = r.Seq
	// An Xid line a process wrote to /dev/kmsg is acted on like the
	// driver's own, and the event says where it came from.
	if !r.FromKernel() {
		ev.Attributes[AttrKmsgOrigin] = KmsgOriginUserspace
	}
	return ev, true
}

// xidLineEvent turns the text of a log line into an event, or returns false
// if it is not an "NVRM: Xid" line.
func (s *System) xidLineEvent(line string) (events.Event, bool) {
	l, ok := xid.Parse(line)
	if !ok {
		return events.Event{}, false
	}
	n := l.Xid
	info := xid.Lookup(n)
	ev := events.Event{
		Time:       s.now().UTC(),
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
	if dev, ok := s.Registered().DeviceFor("", l.PCIBusID); ok {
		ev.DeviceID = dev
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

// LoggedXid is an Xid line found in the kernel log.
type LoggedXid struct {
	Line xid.Line
	Seq  int64
	// At is when it was logged, or zero if the boot time is not known.
	At time.Time
}

// XidLog is the result of reading the whole kernel log.
type XidLog struct {
	Xids []LoggedXid
	// Truncated is set when the buffer no longer starts at the first record
	// of the boot, or records were lost while reading: older Xids may be
	// gone.
	Truncated bool
}

// maxKmsgRecords bounds one scan of the ring buffer.
const maxKmsgRecords = 1 << 20

// ReadXids reads every record now in the kernel log and returns its Xid
// lines.
func (s *System) ReadXids(ctx context.Context) (XidLog, error) {
	var out XidLog
	if s.Kmsg == nil {
		return out, errors.New("nvidia: no kernel log source")
	}
	r, err := s.Kmsg.Open(true)
	if err != nil {
		return out, err
	}
	defer r.Close()
	var boot time.Time
	if s.Uptime != nil {
		if up, err := s.Uptime(); err == nil {
			boot = s.now().Add(-up)
		}
	}
	first := true
	for i := 0; i < maxKmsgRecords; i++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		raw, err := r.ReadRecord()
		if errors.Is(err, ErrKmsgEmpty) {
			return out, nil
		}
		if errors.Is(err, ErrKmsgOverrun) {
			out.Truncated = true
			continue
		}
		if err != nil {
			return out, fmt.Errorf("nvidia: kmsg: %w", err)
		}
		rec, ok := ParseRecord(raw)
		if !ok {
			continue
		}
		if first {
			first = false
			out.Truncated = out.Truncated || rec.Seq > 0
		}
		l, ok := xid.Parse(rec.Message)
		if !ok {
			continue
		}
		x := LoggedXid{Line: l, Seq: rec.Seq}
		if !boot.IsZero() {
			x.At = boot.Add(rec.Since).UTC()
		}
		out.Xids = append(out.Xids, x)
	}
	return out, nil
}
