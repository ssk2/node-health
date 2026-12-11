package events

import (
	"fmt"
	"strconv"
	"strings"
)

// Signature identifies a kind of fault, as "<domain>:<name>": xid:79,
// nvlink:crc_rate, host:mce_uncorrected. Retry budgets are counted per
// (machine, signature), and policy rules match on it.
type Signature string

// MaxSignatureLen matches HealthEvents.signature STRING(64).
const MaxSignatureLen = 64

// Signature domains.
const (
	DomainXid       = "xid"
	DomainGPU       = "gpu"
	DomainNVLink    = "nvlink"
	DomainHost      = "host"
	DomainNIC       = "nic"
	DomainPreflight = "preflight"
	DomainUser      = "user"
)

// Signatures referenced by the core or by the seeded policy. Profiles define
// more; this is not a closed set.
const (
	SigNVLinkCRCRate        Signature = "nvlink:crc_rate"
	SigHostMCEUncorrected   Signature = "host:mce_uncorrected"
	SigHostKubeletUnhealthy Signature = "host:kubelet_unhealthy"
	SigHostConfigDrift      Signature = "host:config_drift"
	// SigHostNodeUnreachable is the synthetic event the controller raises for
	// a Node object that exists but is NotReady past the grace period. A node
	// that was deleted or is marked for deletion (scale-down, Spot preemption)
	// is not a fault and raises nothing.
	SigHostNodeUnreachable Signature = "host:node_unreachable"
	SigPreflightSDC        Signature = "preflight:matmul_checksum_mismatch"
	// SigUserReported is a user-initiated quarantine report.
	SigUserReported Signature = "user:reported"
)

// XidSignature returns the signature for an NVIDIA Xid, e.g. xid:79.
func XidSignature(xid int64) Signature {
	return Signature(DomainXid + ":" + strconv.FormatInt(xid, 10))
}

// PreflightSignature returns the signature for a failed preflight check,
// e.g. preflight:matmul_checksum_mismatch.
func PreflightSignature(failure string) Signature {
	return Signature(DomainPreflight + ":" + failure)
}

// Domain returns the part before the colon.
func (s Signature) Domain() string {
	d, _, _ := strings.Cut(string(s), ":")
	return d
}

// Name returns the part after the colon.
func (s Signature) Name() string {
	_, n, _ := strings.Cut(string(s), ":")
	return n
}

// Xid returns the Xid number for an xid:* signature.
func (s Signature) Xid() (int64, bool) {
	if s.Domain() != DomainXid {
		return 0, false
	}
	n, err := strconv.ParseInt(s.Name(), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func (s Signature) String() string { return string(s) }

// Validate checks the "<domain>:<name>" shape: lower-case letters, digits and
// underscores on both sides, at most MaxSignatureLen bytes.
func (s Signature) Validate() error {
	if len(s) > MaxSignatureLen {
		return fmt.Errorf("events: signature %q is longer than %d bytes", s, MaxSignatureLen)
	}
	d, n, ok := strings.Cut(string(s), ":")
	if !ok || !isIdent(d) || !isIdent(n) {
		return fmt.Errorf("events: signature %q must look like domain:name", s)
	}
	if d == DomainXid {
		if _, ok := s.Xid(); !ok {
			return fmt.Errorf("events: signature %q: xid must be a number", s)
		}
	}
	return nil
}

func isIdent(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}
