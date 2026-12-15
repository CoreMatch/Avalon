package plugin

import (
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/util/uid"
)

// 契约事件名与版本 (avalon-plugin-v1.yaml)
const (
	EventRoomCreate = "room.create"
	EventGameOver   = "game.over"

	// emitVersion v1 中 Avalon 对两个事件都只发版本 1
	emitVersion = 1

	// ProtocolV1 协议标识, manifest 必须精确匹配
	ProtocolV1 = "avalon-plugin/v1"
	// ManifestSchema manifest 的 schema 字段值
	ManifestSchema = "avalon-plugin/manifest"
)

// 建房种类 (room.create 的 room.kind)
const (
	KindServer  = "server"  // 启动期单例房间
	KindCascade = "cascade" // Cascade 控制面 POST /v1/rooms/create
	KindRelay   = "relay"   // relay 协议建房
	// KindCompetition 服务托管竞赛房 (room.operation.check / match.settled
	// 信封的 room.kind, avalon-plugin-v1 v1.4.0)
	KindCompetition = "competition"
)

// newEventID 生成 "evt_" + 26 字符 ULID (48bit 毫秒时间 + 80bit 随机).
//
// 时间前缀保证字典序 ≈ 时间序; 随机部分来自 crypto/rand. 生成一次即固定,
// 重试与重放复用同一 ID (插件据此去重). 编码实现与托管房的 generation /
// matchId 共用 internal/util/uid.
func newEventID(now time.Time) string {
	return uid.New("evt", now)
}

// eventServer 信封里的服务器段
type eventServer struct {
	ServerID    string `json:"serverId"`
	ServerName  string `json:"serverName"`
	CoreVersion string `json:"coreVersion"`
}

// currentServer 在发出时刻读取服务器身份字段
func currentServer() eventServer {
	return eventServer{
		ServerID:    global.ConfigServer.ServerID,
		ServerName:  global.Config.ServerName,
		CoreVersion: global.ServerCoreVersion,
	}
}

// RoomCreateRequest 是治理面对建房准入的输入 (各建房路径就地构造)
type RoomCreateRequest struct {
	// Kind 建房种类: KindServer / KindCascade / KindRelay
	Kind string
	// Code 房间码: server=ServerID; cascade=请求的码; relay=自定义码,
	// 自动生成时为空串
	Code string
	// MaxPlayers 请求的最大人数
	MaxPlayers int
	// IsMod relay mod 房标志 (非 relay 恒 false)
	IsMod bool
	// CreatorName server="console"; cascade="cascade"; relay=建房玩家名
	CreatorName string
	// CreatorAddress 来源 IP (未知为空)
	CreatorAddress string
}

// roomCreateEvent 契约 RoomCreateEvent 载荷
type roomCreateEvent struct {
	EventID      string      `json:"eventId"`
	Event        string      `json:"event"`
	EventVersion int         `json:"eventVersion"`
	OccurredAt   string      `json:"occurredAt"`
	Server       eventServer `json:"server"`
	Room         struct {
		Kind       string `json:"kind"`
		Code       string `json:"code"`
		MaxPlayers int    `json:"maxPlayers"`
		IsMod      bool   `json:"isMod"`
	} `json:"room"`
	Creator struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"creator"`
}

// buildRoomCreateEvent 构造建房准入载荷 (eventId 在调用时生成一次,
// 并行发给各插件的是同一份正文)
func buildRoomCreateEvent(req RoomCreateRequest, now time.Time) *roomCreateEvent {
	e := &roomCreateEvent{
		EventID:      newEventID(now),
		Event:        EventRoomCreate,
		EventVersion: emitVersion,
		OccurredAt:   now.UTC().Format(time.RFC3339Nano),
		Server:       currentServer(),
	}
	e.Room.Kind = req.Kind
	e.Room.Code = req.Code
	e.Room.MaxPlayers = req.MaxPlayers
	e.Room.IsMod = req.IsMod
	e.Creator.Name = req.CreatorName
	e.Creator.Address = req.CreatorAddress
	return e
}

// gameOverEvent 契约 GameOverEvent 载荷
type gameOverEvent struct {
	EventID      string      `json:"eventId"`
	Event        string      `json:"event"`
	EventVersion int         `json:"eventVersion"`
	OccurredAt   string      `json:"occurredAt"`
	Server       eventServer `json:"server"`
	Room         struct {
		Kind string `json:"kind"`
		Code string `json:"code"`
	} `json:"room"`
	// Result 引擎未产出结算数据时为 null (对局结束这一事实仍然投递)
	Result *gameOverResult `json:"result"`
}

// gameOverResult 契约 result 段, 字段与 event.GameOverData 一一对应
type gameOverResult struct {
	MapName       string                    `json:"mapName"`
	GameTime      int                       `json:"gameTime"`
	AllPlayerList []string                  `json:"allPlayerList"`
	WinPlayerList []string                  `json:"winPlayerList"`
	PlayerData    map[string]map[string]int `json:"playerData"`
	ReplayName    string                    `json:"replayName"`
}

// buildGameOverEvent 构造对局结束载荷; data 为 nil 时 result=null
func buildGameOverEvent(roomCode string, data *event.GameOverData, now time.Time) *gameOverEvent {
	e := &gameOverEvent{
		EventID:      newEventID(now),
		Event:        EventGameOver,
		EventVersion: emitVersion,
		OccurredAt:   now.UTC().Format(time.RFC3339Nano),
		Server:       currentServer(),
	}
	e.Room.Kind = KindServer
	e.Room.Code = roomCode
	if data != nil {
		e.Result = &gameOverResult{
			MapName:       data.MapName,
			GameTime:      data.GameTime,
			AllPlayerList: data.AllPlayerList,
			WinPlayerList: data.WinPlayerList,
			PlayerData:    data.PlayerData,
			ReplayName:    data.ReplayName,
		}
	}
	return e
}
