package external

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/CoreMatch/Avalon/internal/game"
)

// ProtocolVersion 线协议版本
//
// helper 与 Go 侧各有一份; 握手时不一致就直接失败, 不做"尽力兼容".
// 升级协议时递增这个值, 旧 helper 会得到明确错误而不是静默错位.
//
// v2 相对 v1 的变化:
//   - 引入统一的消息信封 (type 判别), 响应与主动消息可以在同一条流上共存.
//   - 房间 ID / 连接 ID 成为一等维度 (一 helper 多房间).
//   - 游戏包负载走 Base64, 保留二进制安全.
//   - 增加玩家档案、聊天与命令转发、致命错误三类主动消息.
//   - 每一条消息都带世代号 (gen), 用于识别"上一代 helper 迟到的消息".
//
// v3 相对 v2 的变化:
//   - room.start 新增可选字段 mapType ("CustomMap"/"SavedGames"; 缺省即默认地图)
//     与 mapFile (非默认地图的文件名, 含后缀), 让 helper 引擎桥装载自定义地图.
//   - 版本号本身是兼容闸门: 新旧两侧握手时版本不一致直接失败,
//     避免旧 helper 把自定义地图请求静默当成默认地图处理.
//
// v4 相对 v3 的变化 (地图分发):
//   - room.start 在非默认地图时新增 mapSha256 / mapSize 内容清单字段:
//     引擎开局会把地图文件随 START_GAME 流送给客户端 (官方内置通道),
//     helper 在流送前按清单复核盘上字节, 同名不同内容不当作已有,
//     缺失或不符以类型化错误 ("map file missing: X" /
//     "map content mismatch: X (...)") 拒绝开局.
//   - 版本闸门同 v3: 握手不一致直接失败, 不做静默降级 —— 旧 helper
//     收不到清单字段会把带哈希校验的请求当普通请求处理, 必须显式拒绝.
//
// v5 相对 v4 的变化 (等待室系统主机, Game-Session-Extensions-v1):
//   - hello 协商 capabilities; helper 宣告 waiting_room_host_v1.
//   - room.create 携带房间世代 generation; helper 按世代匹配等待室配置.
//   - 新增操作 room.waitingHost: 由 Avalon 显式下发 role/generation/label,
//     helper 在匹配世代时生成 waiting-state TEAM_LIST 的 synthetic 主机行,
//     并在应答 native_row 与 waiting.host 事件中报告原生行是否存在.
//   - 严格版本闸门: 旧 v4 helper 握手直接失败, Avalon 与 helper 必须作为
//     兼容集合一起升级.
//
// 线格式: 每行一条 JSON, LF 结尾, UTF-8.
//
//	Go -> helper (请求):
//	  {"v":5,"id":1,"op":"room.start","room":"r1","map":"...","gen":1}
//
//	helper -> Go (应答/主动消息):
//	  {"v":5,"type":"response","id":1,"ok":true,"running":true,"players":3,"gen":1}
//	  {"v":5,"type":"packet","room":"r1","conn":"c1","ptype":115,"data":"<base64>","gen":1}
//	  {"v":5,"type":"event","event":"chat","room":"r1","data":{...},"gen":1}
//	  {"v":5,"type":"fatal","error":"...","gen":1}
//
// 包负载编码: 标准 Base64 (RFC 4648, 带填充), 与 java.util.Base64.getEncoder() 一致.
//
// 世代号 (gen) 规则:
//
//	Go 侧每次拉起一个 helper 进程就递增一次世代号, 从 1 开始.
//	helper 在握手 (hello) 时学到自己的世代号, 此后每一条消息都回带它.
//	Go 侧收到世代号不等于当前世代的消息一律丢弃 —— 上一代 helper 在管道里
//	迟到的包如果混进来, 会被发给新一轮对局的客户端, 表现为"客户端莫名乱动".
const ProtocolVersion = 5

// CapabilityWaitingRoomHostV1 是 v5 握手的等待室系统主机呈现能力.
const CapabilityWaitingRoomHostV1 = "waiting_room_host_v1"

// 等待室 host 角色 (room.waitingHost 的 role 字段).
const (
	RoleWaitingRoomHost = "waiting_room_host"
	RoleOrdinary        = "ordinary"
)

// 消息类型 (helper -> Go)
const (
	// MsgResponse 对某次请求的应答, 用 ID 与请求对齐
	MsgResponse = "response"
	// MsgPacket 游戏引擎产生、需要转发给客户端的游戏包
	MsgPacket = "packet"
	// MsgEvent 玩家档案 / 聊天 / 命令 / 房间状态等事件
	MsgEvent = "event"
	// MsgFatal helper 或其子进程的致命错误
	MsgFatal = "fatal"
)

// 操作名 (Go -> helper)
const (
	// OpHello 握手: 校验协议版本, 返回 helper 状态
	OpHello = "hello"
	// OpRoomCreate 创建一个房间 (对应一个独立 ClassLoader 与游戏引擎实例)
	//
	// 幂等: 对已存在的房间再次创建必须返回 OK 并保持原房间.
	// Go 侧按世代跟踪房间避免重复创建, 但 helper 崩溃重启等时序下
	// 仍可能收到重复创建, 拒绝会导致开局链路整体失败.
	OpRoomCreate = "room.create"
	// OpRoomDestroy 销毁一个房间
	OpRoomDestroy = "room.destroy"
	// OpRoomStart 开局 (对应 ServerRoom.roomStartGame)
	OpRoomStart = "room.start"
	// OpRoomStop 结束当前局 (对应 ServerRoom.gr)
	OpRoomStop = "room.stop"
	// OpRoomStatus 查询房间运行状态与人数
	OpRoomStatus = "room.status"
	// OpConnOpen 登记一条新的客户端连接
	OpConnOpen = "conn.open"
	// OpConnClose 关闭一条客户端连接
	OpConnClose = "conn.close"
	// OpConnRemoteHost projects the room host grant into the native UI.
	OpConnRemoteHost = "conn.remoteHost"
	OpConnHostedSeat = "conn.hostedSeat"
	// OpRoomWaitingHost 配置等待室系统主机呈现 (v5): role/generation/label.
	OpRoomWaitingHost = "room.waitingHost"
	// OpConnPacket 把客户端发来的游戏包转给游戏引擎
	OpConnPacket = "conn.packet"
)

// 扩展操作名 (Go -> helper), v2-ext.
//
// 有意修正（作者已批准，2026-11-04）: 上游这些能力直接调用进程内的引擎对象,
// Go 版引擎在 helper 内, 经本组扩展操作完成 (DECISIONS D-9).
//
// 向后兼容: 信封与线格式和 v2 完全一致 (ProtocolVersion 不变), 只是新增操作名
// 与应答字段. 只实现 v2 的 helper 收到这些操作时应回
// {"ok":false,"error":"unsupported"}, Go 侧降级为空操作并记日志, 不 panic 不断连.
const (
	// OpRoomAddAI 让引擎生成一个 AI (对应 gameScriptMultiPlayer.addAi)
	OpRoomAddAI = "room.addai"
	// OpRoomSync 引擎全量同步 (对应 gameLinkFunction.allPlayerSync)
	OpRoomSync = "room.sync"
	// OpRoomRemovePlayer 按位置移除引擎内的玩家 (AI 移除,
	// 对应 AiPlayer.kickPlayer 里的 playerPrivateData.removePlayer)
	OpRoomRemovePlayer = "room.removeplayer"
	// OpGameResult 查询结算数据 (对应 gameHessData.getGameOverData);
	// 应答的 result 字段缺失表示尚未分出胜负 (上游返回 null)
	OpGameResult = "game.result"
	// OpRoomSettings 把房间设置写入引擎 gameLinkServerData (Cascade 门面,
	// 对应上游 ClientCommands 的 credits/nukes/fog/sharedcontrol/
	// startingunits/income/maxunits; DECISIONS D-20)
	OpRoomSettings       = "room.settings"
	OpRoomHostedSettings = "room.hostedSettings"
)

// UnsupportedError 是 v2-only helper 对扩展操作的标准拒绝文案.
//
// 协议约定 (见 docs/HELPER-PROTOCOL.md 扩展章节): helper 不支持某个扩展操作时,
// 应答 {"ok":false,"error":"unsupported"}; Go 侧在 errorf 里把它归一成
// game.ErrUnsupported, 调用方据此降级.
const UnsupportedError = "unsupported"

// 事件名 (helper -> Go, 出现在 MsgEvent 的 event 字段)
const (
	// EventPlayerJoin 玩家进入房间
	EventPlayerJoin = "player.join"
	// EventPlayerLeave 玩家离开房间
	EventPlayerLeave = "player.leave"
	// EventPlayerUpdate 玩家档案变化 (队伍 / 准备状态等)
	EventPlayerUpdate = "player.update"
	// EventChat 聊天消息
	EventChat = "chat"
	// EventCommand 游戏命令
	EventCommand = "command"
	// EventRoomStarted 房间开局
	EventRoomStarted = "room.started"
	// EventRoomStopped 房间结束本局
	EventRoomStopped = "room.stopped"
	// EventWaitingHost 等待室系统主机呈现状态 (v5, data 为 WaitingHostPayload)
	EventWaitingHost = "waiting.host"
)

// 协议层错误
var (
	// ErrProtocol 线协议本身出错: 非法 JSON / 版本不匹配 / id 不对应 / 空行
	ErrProtocol = errors.New("external: protocol error")
	// ErrNotRunning helper 进程已退出 (管道 EOF 或退出码非 0)
	ErrNotRunning = errors.New("external: helper process is not running")
)

// Request 是 Go -> helper 的一条消息 (一行 JSON)
type Request struct {
	// V 协议版本
	V int `json:"v"`
	// ID 请求序号, 与 Response.ID 对应; 由 Go 侧单调递增分配
	ID int64 `json:"id"`
	// Op 操作名
	Op string `json:"op"`
	// Gen 世代号, Go 侧在每次拉起新进程时递增
	//
	// 它的作用是让 helper 能识别"这条请求属于哪一代 helper":
	// 崩溃重启后旧连接上的包必须被丢弃, 否则会串到新一局的房间里.
	//
	// 世代号从 1 开始 (0 表示"还没建立"), 不使用 omitempty:
	// 协议里每一行都必须带着自己的世代号, 否则无法区分"旧进程残留的迟到消息".
	Gen uint64 `json:"gen"`

	// Room 房间 ID (一 helper 多房间下的主维度)
	Room string `json:"room,omitempty"`
	// Conn 连接 ID (房间内唯一)
	Conn string      `json:"conn,omitempty"`
	Host *bool       `json:"host,omitempty"`
	Seat *HostedSeat `json:"seat,omitempty"`

	// Capabilities hello 协商的能力列表 (v5)
	Capabilities []string `json:"capabilities,omitempty"`
	// Generation 房间世代 (v5, room.create / room.waitingHost)
	Generation string `json:"generation,omitempty"`
	// Role / Label 等待室系统主机配置 (v5, room.waitingHost)
	Role  string `json:"role,omitempty"`
	Label string `json:"label,omitempty"`

	// Map 对应 MatchConfig.MapName
	Map string `json:"map,omitempty"`
	// MapPlayer 对应 MatchConfig.MapPlayer
	MapPlayer string `json:"mapPlayer,omitempty"`
	// MapType 对应 MatchConfig.MapType ("CustomMap"/"SavedGames"; 空 = 默认地图)
	MapType string `json:"mapType,omitempty"`
	// MapFile 对应 MatchConfig.MapFile (非默认地图的文件名, 含后缀)
	MapFile string `json:"mapFile,omitempty"`
	// MapSHA256 对应 MatchConfig.MapSHA256 (协议 v4, 非默认地图必带):
	// 将被流送给客户端的地图字节的 SHA-256 (十六进制小写).
	// helper 在交给引擎前复核盘上文件, 同名不同内容不当作已有.
	MapSHA256 string `json:"mapSha256,omitempty"`
	// MapSize 对应 MatchConfig.MapSize (协议 v4, 非默认地图必带):
	// 地图字节数. 用指针区分"未提供"与 0 (0 不是合法地图大小,
	// 但清单语义下"缺失"必须可辨).
	MapSize *int64 `json:"mapSize,omitempty"`
	// MaxPlayer 对应 MatchConfig.MaxPlayer
	MaxPlayer int `json:"maxPlayer,omitempty"`

	// PType 游戏包类型号 (OpConnPacket 用)
	PType int `json:"ptype,omitempty"`
	// Data 游戏包负载, 标准 Base64 (OpConnPacket 用)
	Data string `json:"data,omitempty"`

	// Position 玩家在引擎内的位置 (OpRoomRemovePlayer 用, v2-ext).
	//
	// 用指针区分"未提供"与"位置 0": 位置从 0 开始, 0 是合法值,
	// 普通 int + omitempty 会把 0 吞掉.
	Position *int `json:"position,omitempty"`

	// Settings 引擎侧房间设置负载 (OpRoomSettings 用, v2-ext, D-20).
	Settings *SettingsPayload `json:"settings,omitempty"`
}

type HostedSeat struct {
	Target      *int `json:"target,omitempty"`
	Destination *int `json:"destination,omitempty"`
	Team        *int `json:"team,omitempty"`
}

// SettingsPayload 是 room.settings 的线上负载.
//
// 有意修正（作者已批准，2026-11-04）: 字段对应上游
// AbstractLinkGameServerData 的可写项 (DECISIONS D-20). 全部指针,
// 只写提供的字段; credits 传金额档, 由 helper 按上游映射表转引擎档位,
// disableNuke 为 nukes 的否定语义 (与契约字段名一致).
type SettingsPayload struct {
	DefaultMapFile string   `json:"defaultMapFile,omitempty"`
	AIDifficulty   *int32   `json:"aiDifficulty,omitempty"`
	RevealedMap    *bool    `json:"revealedMap,omitempty"`
	Credits        *int32   `json:"credits,omitempty"`
	Fog            *int32   `json:"fog,omitempty"`
	Income         *float32 `json:"income,omitempty"`
	DisableNuke    *bool    `json:"disableNuke,omitempty"`
	SharedControl  *bool    `json:"sharedControl,omitempty"`
	StartingUnits  *int32   `json:"startingUnits,omitempty"`
	MaxUnits       *int     `json:"maxUnits,omitempty"`
}

// Response 是 helper 对一次请求的应答 (一行 JSON)
type Response struct {
	// V 协议版本
	V int `json:"v"`
	// Type 固定为 MsgResponse
	Type string `json:"type"`
	// Gen helper 世代号, 回显请求里的值
	//
	// Go 侧用它把应答和"发这条请求时的那一代 helper"绑定:
	// 进程重启后, 旧管道里迟到的应答不会误配到新进程上.
	Gen uint64 `json:"gen"`
	// ID 对应 Request.ID
	ID int64 `json:"id"`
	// OK 操作是否成功
	OK bool `json:"ok"`
	// Error OK 为 false 时的原因, 原样透传给上层日志
	Error string `json:"error,omitempty"`

	// Running 仅 room.status 有效: 是否正在对局中
	Running bool `json:"running,omitempty"`
	// Players 仅 room.status 有效: 当前人数
	Players int `json:"players,omitempty"`
	// Rooms 仅 hello 有效: helper 当前持有的房间数
	Rooms int `json:"rooms,omitempty"`

	// Result 仅 game.result 有效 (v2-ext): 结算数据.
	// 缺失表示尚未分出胜负 (对应上游 getGameOverData 返回 null).
	Result *GameResult `json:"result,omitempty"`

	// AI 仅 room.addai 有效 (v2-ext 扩展): 引擎本次创建的 AI 档案.
	// 缺失表示引擎没有创建 AI (无空位).
	//
	// 有意修正（作者已批准，2026-11-04）: 上游 addAI 同步把引擎生成的 AI
	// 包装进 room.playerManage; Go 版引擎在 helper 内, 档案随本应答字段回传,
	// Go 侧据此登记入房 (DECISIONS D-9). 不走 player.join 事件: 引擎只为
	// 真实连接触发 PlayerJoinEvent, AI 没有对应事件可搭.
	AI *PlayerProfile `json:"ai,omitempty"`

	// Capabilities 仅 hello 有效 (v5): helper 支持的能力列表
	Capabilities []string `json:"capabilities,omitempty"`
	// NativeRow 仅 room.waitingHost 有效 (v5): 当前 TEAM_LIST 是否含原生主机行
	NativeRow *bool `json:"native_row,omitempty"`
}

// WaitingHostPayload 是 EventWaitingHost 的负载 (v5).
type WaitingHostPayload struct {
	Role       string `json:"role"`
	Generation string `json:"generation"`
	Label      string `json:"label"`
	NativeRow  bool   `json:"native_row"`
}

// GameResult 是 game.result 应答的结算数据负载 (v2-ext).
//
// 有意修正（作者已批准，2026-11-04）: 字段与上游
// gameHessData.getGameOverData() 返回的 GameOverData 一一对应
// (DECISIONS D-9); playerData 每个玩家的键值表固定六项, 与上游
// PrivateClassLinkPlayer 取的六个统计一致:
//
//	unitsKilled / buildingsKilled / experimentalsKilled
//	unitsLost / buildingsLost / experimentalsLost
type GameResult struct {
	// GameTime 对局时长 (秒), 对应 concurrentSecond - startTime
	GameTime int `json:"gameTime"`
	// AllPlayerList 全部玩家名, 对应 allPlayerList
	AllPlayerList []string `json:"allPlayerList"`
	// WinPlayerList 获胜方玩家名, 对应 winPlayerList
	WinPlayerList []string `json:"winPlayerList"`
	// MapName 地图名, 对应 mapName
	MapName string `json:"mapName"`
	// PlayerData 玩家名 -> 战绩键值表 (上列六项), 对应 playerData
	PlayerData map[string]map[string]int `json:"playerData"`
	// ReplayName 回放文件名, 对应 replayName
	ReplayName string `json:"replayName"`
}

// PacketMessage 是 helper 主动发来的游戏包 (一行 JSON)
type PacketMessage struct {
	// V 协议版本
	V int `json:"v"`
	// Type 固定为 MsgPacket
	Type string `json:"type"`
	// Gen helper 世代号
	Gen uint64 `json:"gen"`
	// Room 房间 ID
	Room string `json:"room"`
	// Conn 连接 ID: 该包要发给哪条客户端连接
	Conn string `json:"conn"`
	// PType 游戏包类型号
	PType int `json:"ptype"`
	// Data 游戏包负载, 标准 Base64
	Data string `json:"data"`
}

// EventMessage 是 helper 主动发来的事件 (一行 JSON)
type EventMessage struct {
	// V 协议版本
	V int `json:"v"`
	// Type 固定为 MsgEvent
	Type string `json:"type"`
	// Gen helper 世代号
	Gen uint64 `json:"gen"`
	// Event 事件名, 见 Event* 常量
	Event string `json:"event"`
	// Room 房间 ID
	Room string `json:"room,omitempty"`
	// Conn 关联的连接 ID (玩家事件有, 房间事件没有)
	Conn string `json:"conn,omitempty"`
	// Data 事件负载, 形状由事件名决定
	Data json.RawMessage `json:"data,omitempty"`
}

// FatalMessage 是 helper 报出的致命错误 (一行 JSON)
type FatalMessage struct {
	// V 协议版本
	V int `json:"v"`
	// Type 固定为 MsgFatal
	Type string `json:"type"`
	// Gen helper 世代号
	Gen uint64 `json:"gen"`
	// Error 错误描述
	Error string `json:"error"`
	// Room 出错时的房间 ID (如果有)
	Room string `json:"room,omitempty"`
}

// PlayerProfile 是 Go 侧镜像的玩家完整档案
//
// 里程碑 1 里 Java 仍是权威方, 但协议必须把这些字段完整转发出来,
// 否则 Go 侧永远只能显示一个空房间.
type PlayerProfile struct {
	// ID 玩家在游戏内的唯一标识
	ID string `json:"id"`
	// Name 玩家名字
	Name string `json:"name"`
	// Team 队伍号
	Team int `json:"team"`
	// Ready 是否已准备
	Ready bool `json:"ready"`
	// Host 是否是房主
	Host bool `json:"host"`
	// Bot 是否是电脑玩家
	Bot bool `json:"bot"`
	// Spectator 是否是观战者
	Spectator bool `json:"spectator"`

	// Position 引擎内玩家槽位 (0 基, v2-ext 扩展).
	//
	// 用指针区分"未提供"与"位置 0": 常规 player.* 事件不携带本字段
	// (v2 helper 也不知道槽位), room.addai 应答的 AI 档案携带它,
	// Go 侧用它设置 AI 的 index (room.removeplayer 按位置寻人).
	Position *int `json:"position,omitempty"`
}

// ChatPayload 是 EventChat 的负载
type ChatPayload struct {
	// Name 发言者名字
	Name string `json:"name"`
	// Text 发言内容
	Text string `json:"text"`
}

// CommandPayload 是 EventCommand 的负载
type CommandPayload struct {
	// Name 发起者名字
	Name string `json:"name"`
	// Text 命令原文
	Text string `json:"text"`
}

// header 是所有 helper -> Go 消息共有的判别头
type header struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	Gen  uint64 `json:"gen"`
}

// encodeRequest 把请求序列化成一行 (不含换行符)
//
// 必须关掉 HTML 转义: 地图名里完全可能出现 < > & (例如 "[z;p10] <team>"),
// 默认行为会把它们变成 之类的序列, helper 侧就收到了另一个字符串.
//
// 这里只能用 json.Encoder + SetEscapeHTML(false): json.Marshal 没有关掉的开关,
// 它恒定转义 HTML 字符; Encoder 会多写一个 '\n', 由调用方 trim 掉.
func encodeRequest(req *Request) (string, error) {
	if err := validateRequest(req); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		return "", fmt.Errorf("%w: encode request: %v", ErrProtocol, err)
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// validateRequest 校验请求自身的字段完整性
//
// 放在编码之前而不是让 helper 去拒绝, 是因为协议错位是"两侧版本不一致"的表现:
// helper 收到一个字段缺失的请求, 它没法区分"Go 版没发这个字段"和"Go 版发错了字段",
// 只能各自脑补. 在 Go 侧就把请求拦下来, 错误信息能直接指向发起方.
//
// 按操作校验必填字段:
//   - hello: 不带任何房间/连接字段
//   - room.*: 必须带 room
//   - conn.*: 必须带 room 与 conn
//   - conn.packet: 另外必须带 ptype
func validateRequest(req *Request) error {
	if req == nil {
		return fmt.Errorf("%w: nil request", ErrProtocol)
	}
	if req.V != ProtocolVersion {
		return fmt.Errorf("%w: request speaks protocol %d, Go side is %d", ErrProtocol, req.V, ProtocolVersion)
	}
	if req.ID <= 0 {
		return fmt.Errorf("%w: request id must be positive, got %d", ErrProtocol, req.ID)
	}
	if req.Gen == 0 {
		return fmt.Errorf("%w: request without generation", ErrProtocol)
	}

	switch req.Op {
	case OpHello:
		// 握手不带任何房间/连接字段: helper 收到一个带 room 的 hello 时
		// 无法判断对方是把房间参数塞错了地方, 还是协议版本不同.
		if req.Room != "" || req.Conn != "" {
			return fmt.Errorf("%w: hello must not carry room or conn", ErrProtocol)
		}
		return nil
	case OpRoomCreate, OpRoomDestroy, OpRoomStart, OpRoomStop, OpRoomStatus:
		if req.Room == "" {
			return fmt.Errorf("%w: %s without room", ErrProtocol, req.Op)
		}
		if req.Op == OpRoomStart && req.MapType != "" {
			// 协议 v4: 非默认地图必须携带内容清单 —— 引擎会把该文件随
			// START_GAME 流送给客户端, helper 按清单复核. 缺清单的请求
			// 在 Go 侧就拦下, 不让 helper 去猜.
			if req.MapFile == "" {
				return fmt.Errorf("%w: room.start with mapType but without mapFile", ErrProtocol)
			}
			if req.MapSHA256 == "" || req.MapSize == nil || *req.MapSize <= 0 {
				return fmt.Errorf("%w: room.start with mapType but without map manifest (mapSha256/mapSize)", ErrProtocol)
			}
		}
		return nil
	case OpRoomAddAI, OpRoomSync, OpGameResult, OpRoomSettings:
		// v2-ext 扩展操作: 与 room.* 同样必须带 room
		if req.Room == "" {
			return fmt.Errorf("%w: %s without room", ErrProtocol, req.Op)
		}
		return nil
	case OpRoomHostedSettings:
		if req.Room == "" || req.Settings == nil {
			return fmt.Errorf("%w: %s requires room and settings", ErrProtocol, req.Op)
		}
		return nil
	case OpRoomWaitingHost:
		if req.Room == "" {
			return fmt.Errorf("%w: %s without room", ErrProtocol, req.Op)
		}
		switch req.Role {
		case RoleWaitingRoomHost:
			if req.Generation == "" || req.Label == "" {
				return fmt.Errorf("%w: %s requires generation and label", ErrProtocol, req.Op)
			}
		case RoleOrdinary:
		default:
			return fmt.Errorf("%w: %s has invalid role %q", ErrProtocol, req.Op, req.Role)
		}
		return nil
	case OpRoomRemovePlayer:
		// v2-ext: room + position 缺一不可; 位置从 0 开始, 0 合法
		if req.Room == "" {
			return fmt.Errorf("%w: %s without room", ErrProtocol, req.Op)
		}
		if req.Position == nil || *req.Position < 0 {
			return fmt.Errorf("%w: %s without valid position", ErrProtocol, req.Op)
		}
		return nil
	case OpConnOpen, OpConnClose:
		if req.Room == "" {
			return fmt.Errorf("%w: %s without room", ErrProtocol, req.Op)
		}
		if req.Conn == "" {
			return fmt.Errorf("%w: %s without conn", ErrProtocol, req.Op)
		}
		return nil
	case OpConnRemoteHost:
		if req.Room == "" || req.Conn == "" || req.Host == nil {
			return fmt.Errorf("%w: %s requires room, conn and host", ErrProtocol, req.Op)
		}
		return nil
	case OpConnHostedSeat:
		if req.Room == "" || req.Conn == "" || req.Seat == nil || (req.Seat.Destination == nil && req.Seat.Team == nil) {
			return fmt.Errorf("%w: %s requires room, conn and a seat destination or team", ErrProtocol, req.Op)
		}
		return nil
	case OpConnPacket:
		if req.Room == "" {
			return fmt.Errorf("%w: %s without room", ErrProtocol, req.Op)
		}
		if req.Conn == "" {
			return fmt.Errorf("%w: %s without conn", ErrProtocol, req.Op)
		}
		if req.PType <= 0 {
			return fmt.Errorf("%w: %s without packet type", ErrProtocol, req.Op)
		}
		return nil
	case "":
		return fmt.Errorf("%w: request without op", ErrProtocol)
	default:
		return fmt.Errorf("%w: unknown op %q", ErrProtocol, req.Op)
	}
}

// decodeResponse 解析一条 response 消息
//
// 与原版的对应关系: 这里替代的是 Kotlin 侧 ASM 改写后直接调 java 对象的那条路.
// 所有字段缺失都按零值处理, 由调用方判断.
func decodeResponse(line string) (*Response, error) {
	msg, err := decodeMessage(line)
	if err != nil {
		return nil, err
	}
	resp, ok := msg.(*Response)
	if !ok {
		return nil, fmt.Errorf("%w: expected %s, got %T", ErrProtocol, MsgResponse, msg)
	}
	return resp, nil
}

// decodeMessage 解析 helper 发来的任意一条消息
//
// 返回的具体类型由 type 判别:
//   - MsgResponse -> *Response
//   - MsgPacket   -> *PacketMessage
//   - MsgEvent    -> *EventMessage
//   - MsgFatal    -> *FatalMessage
//
// 未知类型是致命错误: 静默忽略会让两侧的协议版本悄悄错位.
//
// 每种消息还会做各自的必填字段校验 (世代号 / 房间 / 连接 ID 等):
// 空字段会让上层把包路由到"未知的连接"上, 表现出来是客户端莫名其妙断线,
// 比直接报错难查得多.
func decodeMessage(line string) (any, error) {
	if line == "" {
		return nil, fmt.Errorf("%w: empty line", ErrProtocol)
	}

	var head header
	if err := json.Unmarshal([]byte(line), &head); err != nil {
		return nil, fmt.Errorf("%w: decode message %q: %v", ErrProtocol, line, err)
	}
	if head.V != ProtocolVersion {
		return nil, fmt.Errorf("%w: helper speaks protocol %d, Go side is %d", ErrProtocol, head.V, ProtocolVersion)
	}
	if head.Gen == 0 {
		return nil, fmt.Errorf("%w: helper message without generation: %q", ErrProtocol, line)
	}

	switch head.Type {
	case MsgResponse:
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			return nil, fmt.Errorf("%w: decode response %q: %v", ErrProtocol, line, err)
		}
		if resp.ID <= 0 {
			return nil, fmt.Errorf("%w: response without request id: %q", ErrProtocol, line)
		}
		return &resp, nil
	case MsgPacket:
		var pkt PacketMessage
		if err := json.Unmarshal([]byte(line), &pkt); err != nil {
			return nil, fmt.Errorf("%w: decode packet %q: %v", ErrProtocol, line, err)
		}
		if pkt.Room == "" {
			return nil, fmt.Errorf("%w: packet without room: %q", ErrProtocol, line)
		}
		if pkt.Conn == "" {
			return nil, fmt.Errorf("%w: packet without conn: %q", ErrProtocol, line)
		}
		if pkt.PType <= 0 {
			return nil, fmt.Errorf("%w: packet without type: %q", ErrProtocol, line)
		}
		return &pkt, nil
	case MsgEvent:
		var ev EventMessage
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("%w: decode event %q: %v", ErrProtocol, line, err)
		}
		if ev.Event == "" {
			return nil, fmt.Errorf("%w: event without name: %q", ErrProtocol, line)
		}
		if ev.Room == "" {
			return nil, fmt.Errorf("%w: event without room: %q", ErrProtocol, line)
		}
		switch ev.Event {
		case EventPlayerJoin, EventPlayerLeave, EventPlayerUpdate, EventChat, EventCommand:
			// 玩家级事件必须能定位到具体连接, 否则 Go 侧不知道该更新谁的档案
			if ev.Conn == "" {
				return nil, fmt.Errorf("%w: %s event without conn: %q", ErrProtocol, ev.Event, line)
			}
		case EventWaitingHost:
			if _, err := decodeWaitingHost(ev.Data); err != nil {
				return nil, err
			}
		}
		return &ev, nil
	case MsgFatal:
		var fatal FatalMessage
		if err := json.Unmarshal([]byte(line), &fatal); err != nil {
			return nil, fmt.Errorf("%w: decode fatal %q: %v", ErrProtocol, line, err)
		}
		if fatal.Error == "" {
			return nil, fmt.Errorf("%w: fatal without reason: %q", ErrProtocol, line)
		}
		return &fatal, nil
	default:
		return nil, fmt.Errorf("%w: unknown message type %q", ErrProtocol, head.Type)
	}
}

// decodePlayerProfile 解析玩家档案负载
//
// 事件负载的形状由事件名决定, 这里把"player.* 系列"的负载单独解出来,
// 免得每个调用点都自己写一遍 json.Unmarshal.
func decodePlayerProfile(raw json.RawMessage) (*PlayerProfile, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: player event without payload", ErrProtocol)
	}
	var p PlayerProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("%w: decode player profile: %v", ErrProtocol, err)
	}
	return &p, nil
}

// decodeChat 解析聊天负载
func decodeChat(raw json.RawMessage) (*ChatPayload, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: chat event without payload", ErrProtocol)
	}
	var c ChatPayload
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%w: decode chat: %v", ErrProtocol, err)
	}
	return &c, nil
}

// decodeCommand 解析命令负载
func decodeCommand(raw json.RawMessage) (*CommandPayload, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: command event without payload", ErrProtocol)
	}
	var c CommandPayload
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%w: decode command: %v", ErrProtocol, err)
	}
	return &c, nil
}

// decodeWaitingHost 解析等待室系统主机呈现事件负载
func decodeWaitingHost(raw json.RawMessage) (*WaitingHostPayload, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: waiting.host event without payload", ErrProtocol)
	}
	var p WaitingHostPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("%w: decode waiting.host: %v", ErrProtocol, err)
	}
	if p.Role != RoleWaitingRoomHost && p.Role != RoleOrdinary {
		return nil, fmt.Errorf("%w: waiting.host has invalid role %q", ErrProtocol, p.Role)
	}
	return &p, nil
}

// encodeBase64 把游戏包负载编码成协议里的 Base64 字段
func encodeBase64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

// decodeBase64 解码协议里的 Base64 负载
func decodeBase64(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: decode base64: %v", ErrProtocol, err)
	}
	return data, nil
}

// errorf 把 helper 返回的失败原因包装成 error
//
// helper 的 Error 字段原样保留, 不做任何加工 —— 它比 Go 侧更能说清发生了什么.
//
// 唯一例外是 v2-ext 的向后兼容约定: helper 对不支持的扩展操作回
// "unsupported", 归一成 game.ErrUnsupported, 让调用方与普通失败区分开并降级
// (有意修正, 作者已批准, 2026-11-04; DECISIONS D-9).
func errorf(resp *Response) error {
	if resp == nil || resp.OK {
		return nil
	}
	if resp.Error == "" {
		return errors.New("external: helper reported failure without a reason")
	}
	if strings.EqualFold(resp.Error, UnsupportedError) {
		return game.ErrUnsupported
	}
	return errors.New("external: helper reported failure: " + resp.Error)
}
