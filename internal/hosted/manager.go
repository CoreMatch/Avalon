// Package hosted owns reservations for Avalon instances started on demand.
package hosted

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

var (
	ErrFull     = errors.New("no hosted room capacity")
	ErrConflict = errors.New("hosted room reservation conflicts with an existing request")
	ErrNotFound = errors.New("hosted room reservation not found")
	ErrInvalid  = errors.New("a valid creator and request ID are required")
)

type ReadyRoom struct {
	BackendID   string    `json:"backendId"`
	RoomCode    string    `json:"roomCode"`
	GameAddress string    `json:"gameAddress"`
	ControlURL  string    `json:"controlUrl"`
	CreatedAt   time.Time `json:"createdAt"`
}

// Reservation GET 回显 (契约 HostedReservation).
//
// Competition reservations carry their fixture state. Player reservations
// carry the manager's listing visibility.
type Reservation struct {
	ID               string     `json:"id"`
	State            string     `json:"state"`
	Room             *ReadyRoom `json:"room,omitempty"`
	Listed           *bool      `json:"listed,omitempty"`
	NativeServerUUID string     `json:"nativeServerUUID,omitempty"`

	CreatorID    string           `json:"creatorId,omitempty"`
	HostKind     string           `json:"hostKind,omitempty"`
	Generation   string           `json:"generation,omitempty"`
	Revision     *int             `json:"revision,omitempty"`
	GrantVersion *int             `json:"grantVersion,omitempty"`
	ExpiresAt    *time.Time       `json:"expiresAt,omitempty"`
	Competition  *CompetitionEcho `json:"competition,omitempty"`
}

// LaunchSpec 拉起一个托管子进程所需的全部输入.
//
// Competition 非 nil 时是竞赛房: 子进程据此把冻结快照写进 Config.json,
// 并把 OutboxDir 作为持久 deliver 档 WAL 目录注入子进程 (契约要求竞赛队列
// 位于比托管房更长寿的 Avalon 侧, 不能随临时房间目录一起被回收).
type LaunchSpec struct {
	ID               string
	CreatorID        string
	HostKind         string
	Generation       string
	NativeServerUUID string
	Competition      *bean.HostedCompetition
	OutboxDir        string
}

type Launch func(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error

type entry struct {
	view      Reservation
	creator   string
	request   string
	routePeer string
	ctx       context.Context
	cancel    context.CancelFunc
	expiry    *time.Timer

	// 竞赛托管房状态 (hostKind=service); 玩家房全部保持零值
	hostKind    string
	generation  string
	revision    int
	grant       int
	competition *bean.HostedCompetition
	joined      map[string]bool
	expires     time.Time
	matchID     string
	started     bool

	// opMu 串行化同一房的操作与回执; 绝不与 m.mu 交叉持有 (流水线一律
	// 先 opMu 后 m.mu)
	opMu     sync.Mutex
	receipts map[string]*Receipt
	digests  map[string]string
}

type Manager struct {
	ctx       context.Context
	cancel    context.CancelFunc
	limit     int
	active    int
	launch    Launch
	mu        sync.Mutex
	entries   map[string]*entry
	byRequest map[string]*entry
	running   sync.WaitGroup

	// 可测性/接线: 时钟、租约时长与操作流水线接缝 (未接线时竞赛操作
	// 一律 fail-closed, 不放行引擎)
	hooks        OperationHooks
	now          func() time.Time
	leaseSeconds int
	outboxBase   string
	ledger       *FileLedger
	// reclaim 子进程退出后回收其持久 outbox 目录 (由启动链接到父 hub 的重放),
	// 返回搬进长寿队列的记录数
	reclaim func(dir string) int
}

// SetLedger 接上权威回执账本: 写入先于应答, 条目被回收后仍可回读 matchId.
func (m *Manager) SetLedger(ledger *FileLedger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ledger = ledger
	if ledger != nil {
		m.hooks.Ledger = ledger.Write
	}
}

// SetOperationHooks 接线操作流水线 (启动链调用一次即可; 传零值关闭竞赛操作).
func (m *Manager) SetOperationHooks(hooks OperationHooks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hooks = hooks
}

// SetLeaseSeconds 覆盖竞赛房在位租约默认时长 (<=0 回落契约缺省 900s).
func (m *Manager) SetLeaseSeconds(seconds int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if seconds < minLeaseSeconds {
		seconds = DefaultLeaseSeconds
	}
	m.leaseSeconds = seconds
}

// SetOutboxRoot 指定竞赛子进程持久 plugin outbox 目录的父目录
// (缺省托管房根目录下, 与临时房间目录同级, 不随房间回收删除).
func (m *Manager) SetOutboxRoot(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outboxBase = path
}

// SetClock 注入时钟 (租约与回执时刻的可测性).
func (m *Manager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now != nil {
		m.now = now
	}
}

func NewManager(limit int, launch Launch) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		ctx: ctx, cancel: cancel, limit: limit, launch: launch,
		entries: make(map[string]*entry), byRequest: make(map[string]*entry),
		now: time.Now, leaseSeconds: DefaultLeaseSeconds,
	}
}

func (m *Manager) Available() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return 0
	}
	return m.limit - m.active
}

// Reserve 预留一个托管房 (v1.11: hostKind + 冻结竞赛快照).
//
// hostKind 缺省 player, 与 v1.10 完全同路径; service 房必须先通过竞赛块
// 校验 (400), 校验不通过不占容量、不启动子进程.
func (m *Manager) Reserve(req ReserveRequest) (Reservation, error) {
	hostKind, err := normalizeHostKind(req.HostKind)
	if err != nil {
		return Reservation{}, err
	}
	competition := req.Competition
	if hostKind == HostKindPlayer && competition != nil {
		return Reservation{}, apiErr(CodeInvalidOperation, "a competition block is only valid with hostKind service")
	}
	if err := validateCompetition(hostKind, competition); err != nil {
		return Reservation{}, err
	}
	if !validID(req.CreatorID) || !validID(req.RequestID) {
		return Reservation{}, ErrInvalid
	}
	if req.NativeServerUUID != "" && (hostKind != HostKindPlayer || !nativeServerUUID.MatchString(req.NativeServerUUID)) {
		return Reservation{}, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior := m.byRequest[req.RequestID]; prior != nil {
		if prior.creator != req.CreatorID || prior.view.NativeServerUUID != req.NativeServerUUID || prior.routePeer != req.RoutePeer ||
			(prior.view.Listed != nil) != (hostKind == HostKindPlayer && req.ManagedVisibility) {
			return Reservation{}, ErrConflict
		}
		return prior.view, nil
	}
	for _, item := range m.entries {
		if item.creator == req.CreatorID && item.view.State != "closed" && item.view.State != "failed" {
			return Reservation{}, ErrConflict
		}
	}
	if m.active >= m.limit || m.ctx.Err() != nil {
		return Reservation{}, ErrFull
	}

	lease := m.leaseSeconds
	if lease < minLeaseSeconds {
		lease = DefaultLeaseSeconds
	}
	ctx, cancel := context.WithCancel(m.ctx)
	item := &entry{view: Reservation{ID: rand.Text(), State: "starting", NativeServerUUID: req.NativeServerUUID}, creator: req.CreatorID,
		request: req.RequestID, routePeer: req.RoutePeer, ctx: ctx, cancel: cancel}
	seconds := lease
	if hostKind == HostKindPlayer && req.ManagedVisibility {
		item.view.Listed = new(bool)
	}
	if hostKind == HostKindService {
		item.hostKind = hostKind
		item.generation = newGeneration()
		item.revision = initialRevision
		item.grant = initialGrantVersion
		item.joined = make(map[string]bool, len(competition.Participants))
		snapshot := *competition
		snapshot.Generation = item.generation
		if snapshot.MaxPlayers <= 0 {
			snapshot.MaxPlayers = len(competition.Participants)
		}
		if len(competition.Participants) > snapshot.MaxPlayers {
			snapshot.MaxPlayers = len(competition.Participants)
		}
		item.competition = &snapshot
		item.expires = leaseDeadline(m.now(), seconds)
		seconds = int(time.Until(item.expires).Seconds()) + 1
		m.applyCompetition(item)
	}
	m.entries[item.view.ID], m.byRequest[req.RequestID] = item, item
	m.active++
	item.receipts = make(map[string]*Receipt)
	item.digests = make(map[string]string)
	// 玩家房: 90s 内未就绪即回收 (v1.10 语义). 竞赛房: 在位租约到期即回收,
	// 由 renew 延长; 从未开赛的房回收时不产生 match.settled.
	timeout := 90 * time.Second
	if item.hostKind == HostKindService {
		timeout = time.Duration(seconds) * time.Second
	}
	item.expiry = time.AfterFunc(timeout, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if item.hostKind == HostKindService {
			m.close(item)
			return
		}
		if item.view.State == "starting" || item.view.State == "ready" {
			m.close(item)
		}
	})
	spec := LaunchSpec{ID: item.view.ID, CreatorID: req.CreatorID, HostKind: hostKind,
		Generation: item.generation, NativeServerUUID: req.NativeServerUUID,
		Competition: item.competition, OutboxDir: m.outboxDirFor(item.view.ID)}
	m.running.Go(func() { m.run(ctx, item, spec) })
	return item.view, nil
}

var nativeServerUUID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validID(value string) bool {
	return value != "" && len(value) <= 128 && !strings.ContainsAny(value, " \t\r\n")
}

func (m *Manager) run(ctx context.Context, item *entry, spec LaunchSpec) {
	defer item.cancel()
	err := m.launch(ctx, spec, func(room ReadyRoom) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if item.view.State == "starting" {
			item.view.State = "ready"
			item.view.Room = &room
		}
	})
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		item.expiry.Stop()
		item.view.Room = nil
		if err != nil && ctx.Err() == nil {
			item.view.State = "failed"
			log.Errorf("[HostedRooms]", "room {0} failed: {1}", item.view.ID, err)
		} else {
			item.view.State = "closed"
		}
		m.active--
		// Retain the terminal result long enough to resolve an interrupted create.
		time.AfterFunc(2*time.Minute, func() {
			m.mu.Lock()
			delete(m.entries, item.view.ID)
			delete(m.byRequest, item.request)
			m.mu.Unlock()
		})
	}()
	// 子进程此刻已经退出, 它的 deliver WAL 再没人读了: 立刻把该房的持久
	// outbox 目录交给长寿侧 (父 hub) 重放. 必须在 m.mu 之外 —— 重放是文件 IO.
	m.reclaimOutbox(spec)
}

func (m *Manager) Reservation(id string) (Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.entries[id]
	if item == nil {
		return Reservation{}, ErrNotFound
	}
	return item.view, nil
}

// RoomRoute binds the route and its lifetime to the exact reservation and peer.
func (m *Manager) RoomRoute(id, peer string, createdAt time.Time) (ReadyRoom, context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.entries[id]
	if item == nil || peer == "" || item.routePeer != peer || item.hostKind == HostKindService ||
		item.view.Room == nil || (item.view.State != "ready" && item.view.State != "active") ||
		!item.view.Room.CreatedAt.Equal(createdAt) || item.ctx.Err() != nil {
		return ReadyRoom{}, nil, ErrNotFound
	}
	return *item.view.Room, item.ctx, nil
}

// SetListed applies the creator's visibility choice to the exact active room.
func (m *Manager) SetListed(id, creator string, createdAt time.Time, listed bool) error {
	return m.withEntry(id, func(item *entry) error {
		if item.view.Listed == nil || item.creator != creator || item.view.State != "active" ||
			item.view.Room == nil || !item.view.Room.CreatedAt.Equal(createdAt) {
			return ErrConflict
		}
		item.view.Listed = &listed
		return nil
	})
}

func (m *Manager) Close(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if item := m.entries[id]; item != nil && item.view.State != "closed" && item.view.State != "failed" {
		m.close(item)
	}
}

func (m *Manager) close(item *entry) {
	item.view.State = "closing"
	item.view.Room = nil
	item.cancel()
}

// withEntry 以唯一顺序 (先 opMu 后 m.mu) 改动条目状态.
//
// 竞赛状态 (revision / joined / expires / 回执) 一律归 opMu 串行化, m.mu 只护
// 条目表与 GET 回显视图; 流水线持 opMu 时也会短暂取 m.mu, 因此反向顺序禁止.
func (m *Manager) withEntry(id string, fn func(item *entry) error) error {
	m.mu.Lock()
	item := m.entries[id]
	m.mu.Unlock()
	if item == nil {
		return ErrNotFound
	}
	item.opMu.Lock()
	defer item.opMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	return fn(item)
}

func (m *Manager) Activate(id, creator string) (Reservation, error) {
	var result Reservation
	err := m.withEntry(id, func(item *entry) error {
		// 竞赛房: 激活方可以是授予宿主 (creatorId), 也可以是冻结名单里的参赛者
		// (按 accountRef/名字解析), 后者落位即 joined=true; 玩家房仍只认 creatorId.
		ref := ""
		if item.competition != nil {
			ref = resolveParticipantRef(item.competition, creator)
		}
		if item.creator != creator && ref == "" {
			return ErrConflict
		}
		if item.view.State != "ready" && item.view.State != "active" {
			return ErrConflict
		}
		item.expiry.Stop()
		item.view.State = "active"
		if item.competition != nil {
			if ref != "" {
				item.joined[ref] = true
			}
			m.applyCompetition(item)
			// active 的竞赛房仍按租约到期回收 (玩家房维持"激活后不再定时关闭")
			if !item.expires.IsZero() {
				item.expiry = time.AfterFunc(leaseRemaining(item.expires), func() {
					m.mu.Lock()
					defer m.mu.Unlock()
					m.close(item)
				})
			}
		}
		result = item.view
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Reservation{}, ErrNotFound
		}
		return Reservation{}, err
	}
	return result, nil
}

// leaseRemaining 租约剩余时长 (至少 1s, 避免零/负时长定时器立刻回收).
func leaseRemaining(expires time.Time) time.Duration {
	remaining := time.Until(expires)
	if remaining < time.Second {
		return time.Second
	}
	return remaining
}

// Renew 竞赛房在位续租 (契约 /renew): 只延长到期时刻, 绝不改动房间状态.
func (m *Manager) Renew(id string, grantVersion, leaseSeconds int) (time.Time, error) {
	var expires time.Time
	err := m.withEntry(id, func(item *entry) error {
		if item.hostKind != HostKindService {
			return apiErr(CodeInvalidOperation, "reservation %q is not a service-hosted competition room", id)
		}
		if item.view.State == "closed" || item.view.State == "failed" || item.view.State == "closing" {
			return apiErr(CodeReservationNotFound, "hosted competition reservation %q is gone", id)
		}
		if grantVersion < item.grant {
			return apiErr(CodeGrantRevoked,
				"grant version %d has been revoked; current grant is %d", grantVersion, item.grant)
		}
		item.expires = leaseDeadline(m.now(), leaseSeconds)
		item.expiry.Stop()
		item.expiry = time.AfterFunc(leaseRemaining(item.expires), func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.close(item)
		})
		m.applyCompetition(item)
		expires = item.expires
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

// MarkJoined 标记参赛者已落位 (join/seat 应用后 joined=true).
func (m *Manager) MarkJoined(id, participantRef string, joined bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.entries[id]
	if item == nil || item.competition == nil {
		return
	}
	if joined {
		item.joined[participantRef] = true
	} else {
		delete(item.joined, participantRef)
	}
	m.applyCompetition(item)
}

// Receipt 读取一条操作回执 (未知回执 404).
func (m *Manager) Receipt(id, operationID string) (Receipt, error) {
	m.mu.Lock()
	item, ledger := m.entries[id], m.ledger
	m.mu.Unlock()
	if item == nil {
		// 条目已回收不等于操作没发生过: 回读账本, 让控制面仍能裁决结果
		if ledger != nil {
			if persisted, err := ledger.Read(id, operationID); err == nil && persisted != nil {
				return *persisted, nil
			}
		}
		return Receipt{}, apiErr(CodeReservationNotFound, "hosted competition reservation %q not found", id)
	}
	item.opMu.Lock()
	defer item.opMu.Unlock()
	receipt := item.receipts[operationID]
	if receipt == nil {
		return Receipt{}, apiErr(CodeOperationNotFound, "operation %q has no receipt for this room", operationID)
	}
	return *receipt, nil
}

// applyCompetition 把条目状态刷进 GET 回显视图 (调用方持有 m.mu).
func (m *Manager) applyCompetition(item *entry) {
	revision, grant := item.revision, item.grant
	item.view.CreatorID = item.creator
	item.view.HostKind = item.hostKind
	item.view.Generation = item.generation
	item.view.Revision = &revision
	item.view.GrantVersion = &grant
	if !item.expires.IsZero() {
		expires := item.expires.UTC().Truncate(time.Second)
		item.view.ExpiresAt = &expires
	}
	echo := competitionEcho(item.competition, item.joined)
	item.view.Competition = &echo
}

// resolveParticipantRef 按 accountRef 优先、名字次优解析房主身份对应的参赛条目.
func resolveParticipantRef(competition *bean.HostedCompetition, creator string) string {
	for _, participant := range competition.Participants {
		if participant.AccountRef != nil && *participant.AccountRef == creator {
			return participant.ParticipantRef
		}
	}
	for _, participant := range competition.Participants {
		if participant.Name == creator {
			return participant.ParticipantRef
		}
	}
	return ""
}

// outboxDirFor 竞赛子进程的持久 outbox 目录 (托管房根目录下, 每房一子目录).
// 调用方持有 m.mu.
func (m *Manager) outboxDirFor(id string) string {
	if m.outboxBase == "" {
		return ""
	}
	return m.outboxBase + "/" + id
}

// --- 流水线接缝 (未接线即 fail-closed) ---

func (m *Manager) policyChecks(policyVersion string) []bean.PolicyCheck {
	m.mu.Lock()
	hooks := m.hooks
	m.mu.Unlock()
	if hooks.Policy == nil {
		return nil
	}
	return hooks.Policy(policyVersion)
}

func (m *Manager) checkBudget() time.Duration {
	m.mu.Lock()
	hooks := m.hooks
	m.mu.Unlock()
	if hooks.Budget == nil {
		return defaultCheckBudget
	}
	if budget := hooks.Budget(); budget > 0 {
		return budget
	}
	return defaultCheckBudget
}

func (m *Manager) consultCheck(ctx context.Context, in bean.OperationCheckInput) (string, bean.OperationVerdict) {
	m.mu.Lock()
	hooks := m.hooks
	m.mu.Unlock()
	if hooks.Consult == nil {
		return "", bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "no operation check runtime"}
	}
	return hooks.Consult(ctx, in)
}

func (m *Manager) startMatch(ctx context.Context, spec StartSpec) error {
	m.mu.Lock()
	hooks := m.hooks
	m.mu.Unlock()
	if hooks.Start == nil {
		return errors.New("engine handoff is not wired")
	}
	return hooks.Start(ctx, spec)
}

// persistReceipt 回执先落权威账本, 再应答调用方 (契约: 重启后仍可回读 matchId).
//
// m.ledger 优先于 hooks.Ledger: 启动链里 SetLedger 早于 SetOperationHooks, 后者
// 会整体替换接缝结构, 只认 hooks.Ledger 就会把权威账本悄悄丢掉.
func (m *Manager) persistReceipt(id string, receipt *Receipt) error {
	m.mu.Lock()
	ledger, write := m.ledger, m.hooks.Ledger
	m.mu.Unlock()
	if ledger != nil {
		return ledger.Write(id, receipt)
	}
	if write == nil {
		return nil
	}
	return write(id, receipt)
}

// SetOutboxReclaim 接上托管子进程持久 outbox 的重放交接 (启动链调用一次).
//
// 回调在子进程已退出、条目状态已终结之后调用, 不持 m.mu; 传 nil 关闭.
// 不接也不丢记录: WAL 留在持久目录里, 由父进程下次启动时的清扫接手.
func (m *Manager) SetOutboxReclaim(reclaim func(dir string) int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reclaim = reclaim
}

// reclaimOutbox 把该房的持久 outbox 目录交给长寿侧 (父 hub).
func (m *Manager) reclaimOutbox(spec LaunchSpec) {
	if spec.OutboxDir == "" {
		return
	}
	m.mu.Lock()
	reclaim := m.reclaim
	m.mu.Unlock()
	if reclaim == nil {
		return
	}
	if moved := reclaim(spec.OutboxDir); moved > 0 {
		log.Warnf("[HostedRooms]", "room {0}: handed {1} undelivered event(s) to the long-lived queue",
			spec.ID, moved)
	}
}

func (m *Manager) Stop() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.running.Wait()
}
