package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestForwardedStateBindsPeerPlayerAndRevision(t *testing.T) {
	ips, err := ParseIPAllowList([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{
		cfg:      Config{BackendID: "lobby", TrustMode: TrustIP, TrustedIPs: ips},
		registry: NewRegistry(time.Minute),
	}
	s := g.registry.Register("session", nil)
	t.Cleanup(s.close)
	s.forwardingPeer = "127.0.0.1"
	state := forwardedState{
		BackendID: "lobby", PlayerID: "player", Revision: 1, Method: "local",
		ExpiresAt: time.Now().Add(20 * time.Second).UTC(), Locale: "en", ClientIP: "203.0.113.7",
	}
	send := func(peer string, state forwardedState, want int) {
		t.Helper()
		body, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPut, "/v1/sessions/session/forwarded-state", bytes.NewReader(body))
		req.RemoteAddr = peer
		w := httptest.NewRecorder()
		g.trustMiddleware(g.controlRouter()).ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("update status %d, want %d (%s)", w.Code, want, w.Body.String())
		}
	}
	send("127.0.0.1:1234", state, http.StatusConflict)
	if err := s.bind("player", "jti"); err != nil {
		t.Fatal(err)
	}
	send("127.0.0.2:1234", state, http.StatusForbidden)
	send("127.0.0.1:1234", state, http.StatusNoContent)
	send("127.0.0.1:5678", state, http.StatusNoContent)
	if s.SanctionIP() != "203.0.113.7" || s.currentForwardedState().Method != "local" {
		t.Fatal("trusted state missing after update")
	}
	wrongDestination := state
	wrongDestination.BackendID = "other"
	wrongDestination.Revision++
	send("127.0.0.1:5678", wrongDestination, http.StatusBadRequest)
	if current := s.currentForwardedState(); current.BackendID != "lobby" || current.Revision != 1 || s.SanctionIP() != "203.0.113.7" {
		t.Fatal("wrong destination changed the current player state")
	}
	changed := state
	changed.Method = "anonymous"
	send("127.0.0.1:1234", changed, http.StatusConflict)
	changed.Revision++
	send("127.0.0.1:1234", changed, http.StatusNoContent)
	send("127.0.0.1:1234", state, http.StatusConflict)
	if s.currentForwardedState().Method != "anonymous" {
		t.Fatal("logout state was replaced by a stale update")
	}
	s.mu.Lock()
	s.forwarded.ExpiresAt = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if s.SanctionIP() != "" || s.currentForwardedState().Method != "" {
		t.Fatal("expired state still authorizes use")
	}
}
