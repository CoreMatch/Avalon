package gateway

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/CoreMatch/Avalon/internal/util/log"
)

type endpoints struct {
	BackendID      string `json:"backendId"`
	GameAddress    string `json:"gameAddress"`
	ControlAddress string `json:"controlAddress"`
}

type endpointReport struct {
	mu      sync.Mutex
	path    string
	value   endpoints
	stopped bool
}

func newEndpointReport(path, backendID string) (*endpointReport, error) {
	if path == "" {
		return nil, nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove previous Cascade endpoint report: %w", err)
	}
	return &endpointReport{path: path, value: endpoints{BackendID: backendID}}, nil
}

// ReportGameAddress receives the actual address, including an OS-assigned port.
func (g *Gateway) ReportGameAddress(addr net.Addr) {
	if g.endpoints != nil {
		g.endpoints.record(addr, false)
	}
}

func (r *endpointReport) record(addr net.Addr, control bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	if control {
		r.value.ControlAddress = addr.String()
	} else {
		r.value.GameAddress = addr.String()
	}
	if r.value.GameAddress != "" && r.value.ControlAddress != "" {
		if err := r.write(); err != nil {
			log.Errorf("[Cascade]", "could not write listener addresses: {0}", err)
		}
	}
}

func (r *endpointReport) write() error {
	f, err := os.CreateTemp(filepath.Dir(r.path), ".cascade-endpoints-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	encodeErr := json.NewEncoder(f).Encode(r.value)
	closeErr := f.Close()
	if encodeErr != nil {
		return encodeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), r.path)
}

func (r *endpointReport) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	if err := os.Remove(r.path); err != nil && !os.IsNotExist(err) {
		log.Errorf("[Cascade]", "could not remove listener addresses: {0}", err)
	}
}
