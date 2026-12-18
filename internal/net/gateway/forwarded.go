package gateway

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"time"
)

type forwardedState struct {
	BackendID string    `json:"backendId"`
	PlayerID  string    `json:"playerId"`
	Revision  int64     `json:"revision"`
	ExpiresAt time.Time `json:"expiresAt"`
	Method    string    `json:"method"`
	Locale    string    `json:"locale"`
	ClientIP  string    `json:"clientIp,omitempty"`
}

// forwardingPeer identifies the authenticated endpoint on both connections.
func (g *Gateway) forwardingPeer(addr string, tlsState *tls.ConnectionState) string {
	switch g.cfg.TrustMode {
	case TrustPinned:
		if tlsState != nil && len(tlsState.PeerCertificates) > 0 && fingerprintMatches(tlsState.PeerCertificates[0].Raw, g.cfg.PinnedFingerprints) {
			digest := sha256.Sum256(tlsState.PeerCertificates[0].Raw)
			return hex.EncodeToString(digest[:])
		}
	case TrustIP:
		if ip := remoteIP(addr); ip.IsLoopback() && g.cfg.TrustedIPs.contains(ip) {
			return ip.String()
		}
	}
	return ""
}

func (g *Gateway) handleForwardedState(w http.ResponseWriter, r *http.Request) {
	peer := g.forwardingPeer(r.RemoteAddr, r.TLS)
	if peer == "" {
		writeErr(w, http.StatusForbidden, CodeForbidden, "trusted forwarding peer required")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	var state forwardedState
	now := time.Now()
	if decoder.Decode(&state) != nil || decoder.Decode(new(any)) != io.EOF ||
		state.BackendID != g.cfg.BackendID || len(state.PlayerID) == 0 || len(state.PlayerID) > 128 ||
		state.Revision <= 0 || !now.Before(state.ExpiresAt) || state.ExpiresAt.After(now.Add(30*time.Second)) ||
		len(state.Locale) > 32 || (state.Method != "anonymous" && state.Method != "local" && state.Method != "enhanced") {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "invalid forwarded state")
		return
	}
	if state.ClientIP != "" {
		addr, err := netip.ParseAddr(state.ClientIP)
		if err != nil || addr.Zone() != "" || addr.IsUnspecified() || addr.IsMulticast() {
			writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "invalid client address")
			return
		}
		state.ClientIP = addr.Unmap().String()
	}
	s := g.registry.Get(r.PathValue("sessionID"))
	if s == nil {
		writeErr(w, http.StatusNotFound, CodeSessionNotFound, "session is absent")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case peer != s.forwardingPeer:
		writeErr(w, http.StatusForbidden, CodeForbidden, "forwarding peer differs from game peer")
	case s.state == StateClosed:
		writeErr(w, http.StatusGone, CodeSessionExpired, "session is closed")
	case s.state != StateBound || state.PlayerID != s.playerID:
		writeErr(w, http.StatusConflict, CodeSessionIdentityConflict, "session identity does not match")
	case state.Revision < s.forwarded.Revision || state.Revision == s.forwarded.Revision && !state.sameAs(s.forwarded):
		writeErr(w, http.StatusConflict, CodeSessionIdentityConflict, "forwarded revision is stale or conflicting")
	default:
		if state.Method == "anonymous" || !now.Before(s.forwarded.ExpiresAt) {
			s.lobby.active = 0
		}
		s.forwarded = state
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s forwardedState) sameAs(other forwardedState) bool {
	s.ExpiresAt = s.ExpiresAt.UTC()
	other.ExpiresAt = other.ExpiresAt.UTC()
	return s == other
}

func (s *Session) currentForwardedState() forwardedState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateBound && time.Now().Before(s.forwarded.ExpiresAt) {
		return s.forwarded
	}
	return forwardedState{}
}

func (s *Session) SanctionIP() string { return s.currentForwardedState().ClientIP }

// ForwardedSignIn distinguishes an expired or anonymous assertion from a
// legacy session that has never used state forwarding.
func (s *Session) ForwardedSignIn() (signedIn, negotiated bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.forwarded
	return s.state == StateBound && time.Now().Before(state.ExpiresAt) &&
		(state.Method == "local" || state.Method == "enhanced"), state.Revision != 0
}
