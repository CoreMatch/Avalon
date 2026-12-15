package plugin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/jsonutil"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/util/systemprops"
	"github.com/CoreMatch/Avalon/internal/util/timeutil"
)

// 退避参数 (ADR-0006 "Delivery guarantees" / "Version negotiation")
const (
	initialDeliverBackoff = 1 * time.Second
	maxDeliverBackoff     = 60 * time.Second

	initialManifestBackoff = 5 * time.Second
	maxManifestBackoff     = 5 * time.Minute
)

// Hub 持有全部已配置插件的运行时状态.
//
// 构造 (Load) 之后语义不可变: 插件列表固定, 配置改动需重启生效 (v1 不做
// 热加载, 见 backlog). Close 停止全部 worker 并等待退出.
type Hub struct {
	commandMu sync.RWMutex
	cfg       Config
	plugins   []*Plugin
	client    *http.Client

	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup

	// hostedMatch 托管竞赛子进程在开赛交接时绑定的比赛快照 (常规房恒 nil):
	// game.over / 关闭路径据此发射 match.settled
	hostedMatch atomic.Pointer[HostedMatchState]
}

// Plugin 是单个插件的运行时: 协商状态 + outbox + 投递 worker + 计数器
type Plugin struct {
	entry    Entry
	secrets  [][]byte
	disabled bool
	// vetoGrant 运营授权的否决事件集 (默认拒绝; room.create 不需要授权)
	vetoGrant map[string]bool
	hub       *Hub

	mu         sync.Mutex
	ready      bool
	manifest   *Manifest
	negotiated map[string]int
	// vetoDeclared manifest 里声明了 veto 能力的事件集 (生效还须 vetoGrant)
	vetoDeclared map[string]bool

	outbox *Outbox
	notify chan struct{}

	delivered atomic.Int64
	retries   atomic.Int64
	dropped   atomic.Int64
	denied    atomic.Int64
	failOpen  atomic.Int64

	// 有界重试队列的分列计数 (内部 metric, 不进任何公开 JSON 契约面):
	// evicted = 队列满逐出; expired = 超过 MaxEventAgeHours 过期;
	// failedHandoff = deliver 档 WAL 落盘永久失败 (持久化保证被打破).
	evicted       atomic.Int64
	expired       atomic.Int64
	failedHandoff atomic.Int64
}

// Load 读取配置、校验、并行做首轮 manifest 协商, 并为每个启用的插件启动
// 唯一的投递 worker (单 worker = 该插件的投递严格按入队序).
//
// 配置缺失/非法返回错误使启动失败 —— 插件是显式配置, 不静默降级
// (与 Cascade 网关同一纪律). 插件不可达**不**失败: 标记 unready 后由
// worker 后台重试协商.
func Load() (*Hub, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}

	h := &Hub{
		cfg:    cfg,
		stopCh: make(chan struct{}),
		// 3xx 不跟随: 重定向后的请求不再携带原签名语义, 一律按失败处理
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}

	for _, e := range cfg.Entries {
		p := &Plugin{
			entry:     e,
			disabled:  !e.enabled(),
			hub:       h,
			notify:    make(chan struct{}, 1),
			vetoGrant: make(map[string]bool, len(e.VetoEvents)),
		}
		for _, name := range e.VetoEvents {
			p.vetoGrant[name] = true
		}
		for _, s := range e.Secrets {
			raw, _ := hex.DecodeString(s) // validate 已保证可解码
			p.secrets = append(p.secrets, raw)
		}
		p.outbox = openOutbox(h.outboxFile(e.Name), cfg.OutboxCapacity)
		h.plugins = append(h.plugins, p)
	}

	// 首轮协商: 并行, 每个插件独立超时 (上限 = admissionTimeoutMs).
	// 失败只记日志: 启动不得被不可达的插件拖死.
	var bootWG sync.WaitGroup
	for _, p := range h.plugins {
		if p.disabled {
			continue
		}
		bootWG.Add(1)
		go func(p *Plugin) {
			defer bootWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), h.admissionTimeout())
			defer cancel()
			negotiated, vetoDeclared, m, err := p.fetchManifest(ctx)
			if err != nil {
				log.Warnf("[Plugin]", "{0}: manifest negotiation failed at boot: {1} (retrying in background)", p.entry.Name, err)
				return
			}
			p.applyManifest(m, negotiated, vetoDeclared)
		}(p)
	}
	bootWG.Wait()

	for _, p := range h.plugins {
		if p.disabled {
			log.Clog("[Plugin] {0}: disabled by config", p.entry.Name)
			continue
		}
		h.wg.Add(1)
		go func(p *Plugin) {
			defer h.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Errorf("[Plugin]", "{0} worker panic: {1}", p.entry.Name, r)
				}
			}()
			p.run()
		}(p)
	}
	h.loadSummary()
	return h, nil
}

// Close 停止全部 worker 并等待退出 (挂进 CloseServerHook 链)
func (h *Hub) Close() {
	h.stopOnce.Do(func() { close(h.stopCh) })
	h.wg.Wait()
}

func (h *Hub) stopped() bool {
	select {
	case <-h.stopCh:
		return true
	default:
		return false
	}
}

func (h *Hub) admissionTimeout() time.Duration {
	return time.Duration(h.cfg.AdmissionTimeoutMs) * time.Millisecond
}

func (h *Hub) deliveryTimeout() time.Duration {
	return time.Duration(h.cfg.DeliveryTimeoutMs) * time.Millisecond
}

func (h *Hub) gameplayVetoTimeout() time.Duration {
	return time.Duration(h.cfg.GameplayVetoTimeoutMs) * time.Millisecond
}

// --- 插件运行时 ---

func (p *Plugin) isReady() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready
}

func (p *Plugin) getManifest() *Manifest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.manifest
}

func (p *Plugin) negotiatedFor(eventName string) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.negotiated[eventName]
	return v, ok
}

func (p *Plugin) markUnready() {
	p.mu.Lock()
	p.ready = false
	p.mu.Unlock()
}

// applyManifest 协商成功: 置 ready, 丢弃版本不匹配的积压事件, 唤醒 worker
func (p *Plugin) applyManifest(m *Manifest, negotiated map[string]int, vetoDeclared map[string]bool) {
	p.hub.commandMu.Lock()
	p.mu.Lock()
	p.ready = true
	p.manifest = m
	p.negotiated = negotiated
	p.vetoDeclared = vetoDeclared
	p.mu.Unlock()
	p.hub.commandMu.Unlock()

	if n := p.outbox.filterDrop(func(r outboxRecord) bool {
		_, ok := negotiated[r.Event]
		return !ok
	}); n > 0 {
		p.dropped.Add(int64(n))
		log.Warnf("[Plugin]", "{0}: dropped {1} buffered event(s) not covered by the negotiated manifest", p.entry.Name, n)
	}
	if m.MaxConcurrency > 1 {
		log.Warnf("[Plugin]", "{0}: maxConcurrency={1} is reserved, using 1 worker", p.entry.Name, m.MaxConcurrency)
	}

	names := make([]string, 0, len(negotiated))
	for _, name := range allEventNames {
		if _, ok := negotiated[name]; ok {
			names = append(names, name)
		}
	}
	log.Clog("[Plugin] {0} ready: id={1} version={2} events=[{3}]",
		p.entry.Name, m.ID, m.Version, strings.Join(names, ", "))
	p.wake()
}

// run 是单插件的投递主循环: 未就绪时做 manifest 重试, 就绪时按序投递
// (顺序与背压语义见 ADR-0006 "Ordering and backpressure").
func (p *Plugin) run() {
	manifestBackoff := initialManifestBackoff
	deliverBackoff := time.Duration(0)

	for {
		if p.hub.stopped() {
			return
		}

		if !p.isReady() {
			ctx, cancel := context.WithTimeout(context.Background(), p.hub.admissionTimeout())
			negotiated, vetoDeclared, m, err := p.fetchManifest(ctx)
			cancel()
			if err != nil {
				log.Warnf("[Plugin]", "{0}: manifest retry failed: {1}", p.entry.Name, err)
				if p.sleepOrStop(manifestBackoff) {
					return
				}
				manifestBackoff = minDuration(manifestBackoff*2, maxManifestBackoff)
				continue
			}
			manifestBackoff = initialManifestBackoff
			p.applyManifest(m, negotiated, vetoDeclared)
			continue
		}

		rec, ok := p.outbox.peek()
		if !ok {
			deliverBackoff = 0
			if p.waitNotify() {
				return
			}
			continue
		}

		if p.tooOld(rec) {
			p.outbox.pop()
			p.expired.Add(1)
			p.dropped.Add(1)
			log.Warnf("[Plugin]", "{0}: dropped event {1} (older than {2}h)", p.entry.Name, rec.EventID, p.hub.cfg.MaxEventAgeHours)
			continue
		}
		if _, ok := p.negotiatedFor(rec.Event); !ok {
			p.outbox.pop()
			p.dropped.Add(1)
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), p.hub.deliveryTimeout())
		err := p.deliver(ctx, rec)
		cancel()
		if err == nil {
			p.outbox.pop()
			p.delivered.Add(1)
			deliverBackoff = 0
			continue
		}

		if isConnError(err) {
			// 连接级失败 = 进程可能已死/重启: 回到协商路径 (含其自身退避),
			// 重新协商也会刷新版本约定. 对 observe 档不额外重试.
			log.Warnf("[Plugin]", "{0}: connection lost ({1}), renegotiating manifest", p.entry.Name, err)
			p.markUnready()
			continue
		}
		if !rec.Persist {
			// observe 档: 尽力投递, 失败即弃 (不重试 —— 过期观察无价值)
			p.outbox.pop()
			p.dropped.Add(1)
			log.Warnf("[Plugin]", "{0}: observe delivery of {1} failed: {2} (dropped)", p.entry.Name, rec.EventID, err)
			continue
		}
		p.retries.Add(1)
		log.Warnf("[Plugin]", "{0}: delivery of {1} failed: {2} (retrying)", p.entry.Name, rec.EventID, err)
		if deliverBackoff == 0 {
			deliverBackoff = initialDeliverBackoff
		} else {
			deliverBackoff = minDuration(deliverBackoff*2, maxDeliverBackoff)
		}
		if p.sleepOrStop(deliverBackoff) {
			return
		}
	}
}

// deliver 投递一条事件并校验应答签名; 2xx+验签通过才算成功
func (p *Plugin) deliver(ctx context.Context, rec outboxRecord) error {
	body := []byte(rec.Body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.eventURL(rec.Event), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	signRequest(req, p.secrets[0], body)

	resp, err := p.hub.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(respBody) > maxResponseBytes {
		return fmt.Errorf("response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if err := verifyResponse(p.secrets, resp, respBody); err != nil {
		return fmt.Errorf("ack signature: %w", err)
	}
	return nil
}

func (p *Plugin) eventURL(eventName string) string {
	return strings.TrimRight(p.entry.BaseURL, "/") + "/v1/events/" + eventName
}

func (p *Plugin) tooOld(rec outboxRecord) bool {
	maxAge := time.Duration(p.hub.cfg.MaxEventAgeHours) * time.Hour
	return timeutil.ConcurrentMillis()-rec.EnqueuedAtMs > maxAge.Milliseconds()
}

// sleepOrStop 睡 d 时长; 期间收到停止信号返回 true
func (p *Plugin) sleepOrStop(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.hub.stopCh:
		return true
	case <-t.C:
		return false
	}
}

// waitNotify 空队列等待: 被新事件唤醒返回 false, 收到停止信号返回 true
func (p *Plugin) waitNotify() bool {
	select {
	case <-p.hub.stopCh:
		return true
	case <-p.notify:
		return false
	}
}

// wake 非阻塞唤醒 worker (缓冲 1, 多次唤醒合并成一次)
func (p *Plugin) wake() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *Plugin) cappedTimeout(cap time.Duration) time.Duration {
	if m := p.getManifest(); m != nil && m.TimeoutMs > 0 {
		if self := time.Duration(m.TimeoutMs) * time.Millisecond; self < cap {
			return self
		}
	}
	return cap
}

// vetoConsulted 该插件是否参与某事件的否决咨询:
// 须就绪、协商通过; room.create 沿用 v1 语义 (订阅即参与),
// 其余可否决事件须 manifest 声明 veto 且运营已授权 (默认拒绝).
func (p *Plugin) vetoConsulted(eventName string) bool {
	if eventName == EventRoomCreate {
		return true
	}
	if !vetoGrantEvents[eventName] {
		return false
	}
	p.mu.Lock()
	declared := p.vetoDeclared[eventName]
	p.mu.Unlock()
	return declared && p.vetoGrant[eventName]
}

// --- 否决档 (veto) 对外语义 ---

// Decision 是否决咨询的结论
type Decision struct {
	// Allowed 是否放行
	Allowed bool
	// Reason 否决理由 (已净化: 去控制符、截断 200 rune, 带插件名前缀); 放行时为空
	Reason string
	// Plugin 首个否决的插件名 (放行时为空)
	Plugin string
}

// admissionOutcome 单插件否决调用结果 (零值 = 放行贡献)
type admissionOutcome struct {
	denied     bool
	denyReason string
}

// AdmitRoomCreate 建房准入 (v1 语义不变): 并行咨询全部就绪且订阅
// room.create 的插件, 不需要额外授权.
func (h *Hub) AdmitRoomCreate(req RoomCreateRequest) Decision {
	body := []byte(jsonutil.ToJSON(buildRoomCreateEvent(req, time.Now())))
	return h.admitCore(EventRoomCreate, body, h.admissionTimeout())
}

// AdmitPlayerJoinBody 玩家进入准入 (v2): 咨询已授权否决的插件.
// 正文由调用方预构造 (在玩家注册的原始时刻生成 eventId/occurredAt).
func (h *Hub) AdmitPlayerJoinBody(body []byte) Decision {
	return h.admitCore(EventPlayerJoin, body, h.admissionTimeout())
}

// AdmitUnitOperationBody 对局内单位指令否决 (v2): 紧超时档.
// 返回否决时调用方应拦截该指令包; 否决理由只进日志, 无玩家侧呈现通道.
func (h *Hub) AdmitUnitOperationBody(body []byte) Decision {
	return h.admitCore(EventUnitOperation, body, h.gameplayVetoTimeout())
}

// AdmitFactoryBuildBody 对局内工厂建造否决 (v2): 紧超时档
func (h *Hub) AdmitFactoryBuildBody(body []byte) Decision {
	return h.admitCore(EventFactoryBuild, body, h.gameplayVetoTimeout())
}

// AdmitConnectionNew 连接级准入 (v1.2.0): 首包时刻、协议状态之前咨询.
// 仅授权否决的插件参与 (HasVetoConsult 快速路径在包级入口); 超时/错误
// 一律 fail-open. 否决理由无对端呈现通道 (尚未进入协议), 由调用方记日志.
func (h *Hub) AdmitConnectionNew(address, ipLong24, transport string) Decision {
	body := []byte(jsonutil.ToJSON(buildConnectionNewEvent(address, ipLong24, transport, time.Now())))
	return h.admitCore(EventConnectionNew, body, h.admissionTimeout())
}

// AdmitGameStart 开局准入 (v1.2.0): StartGame 之前同步咨询.
// 载荷为开局前房间快照 (startTime=0); 否决 = 取消开局, 理由呈现由调用方
// 决定 (发起管理员可见, 自动开局只进日志). 超时/错误 fail-open (照常开局).
func (h *Hub) AdmitGameStart(roomCode string, match MatchInfo) Decision {
	body := []byte(jsonutil.ToJSON(buildGameStartEvent(roomCode, match, time.Now())))
	return h.admitCore(EventGameStart, body, h.admissionTimeout())
}

// HasVetoConsult 是否存在被授予某事件否决权的启用插件 (监听器快速路径:
// 无授权插件时不产生任何网络调用). 不要求插件就绪 —— 未就绪的授权插件
// 会在 admitCore 里按 fail-open 计数, 与 room.create 的 v1 语义一致.
func (h *Hub) HasVetoConsult(eventName string) bool {
	for _, p := range h.plugins {
		if !p.disabled && p.vetoGrant[eventName] {
			return true
		}
	}
	return false
}

// admitCore 并行咨询全部候选插件.
//
// 语义 (契约 veto 档): 任一有效否决即否决 (理由串联); 超时/不可达/畸形应答/
// 无理由拒绝一律 fail-open 放行并计数告警; 未就绪插件跳过并计 fail-open
// (它本应参与准入). 至多一次, 不重试.
func (h *Hub) admitCore(eventName string, body []byte, capTimeout time.Duration) Decision {
	candidates := make([]*Plugin, 0, len(h.plugins))
	for _, p := range h.plugins {
		if p.disabled {
			continue
		}
		if !p.isReady() {
			p.failOpen.Add(1)
			log.Warnf("[Plugin]", "{0}: not ready, {1} admission skipped (fail-open)", p.entry.Name, eventName)
			continue
		}
		if _, ok := p.negotiatedFor(eventName); !ok {
			continue // 未订阅: 不参与准入, 也不算失败
		}
		if !p.vetoConsulted(eventName) {
			continue // 订阅但按观察模式参与: 不进否决咨询
		}
		candidates = append(candidates, p)
	}
	if len(candidates) == 0 {
		return Decision{Allowed: true}
	}

	results := make([]admissionOutcome, len(candidates))
	var wg sync.WaitGroup
	for i, p := range candidates {
		wg.Add(1)
		go func(i int, p *Plugin) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Errorf("[Plugin]", "{0} admission panic: {1}", p.entry.Name, r)
				}
			}()
			results[i] = p.callVeto(eventName, body, capTimeout)
		}(i, p)
	}
	wg.Wait()

	var reasons []string
	var firstPlugin string
	for i, r := range results {
		if r.denied {
			candidates[i].denied.Add(1)
			reasons = append(reasons, candidates[i].entry.Name+": "+r.denyReason)
			if firstPlugin == "" {
				firstPlugin = candidates[i].entry.Name
			}
		}
	}
	if len(reasons) > 0 {
		return Decision{Allowed: false, Reason: strings.Join(reasons, "; "), Plugin: firstPlugin}
	}
	return Decision{Allowed: true}
}

// callVeto 对单个插件执行一次否决调用; 任何异常路径都 fail-open
func (p *Plugin) callVeto(eventName string, body []byte, capTimeout time.Duration) admissionOutcome {
	fail := func(err error) admissionOutcome {
		p.failOpen.Add(1)
		log.Warnf("[Plugin]", "{0}: {1} admission failed open: {2}", p.entry.Name, eventName, err)
		return admissionOutcome{}
	}

	timeout := p.cappedTimeout(capTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.eventURL(eventName), bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	signRequest(req, p.secrets[0], body)

	resp, err := p.hub.client.Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fail(err)
	}
	if len(respBody) > maxResponseBytes {
		return fail(fmt.Errorf("response exceeds %d bytes", maxResponseBytes))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail(fmt.Errorf("status %d", resp.StatusCode))
	}
	if err := verifyResponse(p.secrets, resp, respBody); err != nil {
		return fail(fmt.Errorf("verdict signature: %w", err))
	}

	verdict := struct {
		Allowed *bool  `json:"allowed"`
		Reason  string `json:"reason"`
	}{}
	if err := jsonUnmarshal(respBody, &verdict); err != nil {
		return fail(fmt.Errorf("verdict parse: %w", err))
	}
	if verdict.Allowed == nil {
		return fail(errors.New("verdict missing 'allowed'"))
	}
	if *verdict.Allowed {
		return admissionOutcome{}
	}
	reason := sanitizeReason(verdict.Reason)
	if reason == "" {
		return fail(errors.New("deny without readable reason"))
	}
	return admissionOutcome{denied: true, denyReason: reason}
}

// EmitGameOver 把对局结束事件入队到全部启用的插件 (非阻塞, deliver 档).
//
// 就绪且已声明不订阅 game.over 的插件直接跳过; 未就绪插件先入队, 协商
// 成功后补投 (版本不匹配时在 applyManifest 里丢弃并计数).
// 同一事件的多个插件副本共享同一 eventId 与正文.
func (h *Hub) EmitGameOver(roomCode string, data *event.GameOverData) {
	ev := buildGameOverEvent(roomCode, data, time.Now())
	h.enqueueEvent(EventGameOver, ev.EventID, jsonutil.ToJSON(ev), TierDeliver)
}

// enqueueEvent 按档位把已构造好的事件正文入队到全部相关插件 (非阻塞).
//
// 就绪且协商表里没有该事件的插件跳过; 未就绪插件先入队, 协商成功后补投
// (版本不匹配在 applyManifest 里丢弃并计数). 同一事件的多插件副本共享
// 同一 eventId 与正文.
func (h *Hub) enqueueEvent(eventName, eventID, body string, tier Tier) {
	if len(h.plugins) == 0 {
		return
	}
	// room.operation.check 是定向咨询, 由 hosted 流水线逐检查调用,
	// 永不走广播入队 (误入队会让不相关插件收到 veto 载荷).
	if eventName == EventRoomOperationCheck {
		return
	}
	rec := outboxRecord{
		EventID:      eventID,
		Event:        eventName,
		EnqueuedAtMs: timeutil.ConcurrentMillis(),
		Body:         body,
		Persist:      tier == TierDeliver,
	}
	for _, p := range h.plugins {
		if p.disabled {
			continue
		}
		if p.isReady() {
			if _, ok := p.negotiatedFor(eventName); !ok {
				continue
			}
		}
		dropped, err := p.outbox.append(rec)
		if dropped > 0 {
			p.evicted.Add(int64(dropped))
			p.dropped.Add(int64(dropped))
			log.Warnf("[Plugin]", "{0}: queue full, dropped {1} oldest event(s)", p.entry.Name, dropped)
		}
		if err != nil && rec.Persist {
			// deliver 档落盘失败: 内存仍有记录, 重试 flush; 全败则计
			// failed_handoff (先持久化再 ack 的前提被打破, 调用方决定后续)
			p.failedHandoff.Add(1)
		}
		p.wake()
	}
}

// enqueueDeliverSync 同步把一条 deliver 档事件写入每个相关插件的 WAL,
// 并返回"是否全部落盘成功". 用于 match.settled 的"先持久化再 ack"纪律:
// 落盘失败的记录仍留在内存队列 (worker 会重试投递), 但调用方不得把这条
// 事件当作已获持久化保证 —— 返回 false 时应当回滚自身状态并重试.
//
// 每个插件最多重试 syncHandoffAttempts 次 flush; 仍失败则计 failed_handoff.
func (h *Hub) enqueueDeliverSync(eventName, eventID, body string) bool {
	if len(h.plugins) == 0 {
		return true
	}
	rec := outboxRecord{
		EventID:      eventID,
		Event:        eventName,
		EnqueuedAtMs: timeutil.ConcurrentMillis(),
		Body:         body,
		Persist:      tierFor(eventName) == TierDeliver,
	}
	allOK := true
	for _, p := range h.plugins {
		if p.disabled {
			continue
		}
		if p.isReady() {
			if _, ok := p.negotiatedFor(eventName); !ok {
				continue
			}
		}
		dropped, err := p.outbox.append(rec)
		if dropped > 0 {
			p.evicted.Add(int64(dropped))
			p.dropped.Add(int64(dropped))
			log.Warnf("[Plugin]", "{0}: queue full, dropped {1} oldest event(s)", p.entry.Name, dropped)
		}
		for attempt := 0; err != nil && attempt < syncHandoffAttempts; attempt++ {
			err = p.outbox.flush()
		}
		if err != nil {
			// 落盘失败 ⇒ 这条记录不许留在队列里"复活": 否则下一次成功落盘
			// 会把它连同重试产生的新记录一起投递, 一次结算出现两个 eventId.
			p.outbox.filterDrop(func(rec outboxRecord) bool { return rec.EventID == eventID })
			p.failedHandoff.Add(1)
			allOK = false
			log.Warnf("[Plugin]", "{0}: {1} WAL persist failed: {2}", p.entry.Name, eventName, err)
		}
		p.wake()
	}
	return allOK
}

// syncHandoffAttempts deliver 档同步落盘的额外重试次数 (磁盘抖动兜底)
const syncHandoffAttempts = 3

// --- v2 观察档 (observe) 发射入口 ---
//
// 观察档尽力投递: 只进内存队列, 失败即弃, 不重试不重放 (契约 v1.1.0 三档).

// EmitPlayerJoinObserve 玩家进入观察通知 (否决通过后由接线层调用)
func (h *Hub) EmitPlayerJoinObserve(roomCode string, info PlayerInfo) {
	ev := buildPlayerJoinEvent(roomCode, info, time.Now())
	h.enqueueEvent(EventPlayerJoin, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitPlayerJoinPrebuilt 入队一份预构造的进入事件正文 (准入路径复用,
// 保证 eventId/occurredAt 与玩家注册时刻一致)
func (h *Hub) EmitPlayerJoinPrebuilt(eventID, body string) {
	h.enqueueEvent(EventPlayerJoin, eventID, body, TierObserve)
}

// EmitPlayerLeave 玩家离开观察通知
func (h *Hub) EmitPlayerLeave(roomCode string, info PlayerInfo, banRemainingMs int64, inGame bool) {
	ev := buildPlayerLeaveEvent(roomCode, info, banRemainingMs, inGame, time.Now())
	h.enqueueEvent(EventPlayerLeave, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitPlayerAction 封禁/解封类观察通知 (banned/unbanned/ipbanned 同形)
func (h *Hub) EmitPlayerAction(eventName, roomCode string, info PlayerInfo) {
	ev := buildPlayerActionEvent(eventName, roomCode, info, time.Now())
	h.enqueueEvent(eventName, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitGameStart 开局观察通知 (开局时刻的房间快照)
func (h *Hub) EmitGameStart(roomCode string, match MatchInfo) {
	ev := buildGameStartEvent(roomCode, match, time.Now())
	h.enqueueEvent(EventGameStart, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitPlayerChat 聊天观察通知 (正文为内置过滤后的文本)
func (h *Hub) EmitPlayerChat(roomCode string, info PlayerInfo, message string) {
	ev := buildPlayerChatEvent(roomCode, info, message, time.Now())
	h.enqueueEvent(EventPlayerChat, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitUnitOperation 单位指令观察通知
func (h *Hub) EmitUnitOperation(roomCode string, info PlayerInfo, action, unitName string, x, y float32) {
	ev := buildUnitOperationEvent(roomCode, info, action, unitName, x, y, time.Now())
	h.enqueueEvent(EventUnitOperation, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitFactoryBuild 工厂建造观察通知
func (h *Hub) EmitFactoryBuild(roomCode string, info PlayerInfo, actionID string) {
	ev := buildFactoryBuildEvent(roomCode, info, actionID, time.Now())
	h.enqueueEvent(EventFactoryBuild, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// EmitPlayerKicked 踢出审计通知 (v1.2.0): 单一踢出咽喉点发射.
// observe 档 = 失败即弃并计数, 不重试不重放 —— 踢出动作本身绝不因
// 审计投递失败而被重放或撤销 (契约 v1.2.0 明确的档位语义).
func (h *Hub) EmitPlayerKicked(roomCode string, info PlayerInfo, reason string, durationSec int) {
	ev := buildPlayerKickedEvent(roomCode, info, reason, durationSec, time.Now())
	h.enqueueEvent(EventPlayerKicked, ev.EventID, jsonutil.ToJSON(ev), TierObserve)
}

// --- 运维可见性 ---

// PluginStatus 是单个插件的只读状态快照 (控制台 plugin 命令用)
type PluginStatus struct {
	Name            string
	BaseURL         string
	Enabled         bool
	Ready           bool
	ManifestID      string
	ManifestVersion string
	Events          []string
	Queued          int
	Delivered       int64
	Retries         int64
	Dropped         int64
	Denied          int64
	FailOpen        int64
	// Evicted / Expired / FailedHandoff 是分列的丢弃与保证破坏计数
	// (竞赛托管房 v1.4.0, 仅内部运维可见, 不进 /api/plugins 契约面)
	Evicted       int64
	Expired       int64
	FailedHandoff int64
}

// Status 返回全部插件 (含停用) 的状态快照, 按配置顺序
func (h *Hub) Status() []PluginStatus {
	out := make([]PluginStatus, 0, len(h.plugins))
	for _, p := range h.plugins {
		st := PluginStatus{
			Name:      p.entry.Name,
			BaseURL:   p.entry.BaseURL,
			Enabled:   !p.disabled,
			Ready:     p.isReady(),
			Queued:    p.outbox.size(),
			Delivered: p.delivered.Load(),
			Retries:   p.retries.Load(),
			Dropped:   p.dropped.Load(),
			Denied:    p.denied.Load(),
			FailOpen:  p.failOpen.Load(),
			Evicted:   p.evicted.Load(),
			Expired:   p.expired.Load(),
		}
		st.FailedHandoff = p.failedHandoff.Load()
		if m := p.getManifest(); m != nil {
			st.ManifestID = m.ID
			st.ManifestVersion = m.Version
		}
		for _, name := range []string{EventRoomCreate, EventGameOver} {
			if _, ok := p.negotiatedFor(name); ok {
				st.Events = append(st.Events, name)
			}
		}
		out = append(out, st)
	}
	return out
}

// --- 工具 ---

// maxReasonRunes 否决理由呈现给玩家前的长度上限
const maxReasonRunes = 200

// sanitizeReason 去控制符、去首尾空白、按 rune 截断
func sanitizeReason(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if runes := []rune(s); len(runes) > maxReasonRunes {
		s = string(runes[:maxReasonRunes])
	}
	return s
}

// isConnError 判断是否连接级失败 (进程死/拒连): 超时不算, 走投递退避
func isConnError(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return false
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func jsonUnmarshal(data []byte, v any) error {
	return json.NewDecoder(bytes.NewReader(data)).Decode(v)
}

// outboxFile 返回某插件 deliver 档 WAL 的落盘文件.
//
// deliver WAL 必须活在长寿命目录: 默认 basePath 下 "/data/plugins/outbox";
// Config.OutboxDir (绝对路径直接用, 相对路径按 basePath 解析) 可注入覆盖;
// 环境变量/系统属性 avalonhelper.pluginOutbox 优先级最高 —— 托管子进程
// (internal/hosted/local.go) 的 basePath 是临时目录, 进程退出即被 RemoveAll,
// 其 game.over / match.settled WAL 必须写到宿主持久区才谈得上跨重启重放.
func (h *Hub) outboxFile(name string) *file.FileUtils {
	return resolveOutboxFile(h.cfg.OutboxDir, name)
}

// outboxFile 包级入口: 无 Config 上下文 (测试/默认路径) 时解析 WAL 文件.
func outboxFile(name string) *file.FileUtils { return resolveOutboxFile("", name) }

func resolveOutboxFile(cfgDir, name string) *file.FileUtils {
	dir := ""
	if override, ok := systemprops.GetOrEnv("avalonhelper.pluginOutbox"); ok && strings.TrimSpace(override) != "" {
		dir = strings.TrimSpace(override)
	} else if cfgDir != "" {
		dir = cfgDir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(file.BasePath(), dir)
		}
	}
	fileName := outboxFileName(name) + ".jsonl"
	if dir == "" {
		return file.GetFolder("/data/plugins/outbox").ToFile(fileName)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Warnf("[Plugin]", "outbox dir {0} unusable ({1}), falling back to /data/plugins/outbox", dir, err)
		return file.GetFolder("/data/plugins/outbox").ToFile(fileName)
	}
	return &file.FileUtils{Path: filepath.Join(dir, fileName)}
}

// loadSummary 启动日志: 无插件时保持安静 (默认状态不打扰)
func (h *Hub) loadSummary() {
	if len(h.plugins) == 0 {
		return
	}
	for _, p := range h.plugins {
		switch {
		case p.disabled:
			continue // Load 里已打印
		case p.isReady():
			// applyManifest 已打印 ready 行
		default:
			log.Clog("[Plugin] {0}: not ready at boot, will retry in background", p.entry.Name)
		}
	}
}
