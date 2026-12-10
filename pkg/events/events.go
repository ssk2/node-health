// Package events holds the event and signature types shared by node-monitor,
// preflight, the controller, the store and the dashboard. An Event maps
// one-to-one onto a HealthEvents row (docs/DESIGN.md, "Spanner schema").
package events

import (
	"fmt"
	"strings"
	"time"
)

// Severity sets the default state change for an event. The policy can
// override it.
type Severity string

const (
	Hard Severity = "HARD" // default: QUARANTINED
	Soft Severity = "SOFT" // default: DEGRADED
	Info Severity = "INFO" // recorded only
)

// Valid reports whether s is a known severity.
func (s Severity) Valid() bool { return s == Hard || s == Soft || s == Info }

// Rank orders severities so the highest wins in a burst: HARD > SOFT > INFO.
func (s Severity) Rank() int {
	switch s {
	case Hard:
		return 2
	case Soft:
		return 1
	}
	return 0
}

// ParseSeverity accepts any case ("hard", "HARD").
func ParseSeverity(v string) (Severity, error) {
	s := Severity(strings.ToUpper(v))
	if !s.Valid() {
		return "", fmt.Errorf("events: unknown severity %q", v)
	}
	return s, nil
}

// Source says which component wrote an event.
type Source string

const (
	SourceNodeMonitor Source = "node-monitor"
	SourcePreflight   Source = "preflight"
	SourceController  Source = "controller"
	SourceUser        Source = "user"
)

// DeviceKind is the kind of a device on a machine (Devices.kind).
type DeviceKind string

const (
	DeviceGPU      DeviceKind = "GPU"
	DeviceNIC      DeviceKind = "NIC"
	DeviceNVSwitch DeviceKind = "NVSWITCH"
	DeviceCPU      DeviceKind = "CPU"
	DeviceDIMM     DeviceKind = "DIMM"
)

// NodeLevelDevice is the device ID used for checks that cover the whole node.
const NodeLevelDevice = "*"

// Workload is a pod or job that was on the node when an event fired.
type Workload struct {
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Job       string `json:"job,omitempty"`
}

// Event is one typed health event. Detectors fill in everything except
// MachineID, ID and IngestedAt; node-monitor adds the machine and an ID, and
// the store sets IngestedAt to the commit timestamp.
type Event struct {
	MachineID string    `json:"machine_id"`
	Time      time.Time `json:"event_time"`
	ID        string    `json:"event_id"`
	Source    Source    `json:"source"`
	Signature Signature `json:"signature"`
	Severity  Severity  `json:"severity"`
	// DeviceID is the device the event hit (gpu3, nic0), or empty.
	DeviceID string `json:"device_id,omitempty"`
	// Xid is set for xid:* events.
	Xid *int64 `json:"xid,omitempty"`
	// BurstCount is how many raw signals were folded into this event.
	BurstCount int64  `json:"burst_count"`
	Message    string `json:"message,omitempty"`
	// Attributes carries raw fields, counters, pid and the like.
	Attributes    map[string]any `json:"attributes,omitempty"`
	NodeName      string         `json:"node_name,omitempty"`
	Workloads     []Workload     `json:"workloads,omitempty"`
	DriverVersion string         `json:"driver_version,omitempty"`
	IngestedAt    time.Time      `json:"ingested_at,omitempty"`
}

// Validate checks the fields every writer must set before an event is stored.
func (e Event) Validate() error {
	switch {
	case e.MachineID == "":
		return fmt.Errorf("events: machine_id is required")
	case e.ID == "":
		return fmt.Errorf("events: event_id is required")
	case e.Time.IsZero():
		return fmt.Errorf("events: event_time is required")
	case e.Source == "":
		return fmt.Errorf("events: source is required")
	case !e.Severity.Valid():
		return fmt.Errorf("events: unknown severity %q", e.Severity)
	case e.BurstCount < 1:
		return fmt.Errorf("events: burst_count must be at least 1")
	}
	return e.Signature.Validate()
}
