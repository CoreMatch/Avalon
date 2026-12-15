// 竞赛托管房操作流水线 (cascade-backend-v1 v1.11 / avalon-plugin-v1 v1.4.0).
//
// 一次类型化操作 = 绑定校验 → proposal → 按预留冻结 policyVersion 逐个咨询
// room.operation.check → 裁决 → 单次引擎迁移 → revision 确认 → 回执.
//
// 关键纪律:
//   - 绑定不符 (generation / grantVersion / expectedRevision / operationId 复用)
//     是 409, 绝不产生回执、绝不碰引擎 (契约 "Stale proposals are rejected
//     without side effects");
//   - required 检查没有 verdict (timeout / unavailable / stale) 时 fail-closed:
//     回执停在 waiting, 零引擎调用, 赛前房仍可编辑;
//   - 任一显式 deny 短路后续检查, 回执 denied 并携带净化后的理由;
//   - start 的 matchId 在咨询前分配并落账, 引擎调用后崩溃也能从回执回读到
//     同一个比赛身份 (GET 回执是不确定结果的唯一裁决口).
package hosted

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/util/uid"
)

// 回执状态 (契约 RoomOperationReceipt.status)
const (
	StatusPending  = "pending"
	StatusApplied  = "applied"
	StatusDenied   = "denied"
	StatusWaiting  = "waiting"
	StatusCanceled = "canceled"
	StatusConflict = "conflict"
)

// OperationTypeStart 是本运行时唯一落地的操作类型; 其余契约合法类型
// (setTeams / seatChange / settings / addAi / removeAi / close) 显式 400.
const OperationTypeStart = "start"

// OperationRequest 一次类型化操作的输入 (契约 RoomOperationRequest).
type OperationRequest struct {
	OperationID      string          `json:"operationId"`
	Generation       string          `json:"generation"`
	GrantVersion     int             `json:"grantVersion"`
	ExpectedRevision int             `json:"expectedRevision"`
	Type             string          `json:"type"`
	Args             json.RawMessage `json:"args,omitempty"`
}

// VerdictEntry 是回执里的单条检查记账 (契约 verdicts 项).
type VerdictEntry struct {
	Check  string `json:"check"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
}

// Receipt 一条操作的权威回执. 字段声明顺序即契约要求顺序
// (operationId, generation, status, reason, newRevision, matchId,
// verdicts, createdAt, updatedAt).
type Receipt struct {
	OperationID string         `json:"operationId"`
	Generation  string         `json:"generation"`
	Status      string         `json:"status"`
	Reason      string         `json:"reason,omitempty"`
	NewRevision int            `json:"newRevision,omitempty"`
	MatchID     string         `json:"matchId,omitempty"`
	Verdicts    []VerdictEntry `json:"verdicts,omitempty"`
	CreatedAt   time.Time      `json:"createdAt"`
	UpdatedAt   time.Time      `json:"updatedAt"`
}

// StartSpec 开赛交接的输入 (父 → 子). Starters 为冻结名单, 由子进程绑定成
// match.settled 的 participants 快照.
type StartSpec struct {
	ReservationID  string                              `json:"reservationId"`
	ControlURL     string                              `json:"-"`
	Generation     string                              `json:"generation"`
	MatchID        string                              `json:"matchId"`
	FixtureID      string                              `json:"fixtureId"`
	RosterRevision int                                 `json:"rosterRevision"`
	Revision       int                                 `json:"revision"`
	MapName        string                              `json:"mapName,omitempty"`
	StartedAt      time.Time                           `json:"startedAt"`
	Starters       []bean.HostedCompetitionParticipant `json:"starters"`
}

// CheckConsult 定向咨询一个 room.operation.check; 返回检查标签
// ("<pluginId>:room.operation.check@1") 与分类 verdict.
type CheckConsult func(ctx context.Context, in bean.OperationCheckInput) (string, bean.OperationVerdict)

// PolicyResolver 解析 policyVersion 绑定的有序检查列表.
type PolicyResolver func(policyVersion string) []bean.PolicyCheck

// BudgetFunc 返回整条检查决策共享的 deadline.
type BudgetFunc func() time.Duration

// EngineStart 执行一次引擎迁移 (开赛).
type EngineStart func(ctx context.Context, spec StartSpec) error

// ReceiptLedger 持久化回执 (先落盘再对外应答); 返回错误即操作以 500 结束,
// 引擎未被调用.
type ReceiptLedger func(reservationID string, receipt *Receipt) error

// OperationHooks 操作流水线的注入接缝 (hosted 不导入 plugin, 由启动链接线).
type OperationHooks struct {
	Consult CheckConsult
	Policy  PolicyResolver
	Budget  BudgetFunc
	Start   EngineStart
	Ledger  ReceiptLedger
}

// newMatchID 比赛身份: "m_" + 26 字符 ULID, 一次比赛唯一, 计分幂等键.
func newMatchID() string { return uid.New("m", time.Now()) }

// verdictResult 把 verdict 分类映射到契约 result 枚举词.
func verdictResult(class bean.OperationVerdictClass) string {
	switch class {
	case bean.VerdictAllow:
		return "allow"
	case bean.VerdictDeny:
		return "deny"
	case bean.VerdictTimeout:
		return "timeout"
	case bean.VerdictStale:
		return "stale"
	default:
		return "unavailable"
	}
}

// canonicalDigest 计算请求的归一化摘要: 幂等判据是"字节等价重放",
// 因此只归一化 JSON 语法差异 (键序/空白), 不改动值.
func canonicalDigest(req OperationRequest) string {
	args := canonicalJSON(req.Args)
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s\n%s\n%d\n%d\n%s\n%s", req.OperationID, req.Generation,
		req.GrantVersion, req.ExpectedRevision, req.Type, args)
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

// canonicalJSON 递归重排对象键序并压缩空白; 非对象输入原样规范化.
func canonicalJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "null"
	}
	var value any
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return string(trimmed)
	}
	var buf bytes.Buffer
	writeCanonical(&buf, value)
	return buf.String()
}

func writeCanonical(buf *bytes.Buffer, value any) {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			keyJSON, err := json.Marshal(key)
			if err != nil {
				keyJSON = []byte(`""`)
			}
			buf.Write(keyJSON)
			buf.WriteByte(':')
			writeCanonical(buf, typed[key])
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, item := range typed {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonical(buf, item)
		}
		buf.WriteByte(']')
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			buf.WriteString("null")
			return
		}
		buf.Write(encoded)
	}
}

// sanitizeReason 控制回执理由的长度与噪声 (回执会原样呈现给服务方).
func sanitizeReason(reason string) string {
	cleaned := strings.Join(strings.Fields(reason), " ")
	if len(cleaned) > 512 {
		cleaned = cleaned[:512]
	}
	return cleaned
}

// checkLabelPlugin 从检查标签取插件段 (waiting 理由的可读性需要它).
func checkLabelPlugin(check string) string {
	if idx := strings.Index(check, ":"); idx > 0 {
		return check[:idx]
	}
	return check
}

// Submit 处理一次操作请求: 绑定校验、幂等重放、检查流水线、引擎迁移与回执.
//
// 返回 error 时是 *APIError (HTTP 4xx/5xx, 无副作用); 返回 Receipt 时状态
// 已是终局或明确为 waiting/canceled 的可重试终局.
func (m *Manager) Submit(ctx context.Context, id string, req OperationRequest) (Receipt, error) {
	m.mu.Lock()
	item := m.entries[id]
	m.mu.Unlock()
	if item == nil || item.hostKind != HostKindService {
		return Receipt{}, apiErr(CodeReservationNotFound, "hosted competition reservation %q not found", id)
	}
	if req.Type != OperationTypeStart {
		return Receipt{}, apiErr(CodeInvalidOperation, "operation type %q is not supported by this runtime yet", req.Type)
	}
	item.opMu.Lock()
	defer item.opMu.Unlock()

	digest := canonicalDigest(req)
	if prior := item.receipts[req.OperationID]; prior != nil {
		if item.digests[req.OperationID] != digest {
			return Receipt{}, apiErr(CodeOperationIdConflict,
				"operation id %q was already submitted with different arguments", req.OperationID)
		}
		return *prior, nil
	}
	if req.Generation != item.generation {
		return Receipt{}, apiErr(CodeGenerationMismatch,
			"operation is bound to generation %q but the room is generation %q", req.Generation, item.generation)
	}
	if req.GrantVersion < item.grant {
		return Receipt{}, apiErr(CodeGrantRevoked,
			"grant version %d has been revoked; current grant is %d", req.GrantVersion, item.grant)
	}
	if req.ExpectedRevision < item.revision {
		return Receipt{}, apiErr(CodeRevisionStale,
			"expected revision %d is below current room revision %d", req.ExpectedRevision, item.revision)
	}
	m.mu.Lock()
	state := item.view.State
	m.mu.Unlock()
	if state != "ready" && state != "active" {
		return Receipt{}, apiErr(CodeInvalidOperation, "room is %s and cannot accept operations", state)
	}

	now := m.now()
	receipt := &Receipt{OperationID: req.OperationID, Generation: req.Generation, Status: StatusPending,
		CreatedAt: now.UTC().Truncate(time.Second), UpdatedAt: now.UTC().Truncate(time.Second)}
	// start 的比赛身份在咨询前分配并落账: 引擎调用后崩溃也可从回执回读.
	receipt.MatchID = newMatchID()
	if err := m.persistReceipt(id, receipt); err != nil {
		return Receipt{}, apiErr(CodeInternalError, "operation receipt could not be recorded: %v", err)
	}
	item.receipts[req.OperationID] = receipt
	item.digests[req.OperationID] = digest

	m.runOperation(ctx, id, item, req, receipt)
	return *receipt, nil
}

// runOperation 流水线主体 (调用方持有 item.opMu).
func (m *Manager) runOperation(ctx context.Context, id string, item *entry, req OperationRequest, receipt *Receipt) {
	revision := item.revision
	checks := m.policyChecks(item.competition.PolicyVersion)
	if len(checks) == 0 {
		// 竞赛房的 policy 必须绑定至少一个检查; 解析不出检查 (未接线/未知版本)
		// 时 fail-closed —— 绝不"无检查即放行"引擎迁移.
		m.finish(id, receipt, StatusWaiting,
			fmt.Sprintf("policy version %q binds no enabled operation checks", item.competition.PolicyVersion), 0)
		return
	}
	in := bean.OperationCheckInput{
		RoomCode:    item.view.ID,
		Generation:  item.generation,
		Revision:    revision,
		OperationID: req.OperationID,
		OpType:      req.Type,
		Args:        argsOrEmpty(req.Args),
		Fixture:     item.competition,
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := m.checkBudget()
	checkCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	var gap *VerdictEntry
	for _, check := range checks {
		if checkCtx.Err() != nil {
			// 共享 deadline 已耗尽: 剩余检查一律按无 verdict 记账, 绝不重发
			if gap == nil {
				gap = &VerdictEntry{Check: checkLabel(check.Plugin), Result: verdictResult(bean.VerdictTimeout),
					Reason: "check deadline exhausted before this check"}
			}
			receipt.Verdicts = append(receipt.Verdicts, VerdictEntry{
				Check: checkLabel(check.Plugin), Result: verdictResult(bean.VerdictTimeout), Reason: "shared decision deadline exhausted"})
			continue
		}
		in.PluginSelector = check.Plugin
		label, verdict := m.consultCheck(checkCtx, in)
		if label == "" {
			label = checkLabel(check.Plugin)
		}
		entry := VerdictEntry{Check: label, Result: verdictResult(verdict.Class)}
		if verdict.Reason != "" && verdict.Class != bean.VerdictAllow {
			entry.Reason = sanitizeReason(verdict.Reason)
		}
		// 契约: 每检查 at-most-once, 按策略顺序, 首个 deny 短路
		receipt.Verdicts = append(receipt.Verdicts, entry)
		switch verdict.Class {
		case bean.VerdictDeny:
			m.finish(id, receipt, StatusDenied, entry.Reason, 0)
			return
		case bean.VerdictAllow:
		default:
			// timeout / unavailable / stale: verdict 无效, 不产生引擎调用
			if check.Required && gap == nil {
				gap = &VerdictEntry{Check: label, Result: entry.Result, Reason: entry.Reason}
			}
		}
	}
	if gap != nil {
		m.finish(id, receipt, StatusWaiting, fmt.Sprintf("required check %s has no verdict (%s)",
			checkLabelPlugin(gap.Check), gap.Result), 0)
		return
	}

	// 引擎迁移: 开赛身份 + 冻结名单绑定到子进程 (先持久化回执, 再调引擎).
	if item.started {
		m.finish(id, receipt, StatusConflict, "a match has already started in this room", 0)
		return
	}
	spec := StartSpec{ReservationID: id, Generation: item.generation, MatchID: receipt.MatchID,
		Revision: revision, MapName: startMapName(req.Args), StartedAt: m.now().UTC()}
	if item.competition != nil {
		spec.FixtureID = item.competition.FixtureID
		spec.RosterRevision = item.competition.RosterRevision
		spec.Starters = item.competition.Participants
	}
	m.mu.Lock()
	if room := item.view.Room; room != nil {
		spec.ControlURL = room.ControlURL
	}
	m.mu.Unlock()

	if err := m.startMatch(ctx, spec); err != nil {
		// 引擎结果不确定: matchId 已落账, 回执留在 waiting 供 GET 裁决
		m.finish(id, receipt, StatusWaiting, fmt.Sprintf("engine transition failed: %v", sanitizeReason(err.Error())), 0)
		return
	}
	item.revision = revision + 1
	item.started = true
	item.matchID = receipt.MatchID
	for _, participant := range item.competition.Participants {
		if participant.Bot {
			item.joined[participant.ParticipantRef] = true
		}
	}
	m.mu.Lock()
	m.applyCompetition(item)
	m.mu.Unlock()
	m.finish(id, receipt, StatusApplied, "", item.revision)
}

// finish 落终局状态并写账 (先持久化再应答).
func (m *Manager) finish(id string, receipt *Receipt, status, reason string, newRevision int) {
	receipt.Status = status
	receipt.Reason = reason
	receipt.NewRevision = newRevision
	receipt.UpdatedAt = m.now().UTC().Truncate(time.Second)
	if err := m.persistReceipt(id, receipt); err != nil {
		receipt.Status = StatusWaiting
		receipt.Reason = "receipt ledger write failed: " + sanitizeReason(err.Error())
	}
}

// argsOrEmpty 保证 proposal 段永远是合法 JSON 对象文本.
func argsOrEmpty(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("{}")
	}
	return raw
}

// startMapName 取 start 提议里的地图名 (可选).
func startMapName(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var args struct {
		Map string `json:"map"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return ""
	}
	return args.Map
}

// checkLabel 兜底检查标签 (插件未应答时的记账口径仍保持契约形状).
func checkLabel(plugin string) string {
	return plugin + ":" + "room.operation.check@1"
}
