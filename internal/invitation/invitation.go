// Package invitation owns the local invitation-display state extension
// (Game-Session-Extensions-v1, capability session_invitation_state_v1).
//
// Avalon supplies the current room identity and system-host presentation. In
// standalone mode it also attaches the issuer assignment obtained from Gyllir.
// Negotiated clients receive a strict JSON state object on the current socket;
// stock clients receive one private system message per genuine assignment.
package invitation

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
)

// Capability is negotiated in the native preregistration query.
const Capability = "session_invitation_state_v1"

// PacketType is the collision-checked extension packet type reserved for
// session_invitation_state_v1. Game-Session-Extensions-v1 originally listed
// 179; the follow-up allocation fixes 3998, which is free in build 176 and
// below STATUS_RESULT (3999).
const PacketType = 3998

const (
	Version    = 1
	MaxMessage = 1024
	MaxLeaseMS = 600000
	MinNonce   = 22
	MaxNonce   = 128
)

var (
	codePattern        = regexp.MustCompile(`^[A-Z][0-9]{4}$`)
	destinationPattern = regexp.MustCompile(`^[A-Z2-7]{26}$`)
)

// ErrInvalidState reports a malformed or impossible state update.
var ErrInvalidState = errors.New("invitation: invalid state")

// SystemHost describes the waiting-room system host presentation. Label is
// required when WaitingRoom is true and NativeRow is false.
type SystemHost struct {
	WaitingRoom bool
	NativeRow   bool
	Label       string
}

// Assignment is the current issuer case for this exact room generation.
type Assignment struct {
	Destination string
	Generation  string
	Code        string
	Revision    int64
	Expires     time.Time
}

type wireSystemHost struct {
	WaitingRoom bool   `json:"waiting_room"`
	NativeRow   bool   `json:"native_row"`
	Label       string `json:"label,omitempty"`
}

type wireState struct {
	V           int             `json:"v"`
	Nonce       string          `json:"nonce"`
	Destination string          `json:"destination"`
	Generation  string          `json:"generation"`
	Revision    int64           `json:"revision"`
	State       string          `json:"state"`
	Code        string          `json:"code,omitempty"`
	LeaseMS     int64           `json:"lease_ms,omitempty"`
	SystemHost  *wireSystemHost `json:"system_host,omitempty"`
}

type snapshot struct {
	destination string
	generation  string
	active      bool
	code        string
	revision    int64
	expires     time.Time
	host        *SystemHost
}

type subscription struct {
	mu           sync.Mutex
	id           uint64
	nonce        string
	sendState    func([]byte) error
	sendStock    func(string) error
	revision     int64
	lastStockKey string
	closed       atomic.Bool
}

// Manager owns the current display state and admitted subscribers.
type Manager struct {
	mu          sync.Mutex
	destination string
	generation  string
	current     Assignment
	active      bool
	host        *SystemHost
	nextID      uint64
	subs        map[uint64]*subscription
}

// NewManager creates an empty invitation manager.
func NewManager() *Manager {
	return &Manager{subs: make(map[uint64]*subscription)}
}

var (
	defaultMu      sync.RWMutex
	defaultManager *Manager
)

// SetDefault installs the process-wide invitation manager.
func SetDefault(m *Manager) {
	defaultMu.Lock()
	defaultManager = m
	defaultMu.Unlock()
}

// Default returns the process-wide manager, creating one lazily.
func Default() *Manager {
	defaultMu.RLock()
	m := defaultManager
	defaultMu.RUnlock()
	if m != nil {
		return m
	}
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultManager == nil {
		defaultManager = NewManager()
	}
	return defaultManager
}

// NewNonce returns a fresh printable correlation value for one live socket.
func NewNonce() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// SetRoom records the opaque destination identity and exact generation
// established at admission. It clears any active assignment and presentation
// metadata from another room before broadcasting the new cleared state.
func (m *Manager) SetRoom(destination, generation string) bool {
	if !destinationPattern.MatchString(destination) || generation == "" || len(generation) > 128 ||
		!printableASCII(generation) {
		return false
	}
	m.mu.Lock()
	changed := m.destination != destination || m.generation != generation
	if !changed {
		m.mu.Unlock()
		return true
	}
	previousGeneration := m.generation
	m.destination, m.generation = destination, generation
	m.active = false
	m.current = Assignment{}
	if previousGeneration != "" && previousGeneration != generation {
		m.host = nil
	}
	state := m.snapshotLocked()
	m.mu.Unlock()
	m.broadcast(state)
	return true
}

// Identity returns the current destination and generation.
func (m *Manager) Identity() (string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.destination, m.generation
}

// SetAssignment updates the active code assignment for the current room.
func (m *Manager) SetAssignment(a Assignment) error {
	if !destinationPattern.MatchString(a.Destination) || a.Generation == "" || len(a.Generation) > 128 ||
		!codePattern.MatchString(a.Code) || a.Revision < 1 || a.Expires.IsZero() {
		return ErrInvalidState
	}
	m.mu.Lock()
	if m.destination == "" || m.generation == "" {
		m.mu.Unlock()
		return ErrInvalidState
	}
	if a.Destination != m.destination || a.Generation != m.generation {
		m.mu.Unlock()
		return ErrInvalidState
	}
	if !a.Expires.After(time.Now()) {
		m.mu.Unlock()
		return ErrInvalidState
	}
	if m.active {
		if a.Revision < m.current.Revision {
			m.mu.Unlock()
			return ErrInvalidState
		}
		if a.Revision == m.current.Revision && a.Code != m.current.Code {
			m.mu.Unlock()
			return ErrInvalidState
		}
	}
	m.current = a
	m.active = true
	state := m.snapshotLocked()
	m.mu.Unlock()
	m.broadcast(state)
	return nil
}

// Withdraw clears the active assignment immediately for every subscriber.
func (m *Manager) Withdraw() {
	m.mu.Lock()
	if !m.active && m.current.Code == "" {
		m.mu.Unlock()
		return
	}
	m.active = false
	m.current = Assignment{}
	state := m.snapshotLocked()
	m.mu.Unlock()
	m.broadcast(state)
}

// SetSystemHost updates the waiting-room presentation metadata.
func (m *Manager) SetSystemHost(host *SystemHost) {
	m.mu.Lock()
	if host == nil {
		m.host = nil
	} else {
		copyHost := *host
		if copyHost.WaitingRoom && !copyHost.NativeRow {
			copyHost.Label = limitUTF16(copyHost.Label, 64)
		} else {
			copyHost.Label = ""
		}
		m.host = &copyHost
	}
	active := m.active
	state := m.snapshotLocked()
	m.mu.Unlock()
	if active {
		m.broadcast(state)
	}
}

func (m *Manager) snapshotLocked() snapshot {
	s := snapshot{
		destination: m.destination,
		generation:  m.generation,
		active:      m.active,
		code:        m.current.Code,
		revision:    m.current.Revision,
		expires:     m.current.Expires,
	}
	if m.host != nil {
		copyHost := *m.host
		s.host = &copyHost
	}
	return s
}

// Subscribe registers an admitted connection. sendState is nil for stock
// clients; sendStock must be non-nil so every admitted client receives the
// active code privately once per assignment.
func (m *Manager) Subscribe(nonce string, sendState func([]byte) error, sendStock func(string) error) func() {
	if sendStock == nil {
		return func() {}
	}
	if sendState != nil {
		if len(nonce) < MinNonce || len(nonce) > MaxNonce || !printableASCII(nonce) {
			sendState = nil
		}
	}
	m.mu.Lock()
	m.nextID++
	id := m.nextID
	sub := &subscription{id: id, nonce: nonce, sendState: sendState, sendStock: sendStock}
	m.subs[id] = sub
	state := m.snapshotLocked()
	m.mu.Unlock()

	sub.deliver(state)
	return func() {
		sub.closed.Store(true)
		m.mu.Lock()
		delete(m.subs, id)
		m.mu.Unlock()
	}
}

func (m *Manager) broadcast(state snapshot) {
	m.mu.Lock()
	subs := make([]*subscription, 0, len(m.subs))
	for _, sub := range m.subs {
		subs = append(subs, sub)
	}
	m.mu.Unlock()
	for _, sub := range subs {
		sub.deliver(state)
	}
}

func (s *subscription) deliver(state snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return
	}
	now := time.Now()
	if !state.active || !state.expires.After(now) {
		s.lastStockKey = ""
		if s.sendState != nil {
			s.revision++
			if body, err := encodeCleared(s.nonce, state.destination, state.generation, s.revision); err == nil {
				_ = s.sendState(body)
			}
		}
		return
	}
	lease := state.expires.Sub(now)
	if lease > MaxLeaseMS*time.Millisecond {
		lease = MaxLeaseMS * time.Millisecond
	}
	leaseMS := lease.Milliseconds()
	if leaseMS < 1 {
		s.lastStockKey = ""
		return
	}
	key := state.destination + "|" + state.generation + "|" + state.code
	if key != s.lastStockKey {
		if err := s.sendStock(state.code); err == nil {
			s.lastStockKey = key
		} else {
			s.closed.Store(true)
		}
	}
	if s.sendState != nil {
		s.revision++
		body, err := encodeActive(s.nonce, state, s.revision, leaseMS)
		if err == nil {
			if err = s.sendState(body); err != nil {
				s.closed.Store(true)
			}
		} else {
			// Unsafe state must never be displayed: fall back to a clear.
			if cleared, clearErr := encodeCleared(s.nonce, state.destination, state.generation, s.revision); clearErr == nil {
				_ = s.sendState(cleared)
			}
		}
	}
}

func encodeActive(nonce string, state snapshot, revision, leaseMS int64) ([]byte, error) {
	if !codePattern.MatchString(state.code) || leaseMS < 1 || leaseMS > MaxLeaseMS {
		return nil, ErrInvalidState
	}
	msg := wireState{
		V:           Version,
		Nonce:       nonce,
		Destination: state.destination,
		Generation:  state.generation,
		Revision:    revision,
		State:       "active",
		Code:        state.code,
		LeaseMS:     leaseMS,
	}
	if state.host != nil {
		h := &wireSystemHost{WaitingRoom: state.host.WaitingRoom, NativeRow: state.host.NativeRow}
		if h.WaitingRoom && !h.NativeRow {
			h.Label = state.host.Label
			if h.Label == "" {
				return nil, ErrInvalidState
			}
		}
		msg.SystemHost = h
	}
	return marshalBounded(msg)
}

func encodeCleared(nonce, destination, generation string, revision int64) ([]byte, error) {
	if !destinationPattern.MatchString(destination) || generation == "" {
		return nil, ErrInvalidState
	}
	return marshalBounded(wireState{
		V:           Version,
		Nonce:       nonce,
		Destination: destination,
		Generation:  generation,
		Revision:    revision,
		State:       "cleared",
	})
}

func marshalBounded(msg wireState) ([]byte, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if len(body) < 1 || len(body) > MaxMessage {
		return nil, ErrInvalidState
	}
	return body, nil
}

func printableASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func limitUTF16(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || value == "" {
		return ""
	}
	units := utf16.Encode([]rune(value))
	if len(units) > limit {
		value = string(utf16.Decode(units[:limit]))
	}
	return value
}
