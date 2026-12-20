// Package waitingroom owns the designated waiting-room system actor.
//
// One actor is bound to each active default waiting-room generation. The role
// is selected explicitly from the designated lobby and room identity; an
// inherited lobby flag, slot zero, the absence of a creator or the first
// connection never selects it. The actor has no socket, account, UUID used for
// admission, reconnect token, engine team, simulation participant, capacity
// reservation or plugin player session, so occupancy, queries, readiness,
// team balance, votes, match records and empty-room cleanup only see humans.
package waitingroom

import (
	"strings"
	"sync"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
)

// Role values accepted by the Helper waiting-room host capability.
const (
	RoleWaitingRoomHost = "waiting_room_host"
	RoleOrdinary        = "ordinary"
)

// Capability is negotiated at the Helper handshake (Game-Session-Extensions-v1).
const Capability = "waiting_room_host_v1"

// DefaultLabelEN / DefaultLabelZH are the server-controlled localized labels.
const (
	DefaultLabelEN = "System host"
	DefaultLabelZH = "系统主机"
)

// Actor is the per-generation system host identity.
type Actor struct {
	Role        string
	RoomID      string
	Generation  string
	Label       string
	InternalRef string
	NativeRow   bool
}

type pendingAction struct {
	generation string
	cancel     func()
}

// Manager holds the active waiting-room actor and its pending actions.
type Manager struct {
	mu       sync.Mutex
	required bool
	actor    *Actor
	applied  bool
	pending  map[string]pendingAction
}

// NewManager creates an empty manager.
func NewManager() *Manager {
	return &Manager{pending: make(map[string]pendingAction)}
}

var (
	defaultMu      sync.RWMutex
	defaultManager *Manager
)

// SetDefault installs the process-wide waiting-room manager.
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

// SelectRole explicitly resolves the waiting-room role from the designated
// lobby and room identity. Hosted children set roomRole=ordinary so an
// inherited cascadeLobby flag cannot select this behavior.
func SelectRole(cfg bean.CoreConfig) string {
	switch strings.TrimSpace(cfg.RoomRole) {
	case RoleOrdinary:
		return RoleOrdinary
	case RoleWaitingRoomHost, "waiting_room":
		return RoleWaitingRoomHost
	}
	if cfg.CascadeHostedCreatorID != "" || cfg.CascadeHostedCompetition != nil {
		return RoleOrdinary
	}
	if (cfg.CascadeEnable && cfg.CascadeLobby) || cfg.StandaloneOnline() {
		return RoleWaitingRoomHost
	}
	return RoleOrdinary
}

// NewGeneration builds the opaque generation for one active room instance.
func NewGeneration(roomID string, createdAt time.Time) string {
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	return roomID + ":" + createdAt.UTC().Format(time.RFC3339Nano)
}

// Label returns the server-controlled localized actor label, sanitized for the
// native roster. Deployment configuration may override the default text.
func Label(cfg bean.CoreConfig) string {
	if label := SanitizeLabel(cfg.WaitingRoomHostLabel); label != "" {
		return label
	}
	if global.I18NBundle != nil {
		if label := SanitizeLabel(global.I18NBundle.GetInput("waiting.host.label")); label != "" && label != "waiting.host.label" {
			return label
		}
	}
	if strings.HasPrefix(strings.ToLower(global.ServerCountry), "zh") {
		return DefaultLabelZH
	}
	return DefaultLabelEN
}

// SanitizeLabel removes control characters and escapes native roster
// formatting markers so a server-controlled or configured label renders as
// literal text.
func SanitizeLabel(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range label {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r == '&':
			b.WriteString("&&")
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// NewActor constructs the explicit system actor for one generation.
func NewActor(role, roomID, generation, label string) Actor {
	label = SanitizeLabel(label)
	if label == "" {
		if strings.HasPrefix(strings.ToLower(global.ServerCountry), "zh") {
			label = DefaultLabelZH
		} else {
			label = DefaultLabelEN
		}
	}
	return Actor{
		Role:        role,
		RoomID:      roomID,
		Generation:  generation,
		Label:       label,
		InternalRef: "system-host:" + generation,
	}
}

// Configure explicitly binds the manager to the selected role and actor.
func (m *Manager) Configure(role string, actor Actor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.required = role == RoleWaitingRoomHost
	if !m.required {
		if m.actor != nil {
			m.cancelPendingLocked(m.actor.Generation)
		}
		m.actor = nil
		m.applied = false
		m.pending = make(map[string]pendingAction)
		return
	}
	if actor.Role == "" {
		actor.Role = RoleWaitingRoomHost
	}
	if m.actor != nil && m.actor.Generation != actor.Generation {
		m.cancelPendingLocked(m.actor.Generation)
	}
	m.actor = &actor
	m.applied = false
}

// Reassign retires the previous generation, cancels its pending actions and
// installs the new actor. Callers must apply the new presentation before
// advertising readiness.
func (m *Manager) Reassign(role string, actor Actor) {
	m.mu.Lock()
	if m.actor != nil {
		m.cancelPendingLocked(m.actor.Generation)
	}
	m.actor = nil
	m.applied = false
	m.mu.Unlock()
	m.Configure(role, actor)
}

// Retire clears the active actor and cancels pending actions against its
// generation. A new actor must be configured before advertising readiness.
func (m *Manager) Retire() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actor != nil {
		m.cancelPendingLocked(m.actor.Generation)
	}
	m.actor = nil
	m.applied = false
}

func (m *Manager) cancelPendingLocked(generation string) {
	for id, action := range m.pending {
		if action.generation == generation {
			delete(m.pending, id)
			if action.cancel != nil {
				action.cancel()
			}
		}
	}
}

// Required reports whether this process is a designated waiting room.
func (m *Manager) Required() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.required
}

// Active reports whether a waiting-room actor is currently bound.
func (m *Manager) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.actor != nil
}

// Current returns a copy of the active actor.
func (m *Manager) Current() (Actor, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actor == nil {
		return Actor{}, false
	}
	return *m.actor, true
}

// Generation returns the active generation, or empty when absent.
func (m *Manager) Generation() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actor == nil {
		return ""
	}
	return m.actor.Generation
}

// GenerationMatches reports whether the given generation is still active.
func (m *Manager) GenerationMatches(generation string) bool {
	if generation == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.actor != nil && m.actor.Generation == generation
}

// MarkApplied records that the Helper accepted the waiting-room presentation.
func (m *Manager) MarkApplied(generation string, nativeRow bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actor == nil || m.actor.Generation != generation {
		return false
	}
	m.actor.NativeRow = nativeRow
	m.applied = true
	return true
}

// HelperReported reports whether the Helper confirmed the waiting-room
// presentation for the active generation.
func (m *Manager) HelperReported() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.actor != nil && m.applied
}

// MarkUnavailable records that the Helper cannot present this waiting room.
func (m *Manager) MarkUnavailable(generation string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actor == nil || (generation != "" && m.actor.Generation != generation) {
		return
	}
	m.applied = false
}

// Ready reports whether the waiting room may advertise readiness. Non-waiting
// rooms are always ready from this package's point of view.
func (m *Manager) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.required || (m.actor != nil && m.applied)
}

// LabelReserved reports whether a human display name collides with the system
// host label and must be rejected to prevent impersonation in the roster.
func (m *Manager) LabelReserved(name string) bool {
	m.mu.Lock()
	actor := m.actor
	m.mu.Unlock()
	if actor == nil {
		return false
	}
	normalize := func(s string) string {
		return strings.ToLower(strings.TrimSpace(strings.ReplaceAll(s, "\u00a0", " ")))
	}
	if normalize(name) == "" {
		return false
	}
	return normalize(name) == normalize(actor.Label) ||
		normalize(name) == normalize(strings.ReplaceAll(actor.Label, "&&", "&"))
}

// RegisterPending associates an action with the active generation. If the
// generation is retired before CompletePending, cancel runs and the action
// must not be enforced.
func (m *Manager) RegisterPending(actionID string, cancel func()) (generation string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actor == nil {
		return "", false
	}
	if actionID != "" {
		m.pending[actionID] = pendingAction{generation: m.actor.Generation, cancel: cancel}
	}
	return m.actor.Generation, true
}

// CompletePending removes a pending action after enforcement.
func (m *Manager) CompletePending(actionID string) {
	m.mu.Lock()
	delete(m.pending, actionID)
	m.mu.Unlock()
}

// PendingCancelled reports whether the given pending action was cancelled.
func (m *Manager) PendingCancelled(actionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, exists := m.pending[actionID]
	return !exists && actionID != ""
}

// Package helpers bound to the process-wide manager.

func IsWaitingRoom() bool { return Default().Required() }

func Active() bool { return Default().Active() }

func Current() (Actor, bool) { return Default().Current() }

func LabelReserved(name string) bool { return Default().LabelReserved(name) }

func Required() bool { return Default().Required() }

func Ready() bool { return Default().Ready() }

// Reassign installs a new actor on the process-wide manager.
func Reassign(role string, actor Actor) { Default().Reassign(role, actor) }

// Retire clears the process-wide actor and cancels its pending actions.
func Retire() { Default().Retire() }

// Attributed prefixes server-generated text with the active system host label.
func Attributed(text string) string {
	actor, ok := Current()
	if !ok {
		return text
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return actor.Label
	}
	return actor.Label + ": " + text
}

func GenerationMatches(generation string) bool {
	return Default().GenerationMatches(generation)
}

func RegisterPending(actionID string, cancel func()) (string, bool) {
	return Default().RegisterPending(actionID, cancel)
}

func CompletePending(actionID string) { Default().CompletePending(actionID) }
