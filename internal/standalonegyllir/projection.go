package standalonegyllir

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type ProjectionConfig struct {
	Listen           string `json:"listen"`
	Resource         string `json:"resource"`
	ReaderClientID   string `json:"readerClientID"`
	VerifierClientID string `json:"verifierClientID"`
	BackendID        string `json:"backendID"`
}

type RoomObservation struct {
	Players    int
	Capacity   int
	Generation string
	// Open is the public browse eligibility used by the v1 projection.
	Open bool
	// Joinable is the route eligibility regardless of public visibility.
	Joinable bool
	InGame   bool
	// Access is the configured/derived AccessPolicy for publication.
	Access string
	// Label is the localized server label for the directory row.
	Label string
	// CreatedAt is the room instance creation time.
	CreatedAt time.Time
}

type projectionData struct {
	Deployment string    `json:"deployment_id"`
	Backend    string    `json:"backend_id"`
	Lobby      string    `json:"lobby_id"`
	Generation string    `json:"generation"`
	Observed   time.Time `json:"observed_at"`
	Received   time.Time `json:"received_at"`
	Players    int       `json:"players"`
	Capacity   int       `json:"capacity"`
	State      string    `json:"state"`
	Enhanced   bool      `json:"enhanced"`
	Ports      []int     `json:"transfer_ports"`
}

type projection struct {
	config Config
	api    *api
	room   func() RoomObservation
}

func (a *Admission) SetListening(listening bool) { a.listening.Store(listening) }
func (a *Admission) Listening() bool             { return a.listening.Load() }

func (a *Admission) Projection(secret string, room func() RoomObservation) (*http.Server, error) {
	cfg := a.config.Projection
	host, port, err := net.SplitHostPort(cfg.Listen)
	number, numberErr := strconv.Atoi(port)
	if err != nil || numberErr != nil || number < 1 || number > 65535 || !net.ParseIP(host).IsLoopback() ||
		cfg.ReaderClientID == "" || cfg.ReaderClientID == a.config.ClientID ||
		cfg.VerifierClientID == "" || cfg.VerifierClientID == a.config.ClientID || cfg.VerifierClientID == cfg.ReaderClientID || cfg.BackendID == "" ||
		len(cfg.BackendID) > 64 || strings.TrimSpace(cfg.BackendID) != cfg.BackendID ||
		secret == "" || room == nil {
		return nil, errors.New("invalid standalone Gyllir projection configuration")
	}
	if !validHTTPSRoot(cfg.Resource) {
		return nil, errors.New("standalone Gyllir projection requires an HTTPS resource")
	}
	client, err := newAPI(a.config, secret)
	if err != nil {
		return nil, err
	}
	client.config.ClientID = cfg.VerifierClientID
	client.resource, client.scope = "", "ops.token.verify"
	a.room = room
	p := projection{config: a.config, api: client, room: room}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/rw/lobby-projection", p.serve)
	return &http.Server{
		Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 3 * time.Second,
		WriteTimeout: 7 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8 << 10,
	}, nil
}

func (p projection) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	var requestID [16]byte
	_, _ = rand.Read(requestID[:])
	response := map[string]any{"success": false, "meta": map[string]string{"request_id": hex.EncodeToString(requestID[:])}}
	send := func(status int, code string, data any) {
		response["success"] = status == http.StatusOK
		response["message"] = ""
		if code != "" {
			response["code"] = code
		}
		if data != nil {
			response["data"] = data
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(response)
	}

	header := r.Header.Values("Authorization")
	if len(header) != 1 {
		send(http.StatusUnauthorized, "rw_auth_refused", nil)
		return
	}
	scheme, token, ok := strings.Cut(header[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || len(token) > 1024 || strings.ContainsAny(token, " \t,\r\n") {
		send(http.StatusUnauthorized, "rw_auth_refused", nil)
		return
	}
	allowed, err := p.authorize(r, token)
	if err != nil {
		send(http.StatusServiceUnavailable, "rw_dependency_unavailable", nil)
		return
	}
	if !allowed {
		send(http.StatusForbidden, "rw_auth_refused", nil)
		return
	}

	now := time.Now().UTC()
	room := p.room()
	if room.Capacity < 1 || room.Players < 0 || room.Generation == "" {
		send(http.StatusServiceUnavailable, "rw_dependency_unavailable", nil)
		return
	}
	state := "closed"
	switch {
	case room.InGame:
		state = "in_game"
	case room.Players >= room.Capacity:
		state = "full"
	case room.Open:
		state = "open"
	}
	w.Header().Set("X-Armorial-RW-Issuer", p.config.Issuer)
	w.Header().Set("X-Armorial-RW-Verification-Version", "2")
	send(http.StatusOK, "", projectionData{
		Deployment: p.config.Deployment, Backend: p.config.Projection.BackendID, Lobby: p.config.Lobby,
		Generation: room.Generation, Observed: now, Received: now, Players: room.Players,
		Capacity: room.Capacity, State: state, Enhanced: true, Ports: []int{},
	})
}

func (p projection) authorize(r *http.Request, incoming string) (bool, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	token, err := p.api.credential(ctx)
	if err != nil {
		return false, err
	}
	resource := p.config.Projection.Resource
	body, err := json.Marshal(map[string]string{"token": incoming, "resource": resource})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api.config.CoreURL+"/internal/verify-token", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	var decision struct {
		Service  bool     `json:"is_service"`
		ClientID string   `json:"client_id"`
		Resource string   `json:"resource"`
		Scopes   []string `json:"scopes"`
	}
	err = p.api.call(req, &decision)
	var coreDecision socketDecision
	if errors.As(err, &coreDecision) {
		switch coreDecision {
		case "oauth_invalid_grant":
			return false, nil
		case "oauth_login_required":
			p.api.mu.Lock()
			if p.api.token == token {
				p.api.token = ""
			}
			p.api.mu.Unlock()
		}
	}
	if err != nil {
		return false, err
	}
	return decision.Service && decision.ClientID == p.config.Projection.ReaderClientID &&
		decision.Resource == resource && slices.Contains(decision.Scopes, "rw_lobby_read"), nil
}
