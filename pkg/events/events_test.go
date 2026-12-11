package events

import (
	"strings"
	"testing"
	"time"
)

func TestSignatureValidate(t *testing.T) {
	cases := []struct {
		sig Signature
		ok  bool
	}{
		{"xid:79", true},
		{"nvlink:crc_rate", true},
		{SigHostMCEUncorrected, true},
		{SigPreflightSDC, true},
		{SigUserReported, true},
		{SigHostNodeUnreachable, true},
		{XidSignature(63), true},
		{PreflightSignature("nccl_allreduce_slow"), true},
		{"", false},
		{"xid", false},
		{"xid:", false},
		{":79", false},
		{"xid:abc", false},
		{"Xid:79", false},
		{"host:mce uncorrected", false},
		{"host:a:b", false},
		{Signature("host:" + strings.Repeat("a", MaxSignatureLen)), false},
	}
	for _, c := range cases {
		err := c.sig.Validate()
		if (err == nil) != c.ok {
			t.Errorf("Validate(%q) = %v, want ok=%v", c.sig, err, c.ok)
		}
	}
}

func TestSignatureParts(t *testing.T) {
	s := XidSignature(79)
	if s != "xid:79" || s.Domain() != DomainXid || s.Name() != "79" {
		t.Fatalf("got %q domain=%q name=%q", s, s.Domain(), s.Name())
	}
	if n, ok := s.Xid(); !ok || n != 79 {
		t.Errorf("Xid() = %d, %v", n, ok)
	}
	if _, ok := SigNVLinkCRCRate.Xid(); ok {
		t.Error("nvlink signature should not parse as an Xid")
	}
}

func TestSeverity(t *testing.T) {
	if !(Hard.Rank() > Soft.Rank() && Soft.Rank() > Info.Rank()) {
		t.Error("rank order should be HARD > SOFT > INFO")
	}
	for in, want := range map[string]Severity{"hard": Hard, "SOFT": Soft, "Info": Info} {
		got, err := ParseSeverity(in)
		if err != nil || got != want {
			t.Errorf("ParseSeverity(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseSeverity("fatal"); err == nil {
		t.Error("ParseSeverity should reject unknown values")
	}
}

func TestEventValidate(t *testing.T) {
	good := Event{
		MachineID:  "m-1",
		ID:         "e-1",
		Time:       time.Unix(1, 0),
		Source:     SourceNodeMonitor,
		Signature:  XidSignature(79),
		Severity:   Hard,
		BurstCount: 1,
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
	cases := map[string]func(*Event){
		"no machine":    func(e *Event) { e.MachineID = "" },
		"no id":         func(e *Event) { e.ID = "" },
		"no time":       func(e *Event) { e.Time = time.Time{} },
		"no source":     func(e *Event) { e.Source = "" },
		"bad severity":  func(e *Event) { e.Severity = "FATAL" },
		"zero burst":    func(e *Event) { e.BurstCount = 0 },
		"bad signature": func(e *Event) { e.Signature = "nope" },
	}
	for name, mutate := range cases {
		e := good
		mutate(&e)
		if err := e.Validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
