package fake

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strconv"
)

// InjectSubcommand is the node-monitor subcommand that applies an
// InjectRequest on the node. `nhctl inject` runs it with kubectl exec.
const InjectSubcommand = "fake-inject"

// Injection operations.
const (
	OpXid         = "xid"          // log an Xid on a GPU
	OpSDC         = "sdc"          // plant silent data corruption on a GPU
	OpMissing     = "missing"      // take a GPU out of the inventory
	OpClear       = "clear"        // remove every injected fault
	OpNewIdentity = "new-identity" // simulate a host replacement
	OpStatus      = "status"       // print the identity and injected state
)

// InjectRequest is one fault injection, as typed on the command line.
type InjectRequest struct {
	Op  string
	Xid int64 // OpXid
	GPU int   // OpXid, OpSDC, OpMissing
	// Unset reverses OpSDC or OpMissing instead of applying it.
	Unset bool
}

// Validate checks the request without touching a node.
func (r InjectRequest) Validate() error {
	switch r.Op {
	case OpXid:
		if r.Xid < 0 {
			return fmt.Errorf("fake: Xid %d is not a valid Xid", r.Xid)
		}
		return checkGPU(r.GPU)
	case OpSDC, OpMissing:
		return checkGPU(r.GPU)
	case OpClear, OpNewIdentity, OpStatus:
		return nil
	}
	return fmt.Errorf("fake: unknown injection %q (want %s, %s, %s, %s, %s or %s)",
		r.Op, OpXid, OpSDC, OpMissing, OpClear, OpNewIdentity, OpStatus)
}

// Args returns the arguments after `node-monitor fake-inject` that
// ParseInject turns back into r.
func (r InjectRequest) Args() []string {
	var out []string
	switch r.Op {
	case OpXid:
		out = []string{OpXid, strconv.FormatInt(r.Xid, 10), "--gpu", strconv.Itoa(r.GPU)}
	case OpSDC, OpMissing:
		out = []string{r.Op, "--gpu", strconv.Itoa(r.GPU)}
		if r.Unset {
			out = append(out, "--unset")
		}
	default:
		out = []string{r.Op}
	}
	return out
}

// ParseInject parses the arguments of `node-monitor fake-inject`:
//
//	xid <n> --gpu <i>
//	sdc --gpu <i> [--unset]
//	missing --gpu <i> [--unset]
//	clear | new-identity | status
//
// Flags may come before or after the positional arguments.
func ParseInject(args []string) (InjectRequest, error) {
	fs := flag.NewFlagSet(InjectSubcommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	gpu := fs.Int("gpu", -1, "GPU index, 0..7")
	unset := fs.Bool("unset", false, "remove the fault instead of planting it")
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return InjectRequest{}, fmt.Errorf("fake: %w", err)
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) == 0 {
		return InjectRequest{}, fmt.Errorf("fake: what to inject is missing (%s, %s, %s, %s, %s or %s)",
			OpXid, OpSDC, OpMissing, OpClear, OpNewIdentity, OpStatus)
	}
	r := InjectRequest{Op: pos[0], GPU: *gpu, Unset: *unset}
	wantPos := 1
	if r.Op == OpXid {
		wantPos = 2
		if len(pos) < 2 {
			return InjectRequest{}, fmt.Errorf("fake: %s needs the Xid number", OpXid)
		}
		n, err := strconv.ParseInt(pos[1], 10, 64)
		if err != nil {
			return InjectRequest{}, fmt.Errorf("fake: Xid %q is not a number", pos[1])
		}
		r.Xid = n
	}
	if len(pos) > wantPos {
		return InjectRequest{}, fmt.Errorf("fake: unexpected argument %q", pos[wantPos])
	}
	switch r.Op {
	case OpXid, OpSDC, OpMissing:
		if *gpu < 0 {
			return InjectRequest{}, fmt.Errorf("fake: %s needs --gpu <0..%d>", r.Op, GPUCount-1)
		}
	default:
		r.GPU = 0
	}
	if r.Unset && r.Op != OpSDC && r.Op != OpMissing {
		return InjectRequest{}, fmt.Errorf("fake: --unset only applies to %s and %s", OpSDC, OpMissing)
	}
	return r, r.Validate()
}

// Apply carries out a request on the node and writes a one-line result (or
// for OpStatus the identity and state as JSON) to out.
func (n *Node) Apply(r InjectRequest, out io.Writer) error {
	if err := r.Validate(); err != nil {
		return err
	}
	switch r.Op {
	case OpXid:
		if err := n.InjectXid(r.GPU, r.Xid); err != nil {
			return err
		}
		fmt.Fprintf(out, "injected Xid %d on %s\n", r.Xid, DeviceID(r.GPU))
	case OpSDC:
		if err := n.SetSDC(r.GPU, !r.Unset); err != nil {
			return err
		}
		fmt.Fprintf(out, "SDC on %s: %v\n", DeviceID(r.GPU), !r.Unset)
	case OpMissing:
		if err := n.SetMissing(r.GPU, !r.Unset); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s missing: %v\n", DeviceID(r.GPU), !r.Unset)
	case OpClear:
		if err := n.Clear(); err != nil {
			return err
		}
		fmt.Fprintln(out, "cleared injected faults")
	case OpNewIdentity:
		id, err := n.NewIdentity()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "new identity: host serial %s\n", id.HostSerial)
	case OpStatus:
		id, err := n.EnsureIdentity()
		if err != nil {
			return err
		}
		s, err := n.State()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Dir      string   `json:"dir"`
			Identity Identity `json:"identity"`
			State    State    `json:"state"`
		}{n.dir, id, s})
	}
	return nil
}
