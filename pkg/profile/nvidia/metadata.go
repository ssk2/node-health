package nvidia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CloudInstance is what the cloud says about the VM this node is.
type CloudInstance struct {
	// CSP is the provider name stored on the machine, e.g. CSPGCE.
	CSP string
	// InstanceID is the VM's ID.
	InstanceID string
	// Zone is the short zone name, e.g. us-central1-a.
	Zone string
	// PhysicalHost identifies the host under the VM, or is empty when the
	// provider does not expose it to this VM.
	PhysicalHost string
}

// MetadataSource asks the cloud metadata server about this VM. ok is false,
// with no error, when the node is not a cloud VM (nothing answers as a
// metadata server). An error means a metadata server answered but could not
// be read.
type MetadataSource interface {
	Instance(ctx context.Context) (inst CloudInstance, ok bool, err error)
}

// GCEMetadata reads the GCE metadata server.
type GCEMetadata struct {
	// Host is host[:port] of the server.
	Host string
	// Timeout bounds the whole lookup. It is short: off GCE nothing
	// answers at the address and the lookup has to give up quickly.
	Timeout time.Duration
	Client  *http.Client
}

// NewGCEMetadata returns the client for the server at host.
func NewGCEMetadata(host string) *GCEMetadata {
	return &GCEMetadata{Host: host, Timeout: defaultMetadataLimit, Client: &http.Client{}}
}

// Paths under /computeMetadata/v1/.
const (
	metadataInstanceID = "instance/id"
	metadataZone       = "instance/zone"
	// The physical host is published as an instance attribute, and only for
	// VMs GCE reports it for (e.g. with a compact placement policy). GKE's
	// metadata server for Workload Identity pods hides instance attributes,
	// so a pod sees it only on the host network.
	metadataPhysicalHost = "instance/attributes/physical_host"
)

func (m *GCEMetadata) Instance(ctx context.Context) (CloudInstance, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, m.Timeout)
	defer cancel()
	id, found, err := m.get(ctx, metadataInstanceID)
	if err != nil {
		var na notMetadataError
		if errors.As(err, &na) {
			return CloudInstance{}, false, nil
		}
		return CloudInstance{}, false, err
	}
	if !found || id == "" {
		return CloudInstance{}, false, errors.New("nvidia: the metadata server has no instance ID")
	}
	inst := CloudInstance{CSP: CSPGCE, InstanceID: id}
	// The zone comes as projects/<number>/zones/<zone>.
	if zone, found, err := m.get(ctx, metadataZone); err == nil && found {
		inst.Zone = zone[strings.LastIndexByte(zone, '/')+1:]
	}
	if host, found, err := m.get(ctx, metadataPhysicalHost); err == nil && found {
		inst.PhysicalHost = host
	}
	return inst, true, nil
}

// notMetadataError is a failure that means there is no GCE metadata server
// here at all: nothing listening, or something else answering.
type notMetadataError struct{ err error }

func (e notMetadataError) Error() string { return e.err.Error() }

// get reads one value. found is false for a 404.
func (m *GCEMetadata) get(ctx context.Context, path string) (value string, found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+m.Host+"/computeMetadata/v1/"+path, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := m.Client.Do(req)
	if err != nil {
		return "", false, notMetadataError{err}
	}
	defer resp.Body.Close()
	if resp.Header.Get("Metadata-Flavor") != "Google" {
		return "", false, notMetadataError{fmt.Errorf("%s did not answer as a GCE metadata server", m.Host)}
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("nvidia: metadata %s: %s", path, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", false, fmt.Errorf("nvidia: metadata %s: %w", path, err)
	}
	return strings.TrimSpace(string(b)), true, nil
}
