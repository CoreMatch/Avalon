// Package moderation owns lobby management operations for the designated
// waiting room. Every accepted operation is authorized by the real initiator,
// dispatched with one correlated action ID, enforced once by the owning shell,
// presented under the waiting-room system host label and recorded in a
// restricted audit trail.
//
// The system host is an executor identity only. It is never accepted as the
// source of permissions, and ordinary players cannot obtain management
// authority by joining first, holding operator flags or sharing its label.
package moderation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/util/timeutil"
	"github.com/CoreMatch/Avalon/internal/util/uid"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// Authority names the shell that authenticated the initiator.
type Authority string

const (
	AuthorityNative  Authority = "native"
	AuthorityCommand Authority = "command"
	AuthorityConsole Authority = "console"
	AuthorityPlugin  Authority = "plugin"
	AuthorityService Authority = "service"
	AuthorityRule    Authority = "rule"
)

// Sanction is one lobby management action or its reversal.
type Sanction string

const (
	SanctionKick       Sanction = "kick"
	SanctionBan        Sanction = "ban"
	SanctionUnban      Sanction = "unban"
	SanctionIPBan      Sanction = "ip_ban"
	SanctionIPUnban    Sanction = "ip_unban"
	SanctionMute       Sanction = "mute"
	SanctionUnmute     Sanction = "unmute"
	SanctionRestrict   Sanction = "restrict"
	SanctionUnrestrict Sanction = "unrestrict"
	SanctionClearBans  Sanction = "clear_bans"
	SanctionClearMutes Sanction = "clear_mutes"
	SanctionRoomMute   Sanction = "room_mute"
	SanctionRoomUnmute Sanction = "room_unmute"
)

// Scope distinguishes a local room sanction from one enforced at proxy ingress.
type Scope string

const (
	ScopeLocal     Scope = "local"
	ScopeProxyWide Scope = "proxy_wide"
)

// Outcomes recorded in the audit trail.
const (
	OutcomeApplied   = "applied"
	OutcomePartial   = "partial"
	OutcomeDenied    = "denied"
	OutcomeConflict  = "conflict"
	OutcomeStale     = "stale"
	OutcomeCancelled = "cancelled"
	OutcomeFailed    = "failed"
)

var (
	// ErrDenied means the real initiator was not authorized.
	ErrDenied = errors.New("moderation: denied")
	// ErrConflict means an action ID was replayed with different arguments.
	ErrConflict = errors.New("moderation: action id conflict")
	// ErrStale means the target, generation or stored sanction no longer matches.
	ErrStale = errors.New("moderation: stale target or generation")
	// ErrCancelled means the room generation was retired before enforcement.
	ErrCancelled = errors.New("moderation: action cancelled")
	// ErrFailed means enforcement did not complete.
	ErrFailed = errors.New("moderation: enforcement failed")
)

// Initiator is the authenticated real principal that requested the action.
type Initiator struct {
	ID            string
	Name          string
	Authority     Authority
	Authenticated bool
}

// Target identifies the current human target. Index is the zero-based engine
// slot; a synthetic presentation index never resolves to a player.
type Target struct {
	ID      string
	Name    string
	Index   *int
	IP      string
	Offline bool
}

// Request describes one moderation operation.
type Request struct {
	ActionID       string
	RoomID         string
	RoomGeneration string
	Initiator      Initiator
	Target         Target
	TargetPlayer   *player.Player
	Sanction       Sanction
	Scope          Scope
	Reason         string
	PublicReason   string
	Broadcast      *bool
	Duration       time.Duration
	Allowed        bool
	DeniedReason   string
	// Hook runs before enforcement; the target, session and generation are
	// rechecked after it returns.
	Hook func(context.Context) error
}

// Record is the restricted audit entry for one attempt.
type Record struct {
	ActionID          string    `json:"actionId"`
	Initiator         Initiator `json:"initiator"`
	Executor          string    `json:"executor"`
	ExecutorName      string    `json:"executorName"`
	ExecutorRole      string    `json:"executorRole"`
	Authority         Authority `json:"authority"`
	Sanction          Sanction  `json:"sanction"`
	Scope             Scope     `json:"scope"`
	RoomID            string    `json:"roomId"`
	RoomGeneration    string    `json:"roomGeneration"`
	Target            Target    `json:"target"`
	Reason            string    `json:"reason,omitempty"`
	PublicReason      string    `json:"publicReason,omitempty"`
	Duration          int64     `json:"durationMs,omitempty"`
	Result            string    `json:"result"`
	Error             string    `json:"error,omitempty"`
	PendingDisconnect bool      `json:"pendingDisconnect,omitempty"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

// Result is returned for every attempt, including denials and replays.
type Result struct {
	ActionID string
	Status   string
	Record   Record
	Err      error
}

type storedAction struct {
	digest string
	result Result
}

// Manager stores idempotent outcomes and the restricted audit trail.
type Manager struct {
	mu      sync.Mutex
	actions map[string]storedAction
	audit   []Record
	pending map[string]*Record
}

// NewManager creates an empty moderation manager.
func NewManager() *Manager {
	return &Manager{
		actions: make(map[string]storedAction),
		pending: make(map[string]*Record),
	}
}

var (
	defaultMu      sync.RWMutex
	defaultManager *Manager
)

// SetDefault installs the process-wide moderation manager.
func SetDefault(m *Manager) {
	defaultMu.Lock()
	defaultManager = m
	defaultMu.Unlock()
}

// Default returns the process-wide moderation manager.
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

// ProxyWideEnforcer applies a proxy-wide sanction at ingress. It is nil when
// this deployment does not own an ingress; proxy-wide operations are then
// refused rather than silently downgraded to local enforcement.
var (
	proxyMu           sync.RWMutex
	proxyWideEnforcer func(context.Context, Request, Target) error
)

// SetProxyWideEnforcer installs the ingress enforcer for proxy-wide sanctions.
func SetProxyWideEnforcer(fn func(context.Context, Request, Target) error) {
	proxyMu.Lock()
	proxyWideEnforcer = fn
	proxyMu.Unlock()
}

func currentProxyWideEnforcer() func(context.Context, Request, Target) error {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	return proxyWideEnforcer
}

// Reader is an authorized audit reader.
type Reader struct {
	role string
}

// NewReader returns an audit reader for an authorized operator role.
func NewReader(role string) (*Reader, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "console", "operator", "audit":
		return &Reader{role: role}, nil
	default:
		return nil, ErrDenied
	}
}

// Audit returns a copy of all audit entries, including denied attempts and
// partial failures. Only authorized readers may call it.
func (m *Manager) Audit(reader *Reader) ([]Record, error) {
	if reader == nil {
		return nil, ErrDenied
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Record, len(m.audit))
	copy(out, m.audit)
	return out, nil
}

// AuditFor returns the recorded attempts for one action ID.
func (m *Manager) AuditFor(reader *Reader, actionID string) ([]Record, error) {
	if reader == nil {
		return nil, ErrDenied
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Record
	for _, record := range m.audit {
		if record.ActionID == actionID {
			out = append(out, record)
		}
	}
	return out, nil
}

var actionCounter uint64

func newActionID() string {
	seq := atomic.AddUint64(&actionCounter, 1)
	return uid.New("mod", time.Now()) + fmt.Sprintf("%04d", seq%10000)
}

// Execute authorizes, dispatches, enforces, presents and audits one action.
func (m *Manager) Execute(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC()
	if strings.TrimSpace(req.ActionID) == "" {
		req.ActionID = newActionID()
	}
	if req.Scope == "" {
		req.Scope = ScopeLocal
	}
	if req.Sanction == SanctionMute && req.Duration <= 0 {
		req.Duration = 43200 * time.Second
	}
	if req.RoomID == "" {
		if r := room.Default(); r != nil {
			req.RoomID = r.RoomID
		}
	}
	// Bind the implicit active generation before authorization and digesting:
	// denied attempts must still be attributable to the generation, and the
	// same action ID must conflict across generation changes.
	actor, inWaiting := waitingroom.Current()
	if inWaiting && req.RoomGeneration == "" {
		req.RoomGeneration = actor.Generation
	}
	digest := requestDigest(req)

	m.reconcileLocked()

	m.mu.Lock()
	if prior, ok := m.actions[req.ActionID]; ok {
		m.mu.Unlock()
		if prior.digest != digest {
			record := m.baseRecord(req, now)
			record.Result = OutcomeConflict
			record.Error = ErrConflict.Error()
			m.appendAudit(record)
			return Result{ActionID: req.ActionID, Status: OutcomeConflict, Record: record, Err: ErrConflict}, ErrConflict
		}
		return prior.result, prior.result.Err
	}
	m.mu.Unlock()

	record := m.baseRecord(req, now)
	finish := func(outcome string, err error) (Result, error) {
		record.Result = outcome
		record.UpdatedAt = time.Now().UTC()
		if err != nil {
			record.Error = err.Error()
		}
		res := Result{ActionID: req.ActionID, Status: outcome, Record: record, Err: err}
		m.mu.Lock()
		m.actions[req.ActionID] = storedAction{digest: digest, result: res}
		m.audit = append(m.audit, record)
		if record.PendingDisconnect {
			copyRecord := record
			m.pending[req.ActionID] = &copyRecord
		}
		m.mu.Unlock()
		return res, err
	}

	// Authorize: the shell owning the action supplies the real initiator and
	// its authorization decision. The system actor is never a permission source.
	if err := authorize(req); err != nil {
		return finish(OutcomeDenied, err)
	}

	// Reject a request whose explicit generation no longer matches before any
	// side effect. The implicit generation was already captured above.
	if waitingroom.Required() && !inWaiting {
		return finish(OutcomeStale, ErrStale)
	}
	if inWaiting {
		if req.RoomGeneration != actor.Generation {
			return finish(OutcomeStale, ErrStale)
		}
		if req.Initiator.ID == actor.InternalRef || req.Initiator.Name == actor.Label {
			return finish(OutcomeDenied, ErrDenied)
		}
	}
	record.RoomGeneration = req.RoomGeneration

	// Resolve and bind the current target session. Whole-room and clear
	// actions have no single target.
	target := req.Target
	var targetPlayer *player.Player
	if requiresTarget(req.Sanction) {
		var err error
		target, targetPlayer, err = resolveTarget(req)
		if err != nil {
			return finish(OutcomeStale, err)
		}
		if targetPlayer != nil {
			target.ID = targetPlayer.ConnectHexID()
			target.Name = targetPlayer.Name()
			if target.IP == "" {
				target.IP = targetPlayer.SanctionIP()
			}
		}
		if err := validateTarget(req, target, targetPlayer); err != nil {
			return finish(OutcomeStale, err)
		}
	}
	record.Target = target

	var cancelFlag atomic.Bool
	generation := req.RoomGeneration
	if inWaiting {
		gen, ok := waitingroom.RegisterPending(req.ActionID, func() { cancelFlag.Store(true) })
		if !ok || gen != actor.Generation {
			return finish(OutcomeCancelled, ErrCancelled)
		}
		defer waitingroom.CompletePending(req.ActionID)
		generation = gen
	}

	if req.Hook != nil {
		if err := req.Hook(ctx); err != nil {
			return finish(OutcomeFailed, fmt.Errorf("%w: %v", ErrFailed, err))
		}
	}
	if cancelFlag.Load() || (inWaiting && !waitingroom.GenerationMatches(generation)) {
		return finish(OutcomeCancelled, ErrCancelled)
	}
	if err := recheckTarget(req, target, targetPlayer); err != nil {
		return finish(OutcomeStale, err)
	}

	// Enforce exactly once through the owning shell.
	outcome, enforceErr := m.enforce(ctx, req, target, targetPlayer, actor, inWaiting)
	record.PendingDisconnect = outcome.pendingDisconnect
	if enforceErr != nil {
		if outcome.partial {
			return finish(OutcomePartial, fmt.Errorf("%w: %v", ErrFailed, enforceErr))
		}
		return finish(OutcomeFailed, fmt.Errorf("%w: %v", ErrFailed, enforceErr))
	}
	if outcome.partial {
		return finish(OutcomePartial, fmt.Errorf("%w: %v", ErrFailed, outcome.err))
	}

	m.present(req, target, targetPlayer, actor, inWaiting)
	return finish(OutcomeApplied, nil)
}

type enforceOutcome struct {
	pendingDisconnect bool
	partial           bool
	err               error
}

func authorize(req Request) error {
	if !req.Allowed {
		if req.DeniedReason != "" {
			return fmt.Errorf("%w: %s", ErrDenied, req.DeniedReason)
		}
		return ErrDenied
	}
	if strings.TrimSpace(req.Initiator.ID) == "" || strings.TrimSpace(req.Initiator.Name) == "" {
		return fmt.Errorf("%w: missing initiator identity", ErrDenied)
	}
	if !req.Initiator.Authenticated {
		return fmt.Errorf("%w: initiator was not authenticated", ErrDenied)
	}
	switch req.Initiator.Authority {
	case AuthorityNative, AuthorityCommand, AuthorityConsole, AuthorityPlugin, AuthorityService, AuthorityRule:
	default:
		return fmt.Errorf("%w: unknown authority %q", ErrDenied, req.Initiator.Authority)
	}
	switch req.Sanction {
	case SanctionKick, SanctionBan, SanctionUnban, SanctionIPBan, SanctionIPUnban,
		SanctionMute, SanctionUnmute, SanctionRestrict, SanctionUnrestrict,
		SanctionClearBans, SanctionClearMutes, SanctionRoomMute, SanctionRoomUnmute:
	default:
		return fmt.Errorf("%w: unknown sanction %q", ErrDenied, req.Sanction)
	}
	switch req.Scope {
	case ScopeLocal:
	case ScopeProxyWide:
		if currentProxyWideEnforcer() == nil {
			return fmt.Errorf("%w: proxy-wide enforcement is unavailable", ErrDenied)
		}
	default:
		return fmt.Errorf("%w: unknown scope %q", ErrDenied, req.Scope)
	}
	return nil
}

func resolveTarget(req Request) (Target, *player.Player, error) {
	target := req.Target
	if req.TargetPlayer != nil {
		p := req.TargetPlayer
		if target.ID != "" && target.ID != p.ConnectHexID() {
			return target, nil, fmt.Errorf("%w: target identity changed", ErrStale)
		}
		if target.Index != nil && *target.Index != p.Index() {
			return target, nil, fmt.Errorf("%w: target index is stale", ErrStale)
		}
		if target.ID == "" {
			target.ID = p.ConnectHexID()
		}
		if target.Name == "" {
			target.Name = p.Name()
		}
		if target.IP == "" {
			target.IP = p.SanctionIP()
		}
		return target, p, nil
	}
	r := room.Default()
	if r == nil {
		return target, nil, fmt.Errorf("%w: room is unavailable", ErrStale)
	}
	if target.Index != nil {
		// Resolve only through current server-side identities. A synthetic
		// presentation index is not backed by an engine player and fails here.
		p := r.PlayerManage.GetPlayer(*target.Index)
		if p == nil {
			return target, nil, fmt.Errorf("%w: no human at index %d", ErrStale, *target.Index)
		}
		if target.ID != "" && target.ID != p.ConnectHexID() {
			return target, nil, fmt.Errorf("%w: target index is stale", ErrStale)
		}
		target.ID, target.Name = p.ConnectHexID(), p.Name()
		if target.IP == "" {
			target.IP = p.SanctionIP()
		}
		return target, p, nil
	}
	if target.ID != "" {
		if p, ok := r.PlayerManage.PlayerAll.Find(func(candidate *player.Player) bool {
			return candidate.ConnectHexID() == target.ID
		}); ok {
			target.Name = p.Name()
			if target.IP == "" {
				target.IP = p.SanctionIP()
			}
			return target, p, nil
		}
		target.Offline = true
		return target, nil, nil
	}
	return target, nil, fmt.Errorf("%w: target is required", ErrStale)
}

func requiresTarget(sanction Sanction) bool {
	switch sanction {
	case SanctionClearBans, SanctionClearMutes, SanctionRoomMute, SanctionRoomUnmute:
		return false
	default:
		return true
	}
}

func validateTarget(req Request, target Target, p *player.Player) error {
	if req.Scope == ScopeProxyWide && currentProxyWideEnforcer() == nil {
		return fmt.Errorf("%w: proxy-wide enforcement is unavailable", ErrDenied)
	}
	switch req.Sanction {
	case SanctionClearBans, SanctionClearMutes, SanctionRoomMute, SanctionRoomUnmute:
		return nil
	}
	switch req.Sanction {
	case SanctionIPBan:
		if strings.TrimSpace(target.IP) == "" {
			return fmt.Errorf("%w: a trusted client address is required for an IP sanction", ErrStale)
		}
	case SanctionIPUnban:
		if strings.TrimSpace(target.IP) == "" {
			return fmt.Errorf("%w: a trusted client address is required for an IP reversal", ErrStale)
		}
		if global.Core == nil || global.Core.Admin == nil || !global.Core.Admin.IsIPBanned(target.IP) {
			return fmt.Errorf("%w: no stored IP sanction matches", ErrStale)
		}
	case SanctionBan, SanctionMute, SanctionRestrict:
		if p == nil && target.ID == "" {
			return fmt.Errorf("%w: online target is required", ErrStale)
		}
		if p == nil {
			return fmt.Errorf("%w: target is no longer connected", ErrStale)
		}
	case SanctionUnban:
		if global.Core == nil || global.Core.Admin == nil || !global.Core.Admin.IsUUIDBanned(target.ID) {
			return fmt.Errorf("%w: no stored ban matches the target", ErrStale)
		}
	case SanctionKick, SanctionUnmute, SanctionUnrestrict:
		if p == nil {
			return fmt.Errorf("%w: target is no longer connected", ErrStale)
		}
	}
	return nil
}

func recheckTarget(req Request, target Target, p *player.Player) error {
	if p != nil {
		if req.TargetPlayer != nil && p != req.TargetPlayer {
			return fmt.Errorf("%w: target session changed", ErrStale)
		}
		if target.ID != "" && p.ConnectHexID() != target.ID {
			return fmt.Errorf("%w: target identity changed", ErrStale)
		}
		if req.Target.Index != nil && p.Index() != *req.Target.Index {
			return fmt.Errorf("%w: target index is stale", ErrStale)
		}
		if r := room.Default(); r != nil {
			if _, ok := r.PlayerManage.PlayerGroup.Find(func(candidate *player.Player) bool {
				return candidate == p
			}); !ok {
				return fmt.Errorf("%w: target left the room", ErrStale)
			}
		}
	}
	return nil
}

func (m *Manager) enforce(ctx context.Context, req Request, target Target, p *player.Player, actor waitingroom.Actor, inWaiting bool) (enforceOutcome, error) {
	if req.Scope == ScopeProxyWide {
		if err := currentProxyWideEnforcer()(ctx, req, target); err != nil {
			return enforceOutcome{}, err
		}
	}
	label := systemLabel(req, actor, inWaiting)
	reason := escapeText(req.Reason)
	disconnectReason := escapeText(label) + ": " + firstNonEmpty(reason, defaultReason(req.Sanction))
	durationSec := int(req.Duration.Seconds())
	if durationSec < 0 {
		durationSec = 0
	}
	administration := func() *global.Administration {
		if global.Core == nil {
			return nil
		}
		return global.Core.Admin
	}

	switch req.Sanction {
	case SanctionKick:
		if err := p.KickWithError(disconnectReason, durationSec); err != nil {
			return enforceOutcome{}, err
		}
	case SanctionBan:
		store := administration()
		if store == nil {
			return enforceOutcome{}, errors.New("administration store is unavailable")
		}
		if target.ID == "" {
			return enforceOutcome{}, errors.New("target identity is unavailable")
		}
		// Persist the ban before disconnecting.
		store.BanUUID(target.ID)
		if ip := strings.TrimSpace(target.IP); ip != "" {
			store.BanIP(ip)
		}
		if err := p.KickWithError(disconnectReason, 0); err != nil {
			return enforceOutcome{pendingDisconnect: true, partial: true, err: err}, err
		}
	case SanctionIPBan:
		store := administration()
		if store == nil {
			return enforceOutcome{}, errors.New("administration store is unavailable")
		}
		store.BanIP(target.IP)
		if p != nil {
			if err := p.KickWithError(disconnectReason, 0); err != nil {
				return enforceOutcome{pendingDisconnect: true, partial: true, err: err}, err
			}
		}
	case SanctionUnban:
		store := administration()
		if store == nil {
			return enforceOutcome{}, errors.New("administration store is unavailable")
		}
		store.UnBanUUID(target.ID)
		if ip := strings.TrimSpace(target.IP); ip != "" {
			store.UnBanIP(ip)
		}
	case SanctionIPUnban:
		store := administration()
		if store == nil {
			return enforceOutcome{}, errors.New("administration store is unavailable")
		}
		store.UnBanIP(target.IP)
	case SanctionMute:
		p.MuteTime = timeutil.GetTimeFutureMillis(req.Duration.Milliseconds())
		_ = p.SendSystemMessage(disconnectReason)
	case SanctionUnmute:
		p.MuteTime = 0
		_ = p.SendSystemMessage(disconnectReason)
	case SanctionRestrict:
		p.NoSay = true
		_ = p.SendSystemMessage(disconnectReason)
	case SanctionUnrestrict:
		p.NoSay = false
		_ = p.SendSystemMessage(disconnectReason)
	case SanctionClearBans:
		store := administration()
		if store == nil {
			return enforceOutcome{}, errors.New("administration store is unavailable")
		}
		store.ClearBanAll()
	case SanctionClearMutes:
		r := room.Default()
		if r == nil {
			return enforceOutcome{}, errors.New("room is unavailable")
		}
		r.PlayerManage.PlayerGroup.EachAll(func(member *player.Player) { member.MuteTime = 0 })
	case SanctionRoomMute:
		r := room.Default()
		if r == nil {
			return enforceOutcome{}, errors.New("room is unavailable")
		}
		r.MuteAll = true
	case SanctionRoomUnmute:
		r := room.Default()
		if r == nil {
			return enforceOutcome{}, errors.New("room is unavailable")
		}
		r.MuteAll = false
	default:
		return enforceOutcome{}, fmt.Errorf("unsupported sanction %q", req.Sanction)
	}
	return enforceOutcome{}, nil
}

func (m *Manager) present(req Request, target Target, p *player.Player, actor waitingroom.Actor, inWaiting bool) {
	label := systemLabel(req, actor, inWaiting)
	publicReason := escapeText(req.PublicReason)
	notice := publicNotice(label, req.Sanction, target, publicReason)
	if notice == "" {
		return
	}
	broadcast := req.Broadcast == nil || *req.Broadcast
	if !broadcast {
		if p != nil {
			_ = p.SendSystemMessage(notice)
		}
		return
	}
	if r := room.Default(); r != nil {
		r.Call.SendSystemMessage(notice)
		return
	}
	if p != nil {
		_ = p.SendSystemMessage(notice)
	}
}

func (m *Manager) baseRecord(req Request, now time.Time) Record {
	record := Record{
		ActionID:       req.ActionID,
		Initiator:      req.Initiator,
		Authority:      req.Initiator.Authority,
		Sanction:       req.Sanction,
		Scope:          req.Scope,
		RoomID:         req.RoomID,
		RoomGeneration: req.RoomGeneration,
		Target:         req.Target,
		Reason:         req.Reason,
		PublicReason:   req.PublicReason,
		Duration:       req.Duration.Milliseconds(),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if actor, ok := waitingroom.Current(); ok {
		record.Executor = actor.InternalRef
		record.ExecutorName = actor.Label
		record.ExecutorRole = actor.Role
	} else {
		record.Executor = req.Initiator.ID
		record.ExecutorName = req.Initiator.Name
		record.ExecutorRole = string(req.Initiator.Authority)
	}
	return record
}

func (m *Manager) appendAudit(record Record) {
	m.mu.Lock()
	m.audit = append(m.audit, record)
	m.mu.Unlock()
}

// reconcileLocked retries pending disconnects for persisted sanctions. A
// failed disconnect never rolls back the ban; the audit record keeps the
// partial state until a retry confirms the disconnect.
func (m *Manager) reconcileLocked() {
	m.mu.Lock()
	pending := make([]*Record, 0, len(m.pending))
	for id, record := range m.pending {
		pending = append(pending, record)
		_ = id
	}
	m.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	r := room.Default()
	if r == nil {
		return
	}
	for _, record := range pending {
		p, ok := r.PlayerManage.PlayerAll.Find(func(candidate *player.Player) bool {
			return candidate.ConnectHexID() == record.Target.ID
		})
		if !ok {
			continue
		}
		label := record.ExecutorName
		if label == "" {
			label = "System host"
		}
		reason := label + ": " + firstNonEmpty(escapeText(record.Reason), defaultReason(record.Sanction))
		if err := p.KickWithError(reason, 0); err != nil {
			continue
		}
		m.mu.Lock()
		record.PendingDisconnect = false
		record.UpdatedAt = time.Now().UTC()
		record.Result = OutcomeApplied
		record.Error = ""
		if stored, ok := m.actions[record.ActionID]; ok {
			stored.result.Status = OutcomeApplied
			stored.result.Err = nil
			stored.result.Record = *record
			m.actions[record.ActionID] = stored
		}
		delete(m.pending, record.ActionID)
		m.audit = append(m.audit, *record)
		m.mu.Unlock()
	}
}

// Reconcile retries pending disconnects for persisted sanctions.
func Reconcile() { Default().reconcileLocked() }

func systemLabel(req Request, actor waitingroom.Actor, inWaiting bool) string {
	if inWaiting && strings.TrimSpace(actor.Label) != "" {
		return strings.ReplaceAll(actor.Label, "&&", "&")
	}
	return req.Initiator.Name
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func defaultReason(sanction Sanction) string {
	switch sanction {
	case SanctionKick:
		return "removed from the waiting room"
	case SanctionBan:
		return "banned from the waiting room"
	case SanctionUnban:
		return "ban reversed"
	case SanctionIPBan:
		return "address banned from the waiting room"
	case SanctionIPUnban:
		return "address ban reversed"
	case SanctionMute:
		return "muted"
	case SanctionUnmute:
		return "unmuted"
	case SanctionRestrict:
		return "restricted"
	case SanctionUnrestrict:
		return "restriction lifted"
	case SanctionClearBans:
		return "cleared all bans"
	case SanctionClearMutes:
		return "cleared all mutes"
	case SanctionRoomMute:
		return "muted the room"
	case SanctionRoomUnmute:
		return "restored room chat"
	default:
		return "lobby action"
	}
}

func publicNotice(label string, sanction Sanction, target Target, publicReason string) string {
	name := escapeText(target.Name)
	if name == "" {
		name = "a player"
	}
	action := defaultReason(sanction)
	switch sanction {
	case SanctionKick:
		action = "removed " + name
	case SanctionBan:
		action = "banned " + name
	case SanctionUnban:
		action = "reversed the ban for " + name
	case SanctionIPBan:
		action = "banned an address"
	case SanctionIPUnban:
		action = "reversed an address ban"
	case SanctionMute:
		action = "muted " + name
	case SanctionUnmute:
		action = "unmuted " + name
	case SanctionRestrict:
		action = "restricted " + name
	case SanctionUnrestrict:
		action = "lifted the restriction for " + name
	case SanctionClearBans:
		action = "cleared all bans"
	case SanctionClearMutes:
		action = "cleared all mutes"
	case SanctionRoomMute:
		action = "muted the room"
	case SanctionRoomUnmute:
		action = "restored room chat"
	}
	if publicReason != "" {
		return escapeText(label + ": " + action + " (" + publicReason + ")")
	}
	return escapeText(label + ": " + action)
}

// escapeText keeps server-generated text single-line and prevents native
// formatting/color markers in user-supplied fragments.
func escapeText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range text {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte(' ')
		case r == '&':
			b.WriteString("&&")
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len([]rune(out)) > 200 {
		out = string([]rune(out)[:200])
	}
	return out
}

func requestDigest(req Request) string {
	var b strings.Builder
	fields := []string{
		req.RoomID, req.RoomGeneration,
		req.Initiator.ID, req.Initiator.Name, string(req.Initiator.Authority),
		string(req.Sanction), string(req.Scope),
		req.Target.ID, req.Target.Name, req.Target.IP,
		req.Reason, req.PublicReason,
	}
	for _, field := range fields {
		b.WriteString(field)
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%d\n", req.Duration.Milliseconds())
	if req.Target.Index != nil {
		fmt.Fprintf(&b, "%d\n", *req.Target.Index)
	} else {
		b.WriteString("-\n")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
