package nvidia

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Parsing of `nvidia-smi --query-*=... --format=csv,noheader[,nounits]`.
//
// A field nvidia-smi cannot report is printed in brackets ("[N/A]",
// "[Not Supported]", "[Unknown Error]", "[GPU is lost]"). Such a value is
// unknown: it is skipped, never read as zero or "No".

// value is one CSV cell.
type value struct {
	Raw   string
	Known bool
}

func parseValue(raw string) value {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "", strings.EqualFold(raw, "N/A"):
		return value{Raw: raw}
	case strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]"):
		return value{Raw: raw}
	}
	return value{Raw: raw, Known: true}
}

// str returns the text, or "" if unknown.
func (v value) str() string {
	if !v.Known {
		return ""
	}
	return v.Raw
}

// OptInt is a counter that may be unknown.
type OptInt struct {
	V  int64
	OK bool
}

// OptBool is a flag that may be unknown.
type OptBool struct {
	V  bool
	OK bool
}

// num reads an integer, tolerating a unit after it ("45 C") for a query made
// without nounits.
func (v value) num() OptInt {
	if !v.Known {
		return OptInt{}
	}
	first, _, _ := strings.Cut(v.Raw, " ")
	n, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return OptInt{}
	}
	return OptInt{V: n, OK: true}
}

// flag reads the yes/no forms nvidia-smi uses.
func (v value) flag() OptBool {
	if !v.Known {
		return OptBool{}
	}
	switch strings.ToLower(v.Raw) {
	case "yes", "active", "enabled", "true", "1":
		return OptBool{V: true, OK: true}
	case "no", "not active", "disabled", "false", "0":
		return OptBool{OK: true}
	}
	return OptBool{}
}

// table is the parsed output of one query.
type table struct {
	Fields []string
	Rows   []map[string]value
	// LostPCI are the PCI addresses nvidia-smi said it could not reach
	// ("Unable to determine the device handle for GPU0000:3B:00.0").
	LostPCI []string
	// Notes are the output lines that were not rows.
	Notes []string
}

var (
	lostRE         = regexp.MustCompile(`(?i)GPU\s*([0-9a-f]{4,8}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-9a-f])`)
	invalidFieldRE = regexp.MustCompile(`Field "([^"]+)" is not a valid field to query`)
)

const noDevices = "No devices were found"

// parseTable splits CSV output into rows of len(fields) cells. Lines of any
// other shape are messages, kept as notes; a GPU address in one marks that
// GPU as lost.
func parseTable(fields []string, out string) table {
	t := table{Fields: fields}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cells := strings.Split(line, ",")
		if len(cells) != len(fields) {
			t.Notes = append(t.Notes, line)
			if m := lostRE.FindStringSubmatch(line); m != nil {
				t.LostPCI = append(t.LostPCI, m[1])
			}
			continue
		}
		row := make(map[string]value, len(fields))
		for i, f := range fields {
			row[f] = parseValue(cells[i])
		}
		t.Rows = append(t.Rows, row)
	}
	return t
}

// query runs one --query-<kind> and parses it.
//
// A field the installed driver does not know makes nvidia-smi reject the
// whole query; that field is dropped (and remembered) and the query run
// again, so one renamed field costs one column, not the detector. Dropped
// fields are simply absent from the rows, i.e. unknown.
//
// A non-zero exit with rows on stdout is a partial answer (a lost GPU) and
// is returned without an error. "No devices were found" is an empty table.
func (s *System) query(ctx context.Context, kind string, fields []string, format string) (table, error) {
	for {
		use := s.supported(fields)
		if len(use) == 0 {
			return table{}, fmt.Errorf("nvidia: the driver supports none of the %s fields %v", kind, fields)
		}
		out, err := s.smi(ctx, "--query-"+kind+"="+strings.Join(use, ","), "--format="+format)
		if err == nil {
			return parseTable(use, string(out)), nil
		}
		if errors.Is(err, ErrSMINotFound) || errors.Is(err, ErrSMITimeout) {
			return table{}, err
		}
		text := string(out) + "\n" + err.Error()
		if m := invalidFieldRE.FindStringSubmatch(text); m != nil && contains(use, m[1]) {
			s.markUnsupported(m[1])
			s.log().Warn("nvidia-smi does not know a query field; dropped", "field", m[1])
			continue
		}
		t := parseTable(use, string(out))
		if len(t.Rows) > 0 || len(t.LostPCI) > 0 || strings.Contains(text, noDevices) {
			return t, nil
		}
		return table{}, fmt.Errorf("nvidia: %w: %s", err, strings.TrimSpace(string(out)))
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *System) supported(fields []string) []string {
	s.fieldMu.Lock()
	defer s.fieldMu.Unlock()
	var out []string
	for _, f := range fields {
		if !s.unsupported[f] {
			out = append(out, f)
		}
	}
	return out
}

func (s *System) markUnsupported(field string) {
	s.fieldMu.Lock()
	defer s.fieldMu.Unlock()
	if s.unsupported == nil {
		s.unsupported = map[string]bool{}
	}
	s.unsupported[field] = true
}

// GPU is one GPU as the inventory query lists it.
type GPU struct {
	Index    int    `json:"index"`
	UUID     string `json:"uuid"`
	Serial   string `json:"serial"`
	PCIBusID string `json:"pci_bus_id"`
	Model    string `json:"model"`
	// Lost is set when nvidia-smi listed the GPU but could not read it.
	Lost bool `json:"-"`
}

// DeviceID returns the device ID of GPU i: gpu0..gpu7.
func DeviceID(i int) string { return "gpu" + strconv.Itoa(i) }

// The queries. The inventory one is exactly the command in the design.
var (
	inventoryFields = []string{"index", "uuid", "serial", "pci.bus_id", "name"}
	healthFields    = []string{
		"index", "uuid", "pci.bus_id", "temperature.gpu",
		"ecc.errors.corrected.volatile.total", "ecc.errors.corrected.aggregate.total",
		"ecc.errors.uncorrected.volatile.total", "ecc.errors.uncorrected.aggregate.total",
		"clocks_throttle_reasons.hw_slowdown", "clocks_throttle_reasons.hw_thermal_slowdown",
		"clocks_throttle_reasons.hw_power_brake_slowdown",
	}
	driverFields = []string{"index", "uuid", "driver_version", "vbios_version", "persistence_mode", "compute_mode", "ecc.mode.current"}
	remapFields  = []string{"gpu_uuid", "gpu_bus_id", "remapped_rows.correctable", "remapped_rows.uncorrectable", "remapped_rows.pending", "remapped_rows.failure"}
	appFields    = []string{"gpu_uuid", "pid", "process_name"}
)

// Listing is the answer to the inventory query.
type Listing struct {
	GPUs []GPU
	// LostPCI are GPUs nvidia-smi named but could not read.
	LostPCI []string
}

// Visible returns the GPUs that answered.
func (l Listing) Visible() []GPU {
	var out []GPU
	for _, g := range l.GPUs {
		if !g.Lost {
			out = append(out, g)
		}
	}
	return out
}

// ListGPUs runs the inventory query. A GPU whose UUID cannot be read is
// marked lost.
func (s *System) ListGPUs(ctx context.Context) (Listing, error) {
	t, err := s.query(ctx, "gpu", inventoryFields, "csv,noheader")
	if err != nil {
		return Listing{}, err
	}
	l := Listing{LostPCI: t.LostPCI}
	for _, r := range t.Rows {
		idx := r["index"].num()
		if !idx.OK {
			continue
		}
		g := GPU{
			Index:    int(idx.V),
			UUID:     r["uuid"].str(),
			Serial:   r["serial"].str(),
			PCIBusID: r["pci.bus_id"].str(),
			Model:    r["name"].str(),
		}
		g.Lost = g.UUID == ""
		l.GPUs = append(l.GPUs, g)
	}
	return l, nil
}

// Health is one GPU's row of the health query.
type Health struct {
	Index    int
	UUID     string
	PCIBusID string
	Temp     OptInt
	// ECC error counts: volatile is since the driver loaded, aggregate is
	// for the life of the GPU.
	CorrectedVolatile, CorrectedAggregate     OptInt
	UncorrectedVolatile, UncorrectedAggregate OptInt
	HWSlowdown, HWThermal, HWPowerBrake       OptBool
}

// QueryHealth runs the health query.
func (s *System) QueryHealth(ctx context.Context) ([]Health, []string, error) {
	t, err := s.query(ctx, "gpu", healthFields, "csv,noheader,nounits")
	if err != nil {
		return nil, nil, err
	}
	var out []Health
	for _, r := range t.Rows {
		idx := r["index"].num()
		if !idx.OK || !r["uuid"].Known {
			continue // a lost GPU: the caller sees it as missing
		}
		out = append(out, Health{
			Index:                int(idx.V),
			UUID:                 r["uuid"].str(),
			PCIBusID:             r["pci.bus_id"].str(),
			Temp:                 r["temperature.gpu"].num(),
			CorrectedVolatile:    r["ecc.errors.corrected.volatile.total"].num(),
			CorrectedAggregate:   r["ecc.errors.corrected.aggregate.total"].num(),
			UncorrectedVolatile:  r["ecc.errors.uncorrected.volatile.total"].num(),
			UncorrectedAggregate: r["ecc.errors.uncorrected.aggregate.total"].num(),
			HWSlowdown:           r["clocks_throttle_reasons.hw_slowdown"].flag(),
			HWThermal:            r["clocks_throttle_reasons.hw_thermal_slowdown"].flag(),
			HWPowerBrake:         r["clocks_throttle_reasons.hw_power_brake_slowdown"].flag(),
		})
	}
	return out, t.LostPCI, nil
}

// Remap is one GPU's row of --query-remapped-rows.
type Remap struct {
	UUID, PCIBusID             string
	Correctable, Uncorrectable OptInt
	Pending, Failure           OptBool
}

// QueryRemappedRows runs --query-remapped-rows. A GPU model without row
// remapping has no row.
func (s *System) QueryRemappedRows(ctx context.Context) ([]Remap, error) {
	t, err := s.query(ctx, "remapped-rows", remapFields, "csv,noheader")
	if err != nil {
		return nil, err
	}
	var out []Remap
	for _, r := range t.Rows {
		if !r["gpu_uuid"].Known {
			continue
		}
		out = append(out, Remap{
			UUID:          r["gpu_uuid"].str(),
			PCIBusID:      r["gpu_bus_id"].str(),
			Correctable:   r["remapped_rows.correctable"].num(),
			Uncorrectable: r["remapped_rows.uncorrectable"].num(),
			Pending:       r["remapped_rows.pending"].flag(),
			Failure:       r["remapped_rows.failure"].flag(),
		})
	}
	return out, nil
}

// DriverInfo is one GPU's row of the driver query. Empty strings are
// unknown.
type DriverInfo struct {
	Index                                 int
	UUID                                  string
	Driver, VBIOS                         string
	PersistenceMode, ComputeMode, ECCMode string
}

// QueryDriver runs the driver and mode query.
func (s *System) QueryDriver(ctx context.Context) ([]DriverInfo, error) {
	t, err := s.query(ctx, "gpu", driverFields, "csv,noheader")
	if err != nil {
		return nil, err
	}
	var out []DriverInfo
	for _, r := range t.Rows {
		idx := r["index"].num()
		if !idx.OK {
			continue
		}
		out = append(out, DriverInfo{
			Index:           int(idx.V),
			UUID:            r["uuid"].str(),
			Driver:          r["driver_version"].str(),
			VBIOS:           r["vbios_version"].str(),
			PersistenceMode: r["persistence_mode"].str(),
			ComputeMode:     r["compute_mode"].str(),
			ECCMode:         r["ecc.mode.current"].str(),
		})
	}
	return out, nil
}

// App is one compute process on a GPU.
type App struct {
	GPUUUID string
	PID     int64
	Name    string
}

// QueryComputeApps lists the compute processes on all GPUs. No output means
// none. The container needs the host PID namespace to see them.
func (s *System) QueryComputeApps(ctx context.Context) ([]App, error) {
	t, err := s.query(ctx, "compute-apps", appFields, "csv,noheader")
	if err != nil {
		return nil, err
	}
	var out []App
	for _, r := range t.Rows {
		out = append(out, App{GPUUUID: r["gpu_uuid"].str(), PID: r["pid"].num().V, Name: r["process_name"].str()})
	}
	// A line that is not a row here is not a message to ignore: a process
	// name with a comma in it, say. Count it as a process, so a reset is
	// refused when in doubt.
	for _, n := range t.Notes {
		if strings.HasPrefix(n, "GPU-") {
			out = append(out, App{Name: n})
		}
	}
	return out, nil
}

var cudaRE = regexp.MustCompile(`(?i)CUDA Version\s*:\s*([0-9][0-9.]*)`)

// CUDAVersion returns the CUDA version the driver supports. It is not a
// --query-gpu field: newer drivers print it for --version, and every driver
// prints it in the header of the plain status table.
func (s *System) CUDAVersion(ctx context.Context) (string, error) {
	var firstErr error
	for _, args := range [][]string{{"--version"}, {}} {
		out, err := s.smi(ctx, args...)
		if m := cudaRE.FindSubmatch(out); m != nil {
			return string(m[1]), nil
		}
		if errors.Is(err, ErrSMINotFound) || errors.Is(err, ErrSMITimeout) {
			return "", err
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return "", fmt.Errorf("nvidia: CUDA version not reported: %w", firstErr)
	}
	return "", errors.New("nvidia: CUDA version not reported by nvidia-smi")
}
