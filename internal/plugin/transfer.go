package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

type TournamentTransfer struct {
	DeliveryID    string    `json:"deliveryId"`
	Namespace     string    `json:"namespace"`
	PlayerID      string    `json:"playerId"`
	RoomCode      string    `json:"roomCode"`
	RoomCreatedAt time.Time `json:"roomCreatedAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
	Fixture       string    `json:"fixture"`
	Team          string    `json:"team"`
}

func (h *Hub) tournamentReceiver() *Plugin {
	if h == nil {
		return nil
	}
	for _, p := range h.plugins {
		if p.disabled || !slices.Contains(p.entry.TransferNamespaces, "tournament") {
			continue
		}
		p.mu.Lock()
		supported := p.ready && p.manifest != nil && slices.Contains(p.manifest.TransferNamespaces, "tournament")
		p.mu.Unlock()
		if supported {
			return p
		}
	}
	return nil
}

func (h *Hub) TournamentReceiverReady() bool { return h.tournamentReceiver() != nil }

func (h *Hub) DeliverTournamentTransfer(ctx context.Context, input TournamentTransfer) error {
	p := h.tournamentReceiver()
	if p == nil {
		return errors.New("transfer receiver unavailable")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, p.cappedTimeout(h.admissionTimeout()))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.entry.BaseURL, "/")+"/v1/transfers/context", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	signRequest(req, p.secrets[0], body)
	client := *h.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 2049))
	if err != nil || len(payload) > 2048 || resp.StatusCode != http.StatusOK || verifyResponse(p.secrets, resp, payload) != nil {
		return errors.New("transfer acknowledgement unavailable")
	}
	var ack struct {
		DeliveryID string `json:"deliveryId"`
		Accepted   bool   `json:"accepted"`
	}
	if json.Unmarshal(payload, &ack) != nil || !ack.Accepted || ack.DeliveryID != input.DeliveryID {
		return errors.New("transfer context was not acknowledged")
	}
	return nil
}
