// 竞赛托管房 (cascade-backend-v1 v1.11) 预留侧: hostKind、冻结竞赛快照、
// 在位租约与契约错误码.
//
// 设计纪律:
//   - hostKind 缺省 = player, 与 v1.10 行为逐字节一致 (新字段一律 omitempty,
//     玩家房回显不出现任何 v1.11 字段);
//   - service 房必须在预留时冻结竞赛快照 (fixtureId / rosterRevision /
//     policyVersion / participants), 校验失败是 400, 不启动子进程;
//   - policyVersion 决定操作流水线咨询哪些 room.operation.check, 房间生命周期
//     内不变 (换 policy = 换 generation = 换房).
package hosted

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/util/uid"
)

const (
	HostKindPlayer  = "player"
	HostKindService = "service"

	// DefaultLeaseSeconds 服务房在位租约默认时长 (契约 expiresAt 缺省 900s)
	DefaultLeaseSeconds = 900
	// MaxLeaseSeconds 单次续租上限 (契约 leaseSeconds maximum)
	MaxLeaseSeconds = 3600
	// minLeaseSeconds 续租下限
	minLeaseSeconds = 1

	// initialGrantVersion 授予服务方的宿主权限版本 (撤销/换代靠 generation)
	initialGrantVersion = 1
	// initialRevision 预留即冻结的房间版本, 每次被接受并应用的变更 +1
	initialRevision = 0
)

// defaultCheckBudget 操作检查接缝未接线时的共享 deadline, 与插件事件契约
// admissionTimeoutMs 缺省同值 (2500ms). 接缝缺失本身已使流水线 fail-closed,
// 这里只决定"多快给出 unavailable verdict".
const defaultCheckBudget = 2500 * time.Millisecond

// 契约错误码 (internal/net/gateway 直接映射进 {"code","message"} 信封)
const (
	// CodeInvalidParticipants 参赛名单不合法 (缺字段/重复/超员)
	CodeInvalidParticipants = "INVALID_PARTICIPANTS"
	// CodeInvalidOperation hostKind/竞赛块/操作类型不合法
	CodeInvalidOperation = "INVALID_OPERATION"
	// CodeGenerationMismatch 操作绑定的 generation 与当前房不一致
	CodeGenerationMismatch = "GENERATION_MISMATCH"
	// CodeGrantRevoked grantVersion 低于当前授权版本 (宿主权限已撤销/易主)
	CodeGrantRevoked = "GRANT_REVOKED"
	// CodeRevisionStale expectedRevision 低于当前房间 revision
	CodeRevisionStale = "REVISION_STALE"
	// CodeOperationIdConflict 同 operationId 携带不同内容重放
	CodeOperationIdConflict = "OPERATION_ID_CONFLICT"
	// CodeReservationNotFound 预留不存在或已回收
	CodeReservationNotFound = "RESERVATION_NOT_FOUND"
	// CodeOperationNotFound 操作回执不存在
	CodeOperationNotFound = "OPERATION_NOT_FOUND"
	// CodeInternalError 回执无法持久化等运营侧故障 (引擎未被调用)
	CodeInternalError = "INTERNAL_ERROR"
)

// APIError 携带契约错误码与可读原因, 由治理面直接呈现.
type APIError struct {
	Code    string
	Message string
}

func (e *APIError) Error() string { return e.Message }

// apiErr 构造带码错误
func apiErr(code, format string, args ...any) *APIError {
	return &APIError{Code: code, Message: strings.TrimSpace(fmt.Sprintf(format, args...))}
}

// ParticipantEcho GET 回显的参赛者条目 (joined = 是否已落位/入房).
type ParticipantEcho struct {
	ParticipantRef string `json:"participantRef"`
	Team           int    `json:"team"`
	Seat           *int   `json:"seat"`
	Joined         bool   `json:"joined"`
}

// CompetitionEcho GET 回显的冻结竞赛快照 (joined 状态随操作应用而变).
type CompetitionEcho struct {
	FixtureID      string            `json:"fixtureId"`
	RosterRevision int               `json:"rosterRevision"`
	PolicyVersion  string            `json:"policyVersion"`
	Participants   []ParticipantEcho `json:"participants"`
}

// ReserveRequest 预留输入 (v1.11 扩展 hostKind + competition).
type ReserveRequest struct {
	ManagedVisibility bool
	CreatorID         string
	RequestID         string
	NativeServerUUID  string
	RoutePeer         string
	HostKind          string
	Competition       *bean.HostedCompetition
}

// newGeneration 生成 "gen_" + 26 字符 ULID: 一个房代号生命周期内的每一代
// 预留唯一, 服务方据此识别"同址换房" (旧 generation 的一切在途操作作废).
func newGeneration() string { return uid.New("gen", time.Now()) }

// normalizeHostKind 校验并补齐 hostKind (缺省 player)
func normalizeHostKind(kind string) (string, error) {
	switch kind {
	case "":
		return HostKindPlayer, nil
	case HostKindPlayer:
		return HostKindPlayer, nil
	case HostKindService:
		return HostKindService, nil
	default:
		return "", apiErr(CodeInvalidOperation, "unknown hostKind %q", kind)
	}
}

// validateCompetition 校验预留时冻结的竞赛快照.
//
// 名单类问题 (participantRef/name/team 缺失、重复、超员) 归
// INVALID_PARTICIPANTS; 竞赛块结构本身与 hostKind 组合问题归
// INVALID_OPERATION. 两者都是 400, 且不启动子进程.
func validateCompetition(hostKind string, c *bean.HostedCompetition) error {
	if c == nil {
		if hostKind == HostKindService {
			return apiErr(CodeInvalidOperation, "hostKind service requires a competition block")
		}
		return nil
	}
	if hostKind != HostKindService {
		return apiErr(CodeInvalidOperation, "a competition block is only valid with hostKind service")
	}
	if !validID(c.FixtureID) {
		return apiErr(CodeInvalidOperation, "competition fixtureId must be a non-empty identifier of at most 128 characters")
	}
	if c.RosterRevision < 1 {
		return apiErr(CodeInvalidOperation, "competition rosterRevision must be at least 1")
	}
	if !validID(c.PolicyVersion) {
		return apiErr(CodeInvalidOperation, "competition policyVersion must be a non-empty identifier of at most 128 characters")
	}
	if c.MaxPlayers < 0 {
		return apiErr(CodeInvalidOperation, "competition maxPlayers must not be negative")
	}
	if len(c.Participants) == 0 {
		return apiErr(CodeInvalidParticipants, "competition participants must not be empty")
	}
	if c.MaxPlayers > 0 && c.MaxPlayers < len(c.Participants) {
		return apiErr(CodeInvalidParticipants, "competition maxPlayers %d is below the %d roster entries", c.MaxPlayers, len(c.Participants))
	}
	seen := make(map[string]bool, len(c.Participants))
	seats := make(map[string]bool, len(c.Participants))
	for i := range c.Participants {
		p := &c.Participants[i]
		if !validID(p.ParticipantRef) {
			return apiErr(CodeInvalidParticipants, "participant %d: participantRef must be a non-empty identifier of at most 128 characters", i)
		}
		if seen[p.ParticipantRef] {
			return apiErr(CodeInvalidParticipants, "duplicate participantRef %q", p.ParticipantRef)
		}
		seen[p.ParticipantRef] = true
		if strings.TrimSpace(p.Name) == "" {
			return apiErr(CodeInvalidParticipants, "participant %s: name is required", p.ParticipantRef)
		}
		if p.Seat != nil && *p.Seat < 0 {
			return apiErr(CodeInvalidParticipants, "participant %s: seat must not be negative", p.ParticipantRef)
		}
		if p.Seat != nil {
			key := itoa(p.Team) + ":" + itoa(*p.Seat)
			if seats[key] {
				return apiErr(CodeInvalidParticipants, "duplicate seat %s", key)
			}
			seats[key] = true
		}
	}
	return nil
}

// competitionEcho 生成 GET 回显快照; joined 取自条目状态表 (缺省未落位).
func competitionEcho(c *bean.HostedCompetition, joined map[string]bool) CompetitionEcho {
	out := CompetitionEcho{
		FixtureID:      c.FixtureID,
		RosterRevision: c.RosterRevision,
		PolicyVersion:  c.PolicyVersion,
		Participants:   make([]ParticipantEcho, 0, len(c.Participants)),
	}
	for _, p := range c.Participants {
		out.Participants = append(out.Participants, ParticipantEcho{
			ParticipantRef: p.ParticipantRef,
			Team:           p.Team,
			Seat:           p.Seat,
			Joined:         joined[p.ParticipantRef],
		})
	}
	return out
}

// leaseDeadline 计算续租后的到期时刻
func leaseDeadline(now time.Time, seconds int) time.Time {
	if seconds <= 0 {
		seconds = DefaultLeaseSeconds
	}
	if seconds > MaxLeaseSeconds {
		seconds = MaxLeaseSeconds
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

// itoa 座位冲突键用的整数格式化
func itoa(v int) string { return strconv.Itoa(v) }
