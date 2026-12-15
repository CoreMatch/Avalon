package plugin

// 竞赛托管房运行时插件事件 (契约 avalon-plugin-v1 v1.4.0):
//
//   - room.operation.check —— 定向咨询档. 仅由 hosted 操作流水线按预留绑定的
//     policyVersion 逐个检查调用 (共享 deadline, 每检查 at-most-once), 永不
//     广播入队. 与 admitCore 的 fail-open 否决路径完全隔离: 这里的超时/不可达
//     都会如实分类进 receipt verdicts, required 检查无 verdict 时流水线停在
//     waiting (fail-closed), 不做任何引擎调用.
//
//   - match.settled —— deliver 档. 开赛托管房结算/结束时发射, 载荷携带开赛
//     冻结的 starters 快照; outcome=unknown 表示引擎结算不可得 (强制结束/引擎
//     不确定), 契约语义为不参与自动计分 (下游只把它当事实记录).
//
// 两者的载荷 builder 与 MC-Contract fixtures (first-release-competition/
// avalon-plugin/) 逐字节一致: 2 空格缩进、UTF-8、结尾换行、字段顺序即结构体
// 声明顺序、stats 键序 = participants 顺序 (自定义 MarshalJSON)。eventId/
// occurredAt 等运行值通过参数注入以便测试复现。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

// --- 信封公共形状 ---

// competitionRoomRef 是两类竞赛事件共用的 room 段 (kind 恒为 competition).
type competitionRoomRef struct {
	Kind       string `json:"kind"`
	Code       string `json:"code"`
	Generation string `json:"generation"`
	Revision   int    `json:"revision"`
}

func newCompetitionRoomRef(code, generation string, revision int) competitionRoomRef {
	return competitionRoomRef{Kind: KindCompetition, Code: code, Generation: generation, Revision: revision}
}

// coreVersionOverride 仅供 MC-Contract fixture 的逐字节测试覆盖 server 段的
// 版本号 —— global.ServerCoreVersion 是编译期常量, 测试无法改写. 生产恒为空.
var coreVersionOverride string

// competitionServer 竞赛事件信封的 server 段
func competitionServer() eventServer {
	srv := currentServer()
	if coreVersionOverride != "" {
		srv.CoreVersion = coreVersionOverride
	}
	return srv
}

// --- room.operation.check ---

type checkActor struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
}

type checkFixtureParticipant struct {
	ParticipantRef string `json:"participantRef"`
	Team           int    `json:"team"`
	Seat           *int   `json:"seat"`
}

type checkFixture struct {
	FixtureID      string                    `json:"fixtureId"`
	RosterRevision int                       `json:"rosterRevision"`
	Participants   []checkFixtureParticipant `json:"participants"`
}

type operationCheckOperation struct {
	OperationID string          `json:"operationId"`
	Type        string          `json:"type"`
	Actor       checkActor      `json:"actor"`
	Proposal    json.RawMessage `json:"proposal"`
	Fixture     checkFixture    `json:"fixture"`
}

type operationCheckEvent struct {
	EventID      string                  `json:"eventId"`
	Event        string                  `json:"event"`
	EventVersion int                     `json:"eventVersion"`
	OccurredAt   string                  `json:"occurredAt"`
	Server       eventServer             `json:"server"`
	Room         competitionRoomRef      `json:"room"`
	Operation    operationCheckOperation `json:"operation"`
}

// buildOperationCheckEvent 按咨询入参组装 room.operation.check 事件信封.
// eventID/now 注入以支持测试逐字节复现 fixture; 生产路径由 consult 现取.
func buildOperationCheckEvent(in bean.OperationCheckInput, eventID string, now time.Time) operationCheckEvent {
	proposal := in.Args
	if len(bytes.TrimSpace(proposal)) == 0 {
		proposal = json.RawMessage("{}")
	}
	fixture := checkFixture{Participants: []checkFixtureParticipant{}}
	if in.Fixture != nil {
		fixture.FixtureID = in.Fixture.FixtureID
		fixture.RosterRevision = in.Fixture.RosterRevision
		for _, participant := range in.Fixture.Participants {
			fixture.Participants = append(fixture.Participants, checkFixtureParticipant{
				ParticipantRef: participant.ParticipantRef,
				Team:           participant.Team,
				Seat:           participant.Seat,
			})
		}
	}
	actor := checkActor{Kind: "service"}
	if in.ActorID != "" {
		actor.ID = in.ActorID
	}
	return operationCheckEvent{
		EventID:      eventID,
		Event:        EventRoomOperationCheck,
		EventVersion: emitVersion,
		OccurredAt:   now.UTC().Format(time.RFC3339Nano),
		Server:       competitionServer(),
		Room:         newCompetitionRoomRef(in.RoomCode, in.Generation, in.Revision),
		Operation: operationCheckOperation{
			OperationID: in.OperationID,
			Type:        in.OpType,
			Actor:       actor,
			Proposal:    proposal,
			Fixture:     fixture,
		},
	}
}

// prettyEventBody 按 fixture 的字节规范序列化事件: indent=2 + 结尾换行,
// 不转义 HTML 字符. 只用于竞赛事件 (既有事件保持 jsonutil 紧凑格式).
func prettyEventBody(value any) (string, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// OperationCheckBody 生成一次咨询的请求体 (eventID 一并返回, 供日志关联).
func OperationCheckBody(in bean.OperationCheckInput) (string, []byte, error) {
	return operationCheckBodyFor(in, newEventID(time.Now()), time.Now())
}

// operationCheckBodyFor eventID/now 注入的版本: 生产用上一行, 测试逐字节复现 fixture.
func operationCheckBodyFor(in bean.OperationCheckInput, eventID string, now time.Time) (string, []byte, error) {
	body, err := prettyEventBody(buildOperationCheckEvent(in, eventID, now))
	if err != nil {
		return eventID, nil, err
	}
	return eventID, []byte(body), nil
}

// checkVerdictResponse 是插件对 room.operation.check 的应答形状.
type checkVerdictResponse struct {
	Allowed           *bool  `json:"allowed"`
	Reason            string `json:"reason"`
	CheckedGeneration string `json:"checkedGeneration"`
	CheckedRevision   *int   `json:"checkedRevision"`
}

// callCheck 对单个插件执行一次定向检查咨询. 与 callVeto 的关键差异:
// 异常绝不 fail-open —— 每个异常路径按 timeout / unavailable 分类返回,
// 由 hosted 流水线决定 waiting / deny 语义.
func (p *Plugin) callCheck(ctx context.Context, body []byte) bean.OperationVerdict {
	// 共享 deadline 由调用方的 ctx 承载; 这里再按该插件 manifest 的
	// timeoutMs 收敛单次调用上限 (契约: further capped by each plugin's
	// manifest timeoutMs).
	ctx, cancel := context.WithTimeout(ctx, p.cappedTimeout(p.hub.admissionTimeout()))
	defer cancel()
	unavailable := func(err error, what string) bean.OperationVerdict {
		log.Warnf("[Plugin]", "{0}: room.operation.check unavailable: {1}", p.entry.Name, err)
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: what}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.eventURL(EventRoomOperationCheck), bytes.NewReader(body))
	if err != nil {
		return unavailable(err, "request build failed")
	}
	req.Header.Set("Content-Type", "application/json")
	signRequest(req, p.secrets[0], body)

	resp, err := p.hub.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.retries.Add(1)
			return bean.OperationVerdict{Class: bean.VerdictTimeout, Reason: "check deadline exceeded"}
		}
		return unavailable(err, "check unreachable")
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return unavailable(err, "response read failed")
	}
	if len(respBody) > maxResponseBytes {
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "response too large"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "bad status"}
	}
	if err := verifyResponse(p.secrets, resp, respBody); err != nil {
		// 验签失败单独分列到日志, receipt 分类归入 unavailable
		log.Warnf("[Plugin]", "{0}: room.operation.check signature rejected: {1}", p.entry.Name, err)
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "signature rejected"}
	}

	verdict, err := parseCheckVerdict(respBody)
	if err != nil {
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "verdict parse failed"}
	}
	if verdict.Class == bean.VerdictDeny {
		p.denied.Add(1)
	}
	return verdict
}

// parseCheckVerdict 解析并分类一条 room.operation.check 应答 (签名校验之外).
// 畸形/缺字段/无可读理由的 deny 都归入 unavailable —— required 检查据此
// 按"无 verdict"处理 (fail-closed 停在 waiting).
func parseCheckVerdict(respBody []byte) (bean.OperationVerdict, error) {
	verdict := checkVerdictResponse{}
	if err := jsonUnmarshal(respBody, &verdict); err != nil {
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "malformed verdict"}, err
	}
	if verdict.Allowed == nil || verdict.CheckedGeneration == "" || verdict.CheckedRevision == nil {
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "incomplete verdict"}, errors.New("incomplete verdict")
	}
	out := bean.OperationVerdict{
		CheckedGeneration: verdict.CheckedGeneration,
		CheckedRevision:   *verdict.CheckedRevision,
	}
	if *verdict.Allowed {
		out.Class = bean.VerdictAllow
		return out, nil
	}
	reason := sanitizeReason(verdict.Reason)
	if reason == "" {
		// 契约: 无可读理由的 deny 视为畸形 (required 检查按无 verdict 处理)
		return bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "deny without reason"}, errors.New("deny without reason")
	}
	out.Class = bean.VerdictDeny
	out.Reason = reason
	return out, nil
}

// classifyCheckVerdict 把插件回显的绑定与 proposal 对照, 不符即 stale.
func classifyCheckVerdict(verdict bean.OperationVerdict, in bean.OperationCheckInput) bean.OperationVerdict {
	if verdict.Class != bean.VerdictAllow && verdict.Class != bean.VerdictDeny {
		return verdict
	}
	if verdict.CheckedGeneration != in.Generation || verdict.CheckedRevision != in.Revision {
		return bean.OperationVerdict{Class: bean.VerdictStale, Reason: "verdict binding does not match proposal"}
	}
	return verdict
}

// pluginLabelID 返回检查标签使用的插件标识: manifest id 优先, 回退条目名.
func pluginLabelID(p *Plugin) string {
	if m := p.getManifest(); m != nil && m.ID != "" {
		return m.ID
	}
	return p.entry.Name
}

// findCheckPlugin 按条目名或 manifest id 定位检查插件 (精确匹配).
func (h *Hub) findCheckPlugin(selector string) *Plugin {
	for _, p := range h.plugins {
		if p.disabled {
			continue
		}
		if p.entry.Name == selector || pluginLabelID(p) == selector {
			return p
		}
	}
	return nil
}

// PolicyChecks 返回 policyVersion 绑定的有序检查列表 (未配置 = 零检查).
func (h *Hub) PolicyChecks(policyVersion string) []bean.PolicyCheck {
	return h.cfg.CompetitionPolicies[policyVersion]
}

// OperationCheckTimeout 返回整条检查决策的共享 deadline 预算.
//
// 契约 (avalon-plugin-v1 v1.4.0): "One bounded deadline (admissionTimeoutMs,
// further capped by each plugin's manifest timeoutMs) is shared across the
// whole decision" —— 预算来自准入超时, 流水线由调用方 (internal/hosted) 用
// 同一 ctx 串联, 每检查至多一次.
func (h *Hub) OperationCheckTimeout() time.Duration { return h.admissionTimeout() }

// ConsultOperationCheck 执行一次定向 room.operation.check.
// 返回 (check 标签, 分类 verdict): 标签形如 `<pluginId>:room.operation.check@1`;
// 插件不存在/未协商该事件时返回 unavailable verdict (fail-closed 语义由
// 调用方按 required 标志决定). ctx 为整条流水线的共享 deadline.
func (h *Hub) ConsultOperationCheck(ctx context.Context, in bean.OperationCheckInput) (string, bean.OperationVerdict) {
	label := func(id string) string { return id + ":" + EventRoomOperationCheck + "@1" }
	p := h.findCheckPlugin(in.PluginSelector)
	if p == nil {
		return label(in.PluginSelector), bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "check plugin unavailable"}
	}
	checkID := label(pluginLabelID(p))
	if !p.isReady() {
		return checkID, bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "plugin not ready"}
	}
	if _, ok := p.negotiatedFor(EventRoomOperationCheck); !ok {
		return checkID, bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "check not supported by plugin"}
	}
	_, body, err := OperationCheckBody(in)
	if err != nil {
		return checkID, bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "event build failed"}
	}
	return checkID, classifyCheckVerdict(p.callCheck(ctx, body), in)
}

// --- match.settled ---

// MatchSettledParticipant 结算载荷 participants 条目 (开赛冻结 starters).
type MatchSettledParticipant struct {
	ParticipantRef string `json:"participantRef"`
	Name           string `json:"name"`
	Team           int    `json:"team"`
	Seat           *int   `json:"seat"`
	Bot            bool   `json:"bot"`
}

// matchStatKV / matchStatEntry / matchSettledStats 保证 stats 的键序:
// 外层 participantRef 按 participants 顺序, 内层统计键按引擎惯例
// (kills/deaths/objectives 优先, 其余按键名排序). Go map 序列化会强制
// 字典序, 无法逐字节复现 fixture, 因此用切片 + 自定义 MarshalJSON;
// json.MarshalIndent 会对该输出重新缩进且保留顺序.
type matchStatKV struct {
	Key   string
	Value int
}

type matchStatEntry struct {
	ParticipantRef string
	Stats          []matchStatKV
}

type matchSettledStats []matchStatEntry

func (s matchSettledStats) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, entry := range s {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := json.Marshal(entry.ParticipantRef)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.WriteByte('{')
		for j, stat := range entry.Stats {
			if j > 0 {
				buf.WriteByte(',')
			}
			statKey, err := json.Marshal(stat.Key)
			if err != nil {
				return nil, err
			}
			buf.Write(statKey)
			buf.WriteByte(':')
			var value bytes.Buffer
			encoder := json.NewEncoder(&value)
			encoder.SetEscapeHTML(false)
			if err := encoder.Encode(stat.Value); err != nil {
				return nil, err
			}
			buf.WriteString(strings.TrimRight(value.String(), "\n"))
		}
		buf.WriteByte('}')
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// MatchSettledPayload 是 match.settled 的 match 段.
type MatchSettledPayload struct {
	MatchID               string                    `json:"matchId"`
	FixtureID             string                    `json:"fixtureId,omitempty"`
	RosterRevision        int                       `json:"rosterRevision,omitempty"`
	Outcome               string                    `json:"outcome"`
	TerminalReason        string                    `json:"terminalReason"`
	WinnerParticipantRefs []string                  `json:"winnerParticipantRefs"`
	Participants          []MatchSettledParticipant `json:"participants"`
	StartedAt             string                    `json:"startedAt"`
	EndedAt               string                    `json:"endedAt"`
	MapName               string                    `json:"mapName"`
	DurationSec           int                       `json:"durationSec,omitempty"`
	Stats                 matchSettledStats         `json:"stats,omitempty"`
}

type matchSettledEvent struct {
	EventID      string              `json:"eventId"`
	Event        string              `json:"event"`
	EventVersion int                 `json:"eventVersion"`
	OccurredAt   string              `json:"occurredAt"`
	Server       eventServer         `json:"server"`
	Room         competitionRoomRef  `json:"room"`
	Match        MatchSettledPayload `json:"match"`
}

// matchStatKeyOrder 是结算统计键的展示顺序 (fixture 惯例).
var matchStatKeyOrder = []string{"kills", "deaths", "objectives"}

// buildMatchSettledEvent 组装 match.settled 信封 (eventID/now 注入).
func buildMatchSettledEvent(st *HostedMatchState, payload MatchSettledPayload, eventID string, now time.Time) matchSettledEvent {
	if payload.Participants == nil {
		payload.Participants = []MatchSettledParticipant{}
	}
	if payload.WinnerParticipantRefs == nil {
		payload.WinnerParticipantRefs = []string{}
	}
	return matchSettledEvent{
		EventID:      eventID,
		Event:        EventMatchSettled,
		EventVersion: emitVersion,
		OccurredAt:   now.UTC().Format(time.RFC3339Nano),
		Server:       competitionServer(),
		Room:         newCompetitionRoomRef(st.RoomCode, st.Generation, st.Revision),
		Match:        payload,
	}
}

// HostedMatchState 是子进程内在开赛交接时绑定的比赛快照 (starters 冻结).
// settled 一旦置位不再变化: game.over 正常结算与关闭兜底只有一发 match.settled.
type HostedMatchState struct {
	mu sync.Mutex

	RoomCode       string
	Generation     string
	FixtureID      string
	RosterRevision int
	MatchID        string
	Revision       int // 开赛时冻结的房间 revision (match.settled room.revision)
	MapName        string
	Starters       []MatchSettledParticipant
	StartedAt      time.Time

	settled bool
	outcome string // 预设终局 (abandoned / forced_end → unknown)
	endAt   time.Time
}

// MarkAbandoned 标记"房被关闭/lease 丢失"路径: 后续结算 outcome=abandoned.
func (st *HostedMatchState) MarkAbandoned() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.settled && st.outcome == "" {
		st.outcome = "abandoned"
		st.endAt = time.Now()
	}
}

// MarkForcedEnd 标记"强制结束"路径: outcome=unknown (引擎结算不可信).
func (st *HostedMatchState) MarkForcedEnd() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.settled && st.outcome == "" {
		st.outcome = "forced_end"
		st.endAt = time.Now()
	}
}

// Settled 返回是否已发出 match.settled.
func (st *HostedMatchState) Settled() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.settled
}

// BindHostedMatch 由托管子进程在开赛交接 ack 前绑定比赛快照.
func (h *Hub) BindHostedMatch(st *HostedMatchState) {
	h.hostedMatch.Store(st)
}

// HostedMatch 返回当前绑定的比赛快照 (常规房为 nil).
func (h *Hub) HostedMatch() *HostedMatchState {
	return h.hostedMatch.Load()
}

// SettleHostedMatchFromGameOver 是 match.settled 的统一发射口: game.over
// 正常结算 (win/draw), 或强制结束/关闭路径 (unknown/abandoned, data 可为
// nil 或已由 Mark* 预设). 返回 enqueueDeliverSync 的落盘结果: false 表示
// deliver WAL 落盘失败 —— 调用方不得把"引擎交接已确认"视为完成, 应重试
// (settled 标志仅在持久化成功后置位).
func (h *Hub) SettleHostedMatchFromGameOver(data *event.GameOverData) bool {
	st := h.HostedMatch()
	if st == nil {
		return true
	}
	payload, ok := st.buildPayload(data)
	if !ok {
		return true // 已结算过, 幂等跳过
	}
	eventID := newEventID(time.Now())
	body, err := prettyEventBody(buildMatchSettledEvent(st, payload, eventID, time.Now()))
	if err != nil {
		log.Warnf("[Plugin]", "match.settled build failed: {0}", err)
		st.rollbackSettle()
		return false
	}
	if !h.enqueueDeliverSync(EventMatchSettled, eventID, body) {
		st.rollbackSettle()
		return false
	}
	return true
}

// buildPayload 计算终局并占位 settled; 落盘失败时调用方必须 rollbackSettle.
func (st *HostedMatchState) buildPayload(data *event.GameOverData) (MatchSettledPayload, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.settled {
		return MatchSettledPayload{}, false
	}
	st.settled = true
	endAt := st.endAt
	if endAt.IsZero() {
		endAt = time.Now()
	}
	payload := MatchSettledPayload{
		MatchID:        st.MatchID,
		FixtureID:      st.FixtureID,
		RosterRevision: st.RosterRevision,
		Participants:   st.Starters,
		StartedAt:      st.StartedAt.UTC().Format(time.RFC3339),
		EndedAt:        endAt.UTC().Format(time.RFC3339),
		// mapName 取开赛冻结值; 引擎结算带权威地图名时以其为准
		MapName: st.MapName,
	}
	switch st.outcome {
	case "abandoned":
		payload.Outcome = "abandoned"
		payload.TerminalReason = "room_closed"
	case "forced_end":
		payload.Outcome = "unknown"
		payload.TerminalReason = "forced_end"
	default:
		if data == nil {
			payload.Outcome = "unknown"
			payload.TerminalReason = "engine_settlement_unavailable"
			break
		}
		refs := st.winnerRefs(data.WinPlayerList)
		switch {
		case len(data.WinPlayerList) > 0 && len(data.WinPlayerList) < len(data.AllPlayerList):
			payload.Outcome = "win"
			payload.WinnerParticipantRefs = refs
		case len(data.WinPlayerList) == 0 || len(data.WinPlayerList) >= len(data.AllPlayerList):
			// 平局没有胜者名单 (引擎返回全员/空名单都按平局处理)
			payload.Outcome = "draw"
		}
		payload.TerminalReason = "completed"
		if data.MapName != "" {
			payload.MapName = data.MapName
		}
		payload.DurationSec = data.GameTime
		payload.Stats = buildMatchStats(st.Starters, data.PlayerData)
	}
	if payload.WinnerParticipantRefs == nil {
		payload.WinnerParticipantRefs = []string{}
	}
	return payload, true
}

// winnerRefs 把引擎胜者名单映射回 participantRef (按开赛冻结的 starters).
func (st *HostedMatchState) winnerRefs(winners []string) []string {
	byName := make(map[string]string, len(st.Starters))
	for _, starter := range st.Starters {
		if _, seen := byName[starter.Name]; !seen {
			byName[starter.Name] = starter.ParticipantRef
		}
	}
	refs := make([]string, 0, len(winners))
	for _, name := range winners {
		if ref, ok := byName[name]; ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func (st *HostedMatchState) rollbackSettle() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.settled = false
}

// buildMatchStats 按 participants 顺序生成 stats 键序 (fixture 惯例):
// 每人统计键按 kills/deaths/objectives 优先, 其余按键名排序保证确定性.
func buildMatchStats(starters []MatchSettledParticipant, playerData map[string]map[string]int) matchSettledStats {
	if len(playerData) == 0 {
		return nil
	}
	lookup := make(map[string]map[string]int, len(playerData))
	for _, name := range sortedKeys(playerData) {
		lookup[name] = playerData[name]
	}
	stats := make(matchSettledStats, 0, len(starters))
	for _, starter := range starters {
		entry, ok := lookup[starter.Name]
		if !ok {
			continue
		}
		var kvs []matchStatKV
		for _, key := range matchStatKeyOrder {
			if value, has := entry[key]; has {
				kvs = append(kvs, matchStatKV{Key: key, Value: value})
			}
		}
		var extras []string
		for key := range entry {
			if !containsString(matchStatKeyOrder, key) {
				extras = append(extras, key)
			}
		}
		sort.Strings(extras)
		for _, key := range extras {
			kvs = append(kvs, matchStatKV{Key: key, Value: entry[key]})
		}
		stats = append(stats, matchStatEntry{ParticipantRef: starter.ParticipantRef, Stats: kvs})
	}
	return stats
}

func sortedKeys(m map[string]map[string]int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
