package bean

// 竞赛托管房的共享类型 (契约 cascade-backend-v1 v1.11 的 HostedCompetitionCreate
// 与 avalon-plugin-v1 v1.4.0 的 room.operation.check / match.settled 载荷形状).
// 放在 bean 里让 hosted (预留与操作流水线)、plugin (事件载荷与咨询)、gateway
// (HTTP 路由) 三方共用同一序列化形状, 避免导入成环.

// HostedCompetition 是预留时冻结的竞赛房快照 (服务托管房专用).
type HostedCompetition struct {
	FixtureID      string                         `json:"fixtureId"`
	RosterRevision int                            `json:"rosterRevision"`
	PolicyVersion  string                         `json:"policyVersion"`
	MaxPlayers     int                            `json:"maxPlayers,omitempty"`
	Generation     string                         `json:"generation,omitempty"`
	Participants   []HostedCompetitionParticipant `json:"participants"`
}

// HostedCompetitionParticipant 名单条目; seat/accountRef 为 null 时指针为 nil.
type HostedCompetitionParticipant struct {
	ParticipantRef string  `json:"participantRef"`
	Name           string  `json:"name"`
	AccountRef     *string `json:"accountRef,omitempty"`
	Team           int     `json:"team"`
	Seat           *int    `json:"seat,omitempty"`
	Bot            bool    `json:"bot,omitempty"`
}

// PolicyCheck 是一条 room.operation.check 检查配置 (插件条目名, 是否必需).
type PolicyCheck struct {
	Plugin   string `json:"plugin"`
	Required bool   `json:"required"`
}

// OperationCheckInput 是 hosted 流水线向插件 hub 发起一次定向咨询的入参.
type OperationCheckInput struct {
	// PluginSelector 匹配插件条目名或 manifest id.
	PluginSelector string
	// 房间与操作上下文 (信封逐字节契约所需)
	RoomCode    string
	Generation  string
	Revision    int
	OperationID string
	OpType      string
	ActorID     string
	// Args 为操作提议的原始 JSON (保留键序, 逐字节回显进 proposal)
	Args    []byte
	Fixture *HostedCompetition
}

// OperationVerdictClass 是咨询结果的分类.
type OperationVerdictClass int

const (
	// VerdictAllow 显式放行
	VerdictAllow OperationVerdictClass = iota
	// VerdictDeny 显式拒绝 (带可读理由)
	VerdictDeny
	// VerdictTimeout 咨询超时 (共享 deadline 耗尽)
	VerdictTimeout
	// VerdictUnavailable 插件未就绪/不可达/应答畸形/验签失败
	VerdictUnavailable
	// VerdictStale verdict 携带的 checkedGeneration/checkedRevision 与 proposal 不符
	VerdictStale
)

// OperationVerdict 是单个检查的分类结论.
type OperationVerdict struct {
	Class  OperationVerdictClass
	Reason string
	// CheckedGeneration/CheckedRevision 为插件回显的绑定 (可为空/0)
	CheckedGeneration string
	CheckedRevision   int
}
