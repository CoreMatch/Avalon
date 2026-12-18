package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAdmissionIsExactAndIndependentOfGuidance(t *testing.T) {
	ips, err := ParseIPAllowList([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{
		cfg:      Config{BackendID: "backend", RoomCode: "R17", TrustMode: TrustIP, TrustedIPs: ips},
		registry: NewRegistry(time.Minute),
	}
	s := g.registry.Register("session", nil)
	t.Cleanup(s.close)
	s.forwardingPeer = "127.0.0.1"
	get := func(addr string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/sessions/session/admission", nil)
		req.RemoteAddr = addr
		response := httptest.NewRecorder()
		g.trustMiddleware(g.controlRouter()).ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("admission status %d, want %d (%s)", response.Code, want, response.Body.String())
		}
		return response
	}
	created := time.Now().UTC()
	s.RecordAdmission(created)
	if err := s.bind("player", "jti"); err != nil {
		t.Fatal(err)
	}
	get("127.0.0.1:1234", http.StatusAccepted)
	s.RecordAdmission(created)
	s.RecordAdmission(created.Add(time.Second))
	get("127.0.0.2:1234", http.StatusForbidden)
	for range 2 {
		body := get("127.0.0.1:1234", http.StatusOK).Body
		var result map[string]string
		if err := json.NewDecoder(body).Decode(&result); err != nil ||
			result["roomCode"] != "R17" || result["backendId"] != "backend" || result["roomCreatedAt"] != created.Format(time.RFC3339Nano) {
			t.Fatalf("wrong admission %+v (%v)", result, err)
		}
	}
	if s.guidanceQueued {
		t.Fatal("admission lookup sent guidance")
	}
	s.close()
	get("127.0.0.1:1234", http.StatusGone)
}
