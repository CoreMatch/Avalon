package gateway

import (
	"net/http"
	"time"
)

// RecordAdmission captures the exact room generation from the admitting game
// connection. Guidance can be queued or delivered separately.
func (s *Session) RecordAdmission(roomCreatedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateBound && s.admittedAtGeneration.IsZero() {
		s.admittedAtGeneration = roomCreatedAt
	}
}

func (g *Gateway) handleSessionAdmission(w http.ResponseWriter, r *http.Request) {
	peer := g.forwardingPeer(r.RemoteAddr, r.TLS)
	if peer == "" {
		writeErr(w, http.StatusForbidden, CodeForbidden, "trusted admission peer required")
		return
	}
	s := g.registry.Get(r.PathValue("sessionID"))
	if s == nil {
		writeErr(w, http.StatusNotFound, CodeSessionNotFound, "session not found")
		return
	}
	s.mu.Lock()
	samePeer := peer == s.forwardingPeer
	state, generation := s.state, s.admittedAtGeneration
	s.mu.Unlock()
	switch {
	case !samePeer:
		writeErr(w, http.StatusForbidden, CodeForbidden, "admission peer differs from game peer")
	case state == StateClosed:
		writeErr(w, http.StatusGone, CodeSessionExpired, "session is closed")
	case state != StateBound || generation.IsZero():
		w.WriteHeader(http.StatusAccepted)
	default:
		writeJSON(w, http.StatusOK, map[string]string{
			"backendId": g.cfg.BackendID, "roomCode": g.cfg.RoomCode,
			"roomCreatedAt": generation.UTC().Format(time.RFC3339Nano),
		})
	}
}
