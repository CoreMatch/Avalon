package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/CoreMatch/Avalon/internal/plugin"
)

var tournamentLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func tournamentReceiverReady() bool { return plugin.Default().TournamentReceiverReady() }

type tournamentTransferRequest struct {
	PlayerID      string    `json:"playerId"`
	RoomCode      string    `json:"roomCode"`
	RoomCreatedAt time.Time `json:"roomCreatedAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Fixture       string    `json:"fixture"`
	Team          string    `json:"team"`
}

func (g *Gateway) handleTransferContext(w http.ResponseWriter, r *http.Request) {
	peer := g.forwardingPeer(r.RemoteAddr, r.TLS)
	if peer == "" {
		writeErr(w, http.StatusForbidden, CodeForbidden, "trusted transfer peer required")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	var input tournamentTransferRequest
	now := time.Now()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
		input.RoomCode != g.cfg.RoomCode || input.RoomCreatedAt.IsZero() ||
		!now.Before(input.ExpiresAt) || input.ExpiresAt.After(now.Add(35*time.Second)) ||
		!tournamentLabel.MatchString(input.Fixture) || !tournamentLabel.MatchString(input.Team) {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "invalid tournament transfer context")
		return
	}
	session := g.registry.Get(r.PathValue("sessionID"))
	if session == nil {
		writeErr(w, http.StatusNotFound, CodeSessionNotFound, "transfer session is absent")
		return
	}
	room, err := defaultRoom()
	if err != nil || !room.CreatedAt.Equal(input.RoomCreatedAt) {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "transfer target instance is absent")
		return
	}
	session.mu.Lock()
	if !session.acceptsTransferContext(peer, input.PlayerID) {
		session.mu.Unlock()
		writeErr(w, http.StatusForbidden, CodeForbidden, "current signed-in transfer session required")
		return
	}
	session.transferContextStarted = true
	session.mu.Unlock()

	ctx, cancel := context.WithDeadline(r.Context(), input.ExpiresAt)
	defer cancel()
	err = plugin.Default().DeliverTournamentTransfer(ctx, plugin.TournamentTransfer{
		DeliveryID: session.ID, Namespace: "tournament", PlayerID: input.PlayerID,
		RoomCode: input.RoomCode, RoomCreatedAt: input.RoomCreatedAt, ExpiresAt: input.ExpiresAt,
		Fixture: input.Fixture, Team: input.Team,
	})
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "transfer context receiver unavailable")
		return
	}
	room, err = defaultRoom()
	session.mu.Lock()
	signedIn := session.state == StateBound && time.Now().Before(session.forwarded.ExpiresAt) &&
		(session.forwarded.Method == "local" || session.forwarded.Method == "enhanced")
	ready := ctx.Err() == nil && signedIn && err == nil && room.CreatedAt.Equal(input.RoomCreatedAt)
	session.transferContextDelivered = ready
	session.mu.Unlock()
	if !ready {
		writeErr(w, http.StatusConflict, CodeSessionIdentityConflict, "transfer session changed before acknowledgement")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The caller holds the session lock. One attempted delivery is allowed per connection.
func (s *Session) acceptsTransferContext(peer, player string) bool {
	return peer == s.forwardingPeer && s.state == StateBound && player == s.playerID &&
		!s.transferContextStarted && !s.registrationStarted && s.admittedAtGeneration.IsZero() && time.Now().Before(s.forwarded.ExpiresAt) &&
		(s.forwarded.Method == "local" || s.forwarded.Method == "enhanced")
}
