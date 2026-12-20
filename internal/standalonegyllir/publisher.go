package standalonegyllir

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/CoreMatch/Avalon/internal/invitation"
)

const (
	heartbeatInterval = 5 * time.Second
	freshness         = 15 * time.Second
)

type publisherRegisterRequest struct {
	RequestID         string `json:"request_id"`
	Deployment        string `json:"deployment_id"`
	Publisher         string `json:"publisher_id"`
	Kind              string `json:"kind"`
	PublicLobby       string `json:"public_lobby_id"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	ProtocolRevisions []int  `json:"protocol_revisions"`
	Build             int    `json:"build"`
	Mode              string `json:"mode"`
}

type publisherRegisterResult struct {
	Deployment     string    `json:"deployment_id"`
	PublicLobby    string    `json:"public_lobby_id"`
	WriterEpoch    int64     `json:"writer_epoch"`
	Code           string    `json:"code"`
	Deadline       time.Time `json:"deadline"`
	RenewalSeconds int       `json:"renewal_interval_seconds"`
}

type publisherUpsertRequest struct {
	RequestID     string     `json:"request_id"`
	Deployment    string     `json:"deployment_id"`
	PublicLobby   string     `json:"public_lobby_id"`
	Publisher     string     `json:"publisher_id"`
	WriterEpoch   int64      `json:"writer_epoch"`
	Revision      int64      `json:"revision"`
	Destination   string     `json:"destination_id"`
	Generation    string     `json:"generation"`
	Kind          string     `json:"kind"`
	State         string     `json:"state"`
	Capacity      int        `json:"capacity"`
	Occupancy     int        `json:"occupancy"`
	Access        string     `json:"access"`
	Label         string     `json:"label"`
	Host          string     `json:"host"`
	Port          int        `json:"port"`
	RouteRevision int64      `json:"route_revision"`
	EvidenceAgeMS int        `json:"evidence_age_ms"`
	Build         int        `json:"build"`
	Mode          string     `json:"mode"`
	CreationTime  *time.Time `json:"creation_time,omitempty"`
}

type publisherUpsertResult struct {
	Revision   int64                        `json:"revision"`
	Deadline   time.Time                    `json:"deadline"`
	Assignment *invitationAssignmentPayload `json:"assignment,omitempty"`
}

type invitationAssignmentPayload struct {
	Destination string    `json:"destination_id"`
	Revision    int64     `json:"revision"`
	State       string    `json:"state"`
	Expires     time.Time `json:"expires_at"`
	Code        string    `json:"code,omitempty"`
}

type publisherWithdrawRequest struct {
	RequestID        string `json:"request_id"`
	Deployment       string `json:"deployment_id"`
	PublicLobby      string `json:"public_lobby_id"`
	Publisher        string `json:"publisher_id"`
	WriterEpoch      int64  `json:"writer_epoch"`
	Destination      string `json:"destination_id"`
	Generation       string `json:"generation"`
	ExpectedRevision int64  `json:"expected_revision"`
}

type publisherWithdrawResult struct {
	State       string `json:"state"`
	Revision    int64  `json:"revision"`
	Outstanding []any  `json:"outstanding,omitempty"`
}

type pendingWithdrawal struct {
	RequestID        string `json:"request_id"`
	Destination      string `json:"destination_id"`
	Generation       string `json:"generation"`
	ExpectedRevision int64  `json:"expected_revision"`
}

type publisherState struct {
	Deployment       string              `json:"deployment_id"`
	PublicLobby      string              `json:"public_lobby_id"`
	LobbyDestination string              `json:"lobby_destination"`
	LobbyGeneration  string              `json:"lobby_generation"`
	Revision         int64               `json:"revision"`
	RouteRevision    int64               `json:"route_revision"`
	WriterEpoch      int64               `json:"writer_epoch"`
	Code             string              `json:"code"`
	Pending          []pendingWithdrawal `json:"pending_withdrawals,omitempty"`
}

// Publisher registers this standalone Avalon with Gyllir, renews the stable
// public lobby destination and publishes the current assignment to the local
// invitation display.
type Publisher struct {
	config         Config
	api            *api
	observe        func() RoomObservation
	setDestination func(destination, generation string)
	statePath      string
	stateMu        sync.Mutex
	state          publisherState
	code           string
	deadline       time.Time
	epoch          int64
	registered     bool
}

// NewPublisher creates the Gyllir publisher for a standalone Avalon.
func (a *Admission) NewPublisher(stateDir string, observe func() RoomObservation) (*Publisher, error) {
	if observe == nil {
		return nil, errors.New("standalone Gyllir publisher requires room observation")
	}
	raw, ok := a.api.(*api)
	if !ok || raw == nil {
		return nil, errors.New("standalone Gyllir publisher requires the API client")
	}
	if stateDir == "" {
		stateDir = filepath.Join("data", "standalone-gyllir")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	apiClient := raw.scoped("rw_invitation_manage")
	if apiClient == nil {
		return nil, errors.New("standalone Gyllir publisher credential is unavailable")
	}
	p := &Publisher{
		config:         a.config,
		api:            apiClient,
		observe:        observe,
		setDestination: a.setCurrentDestination,
		statePath:      filepath.Join(stateDir, "publisher.json"),
	}
	if err := p.load(); err != nil {
		return nil, err
	}
	a.publisher = p
	return p, nil
}

func newDestinationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])
}

func (p *Publisher) load() error {
	data, err := os.ReadFile(p.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return p.resetState()
	}
	if err != nil {
		return err
	}
	var state publisherState
	if json.Unmarshal(data, &state) != nil || !validDestination(state.LobbyDestination) || state.RouteRevision < 1 {
		return errors.New("standalone Gyllir publisher state is invalid")
	}
	if state.Deployment != p.config.Deployment || state.PublicLobby != p.config.Lobby {
		return p.resetState()
	}
	p.state = state
	return nil
}

func (p *Publisher) resetState() error {
	p.state = publisherState{
		Deployment:       p.config.Deployment,
		PublicLobby:      p.config.Lobby,
		LobbyDestination: newDestinationID(),
		RouteRevision:    1,
	}
	if p.state.LobbyDestination == "" {
		return errors.New("standalone Gyllir publisher: destination identity unavailable")
	}
	return p.saveLocked()
}

func validDestination(value string) bool {
	if len(value) != 26 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 'A' || value[i] > 'Z' {
			if value[i] < '2' || value[i] > '7' {
				return false
			}
		}
	}
	return true
}

func (p *Publisher) saveLocked() error {
	raw, err := json.Marshal(p.state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p.statePath)
	tmp, err := os.CreateTemp(dir, ".publisher-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, p.statePath)
}

func (p *Publisher) syncGeneration(observed RoomObservation) string {
	current := p.state.LobbyGeneration
	candidate := observed.Generation
	if !validGenerationText(candidate) {
		candidate = ""
	}
	if candidate != "" && candidate != current {
		p.state.LobbyGeneration = candidate
		_ = p.saveLocked()
		return candidate
	}
	if current == "" {
		if candidate != "" {
			current = candidate
		} else {
			current = newDestinationID()
		}
		p.state.LobbyGeneration = current
		_ = p.saveLocked()
	}
	return current
}

var errPublisherConflict = errors.New("standalone Gyllir: writer conflict")

func (p *Publisher) register(ctx context.Context) error {
	body := publisherRegisterRequest{
		RequestID:         newRequestID(),
		Deployment:        p.config.Deployment,
		Publisher:         p.config.PublisherID,
		Kind:              "standalone_avalon",
		PublicLobby:       p.config.Lobby,
		Host:              p.config.Host,
		Port:              p.config.Port,
		ProtocolRevisions: []int{2, 3},
		Build:             gameVersion,
		Mode:              p.config.Mode,
	}
	var result publisherRegisterResult
	if err := p.api.postRetry(ctx, "/v1/publishers/register", body, &result); err != nil {
		return err
	}
	if result.Deployment != p.config.Deployment || result.PublicLobby != p.config.Lobby ||
		result.WriterEpoch < 1 || len(result.Code) != 5 || !validLobbyCode(result.Code) || result.Deadline.IsZero() {
		return unavailable
	}
	p.stateMu.Lock()
	p.epoch = result.WriterEpoch
	p.code = result.Code
	p.deadline = result.Deadline
	p.registered = true
	p.state.WriterEpoch = result.WriterEpoch
	p.state.Code = result.Code
	err := p.saveLocked()
	p.stateMu.Unlock()
	return err
}

func validLobbyCode(code string) bool {
	if len(code) != 5 || code[0] < 'A' || code[0] > 'Z' {
		return false
	}
	for i := 1; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

func (p *Publisher) upsert(ctx context.Context, observed RoomObservation, generation string) error {
	p.stateMu.Lock()
	p.state.Revision++
	revision := p.state.Revision
	epoch := p.epoch
	routeRevision := p.state.RouteRevision
	if routeRevision < 1 {
		routeRevision = 1
	}
	destination := p.state.LobbyDestination
	p.stateMu.Unlock()

	state := "disabled"
	joinable := observed.Joinable || observed.Open
	switch {
	case observed.InGame:
		state = "in_game"
	case observed.Capacity >= 1 && observed.Players >= observed.Capacity:
		state = "full"
	case joinable:
		state = "open"
	}
	access := observed.Access
	if access == "" {
		access = p.config.Access
	}
	if access == "" {
		access = "public"
	}
	label := directoryLabel(observed.Label)
	capacity := observed.Capacity
	if capacity < 1 {
		capacity = 1
	}
	occupancy := observed.Players
	if occupancy < 0 {
		occupancy = 0
	}
	body := publisherUpsertRequest{
		RequestID:     newRequestID(),
		Deployment:    p.config.Deployment,
		PublicLobby:   p.config.Lobby,
		Publisher:     p.config.PublisherID,
		WriterEpoch:   epoch,
		Revision:      revision,
		Destination:   destination,
		Generation:    generation,
		Kind:          "public_lobby",
		State:         state,
		Capacity:      capacity,
		Occupancy:     occupancy,
		Access:        access,
		Label:         label,
		Host:          p.config.Host,
		Port:          p.config.Port,
		RouteRevision: routeRevision,
		EvidenceAgeMS: 0,
		Build:         gameVersion,
		Mode:          p.config.Mode,
	}
	if !observed.CreatedAt.IsZero() {
		createdAt := observed.CreatedAt.UTC()
		body.CreationTime = &createdAt
	}
	var result publisherUpsertResult
	if err := p.api.postRetry(ctx, "/v1/publishers/upsert", body, &result); err != nil {
		var decision socketDecision
		if errors.As(err, &decision) && decision == "rw_attempt_conflict" {
			return errPublisherConflict
		}
		return err
	}
	if result.Revision < revision || result.Deadline.IsZero() {
		return unavailable
	}
	p.stateMu.Lock()
	p.deadline = result.Deadline
	p.state.Revision = result.Revision
	code := p.code
	if result.Assignment != nil && result.Assignment.Code != "" {
		code = result.Assignment.Code
	}
	err := p.saveLocked()
	p.stateMu.Unlock()
	if err != nil {
		return err
	}
	p.setDestination(destination, generation)
	if code != "" && validLobbyCode(code) {
		_ = invitation.Default().SetAssignment(invitation.Assignment{
			Destination: destination,
			Generation:  generation,
			Code:        code,
			Revision:    result.Revision,
			Expires:     result.Deadline,
		})
	}
	return nil
}

func (p *Publisher) withdrawDestination(ctx context.Context, destination, generation string, expected int64) error {
	requestID := newRequestID()
	p.stateMu.Lock()
	p.state.Pending = append(p.state.Pending, pendingWithdrawal{
		RequestID: requestID, Destination: destination, Generation: generation, ExpectedRevision: expected,
	})
	_ = p.saveLocked()
	p.stateMu.Unlock()
	return p.reconcileWithdrawals(ctx)
}

func (p *Publisher) reconcileWithdrawals(ctx context.Context) error {
	p.stateMu.Lock()
	pending := append([]pendingWithdrawal(nil), p.state.Pending...)
	p.stateMu.Unlock()
	for _, item := range pending {
		p.stateMu.Lock()
		epoch := p.epoch
		p.stateMu.Unlock()
		body := publisherWithdrawRequest{
			RequestID:        item.RequestID,
			Deployment:       p.config.Deployment,
			PublicLobby:      p.config.Lobby,
			Publisher:        p.config.PublisherID,
			WriterEpoch:      epoch,
			Destination:      item.Destination,
			Generation:       item.Generation,
			ExpectedRevision: item.ExpectedRevision,
		}
		var result publisherWithdrawResult
		if err := p.api.postRetry(ctx, "/v1/publishers/withdraw", body, &result); err != nil {
			return err
		}
		if result.State != "withdrawn" && result.State != "suspended" {
			return unavailable
		}
		p.stateMu.Lock()
		filtered := p.state.Pending[:0]
		for _, candidate := range p.state.Pending {
			if candidate.RequestID != item.RequestID {
				filtered = append(filtered, candidate)
			}
		}
		p.state.Pending = filtered
		err := p.saveLocked()
		p.stateMu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func directoryLabel(label string) string {
	var b strings.Builder
	for _, r := range label {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte(' ')
		case strings.ContainsRune(",<>:/\\&", r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if out == "" {
		out = "Avalon"
	}
	// Bound to 15 UTF-16 units without splitting a supplementary character.
	var limited strings.Builder
	units := 0
	for _, r := range out {
		width := len(utf16.Encode([]rune{r}))
		if units+width > 15 {
			break
		}
		limited.WriteRune(r)
		units += width
	}
	out = strings.TrimSpace(limited.String())
	if out == "" {
		out = "Avalon"
	}
	return out
}

// Run performs registration, periodic renewal and local invitation display
// updates until the context is cancelled.
func (p *Publisher) Run(ctx context.Context) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		observed := p.observe()
		p.stateMu.Lock()
		generation := p.syncGeneration(observed)
		p.stateMu.Unlock()
		p.publishRoomIdentity(generation)
		if !p.isRegistered() || p.deadlineExpired() {
			p.markUnregistered()
			if err := p.register(ctx); err == nil {
				_ = p.reconcileWithdrawals(ctx)
			} else {
				p.failIfExpired()
			}
		}
		if p.isRegistered() {
			err := p.upsert(ctx, observed, generation)
			if errors.Is(err, errPublisherConflict) {
				// Another writer took a higher epoch: acquire a new epoch and
				// retry the same room generation.
				p.markUnregistered()
				if regErr := p.register(ctx); regErr != nil {
					p.failIfExpired()
				} else {
					_ = p.reconcileWithdrawals(ctx)
					if retryErr := p.upsert(ctx, observed, generation); retryErr != nil {
						p.failIfExpired()
					}
				}
			} else if err != nil {
				p.failIfExpired()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Publisher) isRegistered() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.registered
}

func (p *Publisher) deadlineExpired() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.registered && (p.deadline.IsZero() || !time.Now().Before(p.deadline))
}

func (p *Publisher) markUnregistered() {
	p.stateMu.Lock()
	p.registered = false
	p.epoch = 0
	p.deadline = time.Time{}
	p.stateMu.Unlock()
}

func (p *Publisher) publishRoomIdentity(generation string) {
	p.stateMu.Lock()
	destination := p.state.LobbyDestination
	p.stateMu.Unlock()
	invitation.Default().SetRoom(destination, generation)
}

func (p *Publisher) failIfExpired() {
	p.stateMu.Lock()
	deadline := p.deadline
	p.stateMu.Unlock()
	if deadline.IsZero() || !time.Now().Before(deadline) {
		p.setDestination("", "")
		invitation.Default().Withdraw()
	}
}

// Stop clears the local display state when the entry shuts down.
func (p *Publisher) Stop() {
	p.setDestination("", "")
	invitation.Default().Withdraw()
}

// WithdrawRoom is the explicit closure path for non-lobby room destinations.
// Public lobby destinations keep their durable reservation across restarts.
func (p *Publisher) WithdrawRoom(ctx context.Context, destination, generation string, revision int64) error {
	return p.withdrawDestination(ctx, destination, generation, revision)
}
