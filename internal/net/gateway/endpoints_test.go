package gateway

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestEndpointReportUsesBoundAddresses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CascadeEndpoints.json")
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := newEndpointReport(path, "isolated-room")
	if err != nil {
		t.Fatal(err)
	}
	game, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer game.Close()
	control, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	report.record(game.Addr(), false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("report exists before both listeners are bound: %v", err)
	}
	report.record(control.Addr(), true)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got endpoints
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := endpoints{BackendID: "isolated-room", GameAddress: game.Addr().String(), ControlAddress: control.Addr().String()}
	if got != want {
		t.Fatalf("endpoint report = %+v, want %+v", got, want)
	}
	report.stop()
	report.record(control.Addr(), true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("endpoint report exists after shutdown: %v", err)
	}
}
