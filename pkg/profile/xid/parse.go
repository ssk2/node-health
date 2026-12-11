// Package xid parses NVIDIA driver "NVRM: Xid" kernel log lines and holds the
// catalog of Xid numbers the service acts on (docs/DESIGN.md, "GPU: Xid
// events"). The fake profile and the NVIDIA profile share it, so synthetic
// faults go through the same parsing as real ones.
package xid

import (
	"regexp"
	"strconv"
	"strings"
)

// Line is one parsed "NVRM: Xid" kernel log line.
type Line struct {
	// PCIBusID is the GPU's address as the driver prints it, lower-cased:
	// domain:bus:device, e.g. 0000:3b:00. It has no function suffix.
	PCIBusID string
	// Xid is the error number.
	Xid int64
	// PID is the process the driver blamed. HasPID is false when the line
	// has no pid field or says pid='<unknown>'.
	PID    int64
	HasPID bool
	// Process is the name= field, or empty if absent or <unknown>.
	Process string
	// Message is the rest of the line after the pid and name fields.
	Message string
}

// The driver prints: NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, name=python, <text>
// Anything before "NVRM:" (a /dev/kmsg record header, a dmesg or journald
// timestamp) is ignored. Older drivers omit name= or both fields.
var lineRE = regexp.MustCompile(`NVRM: Xid \(PCI:([0-9A-Fa-f:.]+)\): (\d+)(?:, ?(.*))?$`)

var (
	pidRE  = regexp.MustCompile(`^pid=(?:'([^']*)'|([^,\s]+))(?:, ?|$)`)
	nameRE = regexp.MustCompile(`^name=([^,]*)(?:, ?|$)`)
)

// Parse extracts the fields of an "NVRM: Xid" line. It returns false for any
// other line, including other NVRM messages.
func Parse(line string) (Line, bool) {
	m := lineRE.FindStringSubmatch(strings.TrimRight(line, "\r\n \t"))
	if m == nil {
		return Line{}, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return Line{}, false
	}
	l := Line{PCIBusID: strings.ToLower(m[1]), Xid: n}
	rest := m[3]
	if p := pidRE.FindStringSubmatch(rest); p != nil {
		rest = rest[len(p[0]):]
		v := p[1]
		if v == "" {
			v = p[2]
		}
		if pid, err := strconv.ParseInt(v, 10, 64); err == nil {
			l.PID, l.HasPID = pid, true
		}
	}
	if p := nameRE.FindStringSubmatch(rest); p != nil {
		rest = rest[len(p[0]):]
		if name := strings.TrimSpace(p[1]); name != "<unknown>" {
			l.Process = name
		}
	}
	l.Message = strings.TrimSpace(rest)
	return l, true
}

// SamePCIDevice reports whether two PCI addresses name the same device,
// ignoring case and the function suffix: the driver logs 0000:3b:00 for the
// GPU that NVML and sysfs call 0000:3B:00.0 (or 00000000:3B:00.0).
func SamePCIDevice(a, b string) bool {
	ca := canonicalPCI(a)
	return ca != "" && ca == canonicalPCI(b)
}

func canonicalPCI(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if i := strings.LastIndexByte(v, '.'); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ":")
	if len(parts) == 2 { // bus:device, domain omitted
		parts = append([]string{"0"}, parts...)
	}
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return ""
	}
	// NVML pads the domain to 8 digits, the kernel to 4.
	parts[0] = strings.TrimLeft(parts[0], "0")
	return strings.Join(parts, ":")
}
