package plugin

import (
	"context"
	"sync"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/moderation"
	"github.com/CoreMatch/Avalon/internal/util/jsonutil"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/util/timeutil"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// 全局槽位对应 room.SetDefault / game.SetBackend 的既有模式:
// 启动链装配, 各消费方 (网关 / relay / 命令层) 经包级函数取用.

var (
	defaultHubMu sync.RWMutex
	defaultHub   *Hub
)

// SetDefault 由启动链在 Load 成功后调用; 传 nil 清除
func SetDefault(h *Hub) {
	defaultHubMu.Lock()
	defaultHub = h
	defaultHubMu.Unlock()
}

// Default 取当前 hub; 未装配时为 nil
func Default() *Hub {
	defaultHubMu.RLock()
	defer defaultHubMu.RUnlock()
	return defaultHub
}

// ConsultOperationCheck 是竞赛操作检查的统一入口 (v1.4.0): 无 hub 时按
// unavailable 返回 (required 检查据此停在 waiting, 不放行引擎变更).
// 返回的 check 标签形如 "<pluginId>:room.operation.check@1".
func ConsultOperationCheck(ctx context.Context, in bean.OperationCheckInput) (string, bean.OperationVerdict) {
	if h := Default(); h != nil {
		return h.ConsultOperationCheck(ctx, in)
	}
	return "", bean.OperationVerdict{Class: bean.VerdictUnavailable, Reason: "no plugin runtime"}
}

// OperationPolicyChecks 返回 policyVersion 绑定的有序检查列表 (无 hub = 空)
func OperationPolicyChecks(policyVersion string) []bean.PolicyCheck {
	if h := Default(); h != nil {
		return h.PolicyChecks(policyVersion)
	}
	return nil
}

// OperationCheckBudget 返回整条检查决策的共享 deadline (无 hub = 契约默认)
func OperationCheckBudget() time.Duration {
	if h := Default(); h != nil {
		return h.OperationCheckTimeout()
	}
	return time.Duration(DefaultAdmissionTimeoutMs) * time.Millisecond
}

// AdmitRoomCreate 是各建房路径的统一准入入口; 无 hub 时立即放行
// (未配置插件 = 行为与现网完全一致).
func AdmitRoomCreate(req RoomCreateRequest) Decision {
	if h := Default(); h != nil {
		return h.AdmitRoomCreate(req)
	}
	return Decision{Allowed: true}
}

// AdmitConnectionNew 是连接级准入的统一入口 (v1.2.0): 无 hub 或无授权
// 插件时立即放行, 零网络 I/O. 否决 = 调用方断开连接并把理由记日志
// (首包时刻对端无呈现通道).
func AdmitConnectionNew(address, ipLong24, transport string) Decision {
	h := Default()
	if h == nil || !h.HasVetoConsult(EventConnectionNew) {
		return Decision{Allowed: true}
	}
	return h.AdmitConnectionNew(address, ipLong24, transport)
}

// AdmitGameStart 是开局前准入的统一入口 (v1.2.0): 无 hub 或无授权
// 插件时立即放行. 载荷为开局前房间快照 (startTime=0); 否决理由的呈现
// 由调用方决定 (发起管理员可见, 自动开局只进日志).
func AdmitGameStart(r *room.ServerRoom) Decision {
	h := Default()
	if h == nil || r == nil || !h.HasVetoConsult(EventGameStart) {
		return Decision{Allowed: true}
	}
	return h.AdmitGameStart(r.GameSession.RoomID, matchInfoOf(r))
}

// matchInfoOf 取房间当前快照 (game.start 的观察档与开局前准入共用,
// 保证两档载荷同形; 开局前 StartTime 为 0)
func matchInfoOf(r *room.ServerRoom) MatchInfo {
	match := MatchInfo{
		MaxPlayers: r.MaxPlayer,
		StartTime:  r.GetStartTime(),
	}
	if r.Maps != nil {
		match.MapName = r.Maps.MapName
		match.MapPlayer = r.Maps.MapPlayer
	}
	// PlayerGroup = 当前在房的玩家 (PlayerAll 还含对局中途离开的残留档案)
	r.PlayerManage.PlayerGroup.EachAll(func(p *player.Player) {
		match.Players = append(match.Players, PlayerInfoOf(p))
	})
	return match
}

// RegisterPlayerKickAudit 把踢出审计钩子挂到单一踢出咽喉点
// (player.KickPlayer -> player.kicked observe 档, v1.2.0). 由启动链在
// SetDefault 后调用; 重复调用幂等 (覆盖同一闭包).
//
// 房间码在踢出时刻经 room.Default() 取 (单房间模型); 无房间时为空串.
// 钩子只记录动作: 投递失败按 observe 档丢弃计数, 绝不反作用到踢出本身.
func RegisterPlayerKickAudit() {
	player.OnKicked = func(p *player.Player, reason string, durationSec int) {
		h := Default()
		if h == nil || p == nil {
			return
		}
		roomCode := ""
		if r := room.Default(); r != nil {
			roomCode = r.GameSession.RoomID
		}
		h.EmitPlayerKicked(roomCode, PlayerInfoOf(p), reason, durationSec)
	}
}

// EmitGameOver 是对局结束事件的唯一发射入口; 无 hub 时为空操作
func EmitGameOver(roomCode string, data *event.GameOverData) {
	if h := Default(); h != nil {
		h.EmitGameOver(roomCode, data)
	}
}

// SettleHostedMatch 竞赛托管房的 match.settled 发射口 (v1.4.0): 未绑定比赛
// 身份 (常规房 / 未开赛的竞赛房) 时是空操作并返回 true —— 契约明确"未开赛
// 即回收"不得产生 match.settled.
//
// 返回 false = deliver WAL 落盘失败, 调用方必须重试, 不得当作已交付.
func SettleHostedMatch(data *event.GameOverData) bool {
	h := Default()
	if h == nil || h.HostedMatch() == nil {
		return true
	}
	return h.SettleHostedMatchFromGameOver(data)
}

// AbandonHostedMatch 关房 / 在位租约丢失路径: 仅当已开赛且尚未结算时发射
// outcome=abandoned.
func AbandonHostedMatch() bool {
	h := Default()
	if h == nil {
		return true
	}
	state := h.HostedMatch()
	if state == nil || state.Settled() {
		return true
	}
	state.MarkAbandoned()
	return h.SettleHostedMatchFromGameOver(nil)
}

// PlayerInfoOf 从玩家实体提取契约 PlayerInfo 段.
//
// 只含 Avalon 实际持有的字段; 对局内数据 (战绩/位置/存活) 属引擎内部,
// 不在此列 (knowledge/0007 的 X 类判断).
func PlayerInfoOf(p *player.Player) PlayerInfo {
	info := PlayerInfo{
		Name:  p.Name(),
		UUID:  p.ConnectHexID(),
		Team:  p.Team(),
		Slot:  p.Index(),
		Admin: p.IsAdmin,
	}
	d := p.Data()
	info.Host = d.Host
	info.Bot = d.Bot
	info.Spectator = d.Spectator
	if con := p.Con(); con != nil {
		info.Address = con.IP()
	}
	return info
}

// RegisterRoomEvents 把全部事件订阅挂到房间事件总线上, 接线方式与
// 内建订阅者一致 (httpapi.RegisterRoomEvents / uplist.RegisterRoomEvents).
//
// v1: game.over (deliver 档).
// v2: player.join (观察 + 授权否决), player.leave / player.banned /
// player.unbanned / player.ipbanned / game.start / player.chat /
// unit.operation / factory.build (观察档; 后两者授权后可否决).
func RegisterRoomEvents(r *room.ServerRoom) {
	if r == nil || r.EventManage == nil {
		return
	}

	// --- v1: game.over (deliver 档) ---
	event.Register(r.EventManage, func(ev *event.ServerGameOverEvent) {
		if ev == nil {
			return
		}
		EmitGameOver(r.GameSession.RoomID, ev.GameOverData)
		// v1.4.0: 竞赛托管房在 game.over 之后紧接 match.settled (deliver 档,
		// 先落盘再 ack); 常规房无绑定, 空操作.
		if !SettleHostedMatch(ev.GameOverData) {
			log.Warnf("[Plugin]", "match.settled handoff not durable for room {0}", r.GameSession.RoomID)
		}
	})

	// --- v2: player.join (观察 + 授权否决) ---
	//
	// helper 事件分发跑在单一 pump goroutine 上 (同时承载请求应答与全部
	// 游戏包路由), 准入绝不能在该线上同步等待网络 —— 卸到独立 goroutine:
	// 玩家此时已注册, 异步踢出与同步踢出的可观察语义一致 (否决表现为
	// "进入后被立即踢出并附理由", 契约已如此定义).
	event.Register(r.EventManage, func(ev *event.PlayerJoinEvent) {
		if ev == nil || ev.Player == nil {
			return
		}
		p := ev.Player
		originalConnection := p.Con()
		confirm := func() {
			if connection, ok := originalConnection.(interface{ ConfirmPluginAdmission() }); ok {
				connection.ConfirmPluginAdmission()
			}
		}
		h := Default()
		if h == nil {
			confirm()
			return
		}
		roomCode := r.GameSession.RoomID
		info := PlayerInfoOf(p)

		if !h.HasVetoConsult(EventPlayerJoin) {
			h.EmitPlayerJoinObserve(roomCode, info)
			confirm()
			return
		}
		je := buildPlayerJoinEvent(roomCode, info, time.Now())
		body := jsonutil.ToJSON(je)
		go func() {
			defer func() {
				if x := recover(); x != nil {
					log.Errorf("[Plugin]", "player.join admission panic: {0}", x)
				}
			}()
			decision := h.AdmitPlayerJoinBody([]byte(body))
			if p.Con() != originalConnection {
				return
			}
			if !decision.Allowed {
				if waitingroom.IsWaitingRoom() {
					_, err := moderation.Default().Execute(context.Background(), moderation.Request{
						Initiator: moderation.Initiator{
							ID: "plugin:" + decision.Plugin, Name: decision.Plugin,
							Authority: moderation.AuthorityPlugin, Authenticated: true,
						},
						Sanction:     moderation.SanctionKick,
						Scope:        moderation.ScopeLocal,
						Reason:       decision.Reason,
						Allowed:      true,
						Target:       moderation.Target{ID: p.ConnectHexID(), Name: p.Name()},
						TargetPlayer: p,
					})
					if err == nil {
						return
					}
					log.Warnf("[Plugin]", "waiting-room admission kick failed: {0}", err)
				}
				p.KickPlayer(decision.Reason, 0)
				return
			}
			h.EmitPlayerJoinPrebuilt(je.EventID, body)
			confirm()
		}()
	})

	// --- v2: player.leave (观察) ---
	//
	// 断开原因 (自愿/被踢/网络断开) 取不到: 只携带重进锁定剩余窗口
	// (>0 说明带着踢/封窗口离开), 契约已如实声明.
	event.Register(r.EventManage, func(ev *event.PlayerLeaveEvent) {
		h := Default()
		if h == nil || ev == nil || ev.Player == nil {
			return
		}
		p := ev.Player
		banRemaining := p.KickTime - timeutil.ConcurrentMillis()
		if banRemaining < 0 {
			banRemaining = 0
		}
		h.EmitPlayerLeave(r.GameSession.RoomID, PlayerInfoOf(p), banRemaining, r.IsStartGame)
	})

	// --- v2: 封禁/解封 (观察) ---
	event.Register(r.EventManage, func(ev *event.PlayerBanEvent) {
		if h := Default(); h != nil && ev != nil && ev.Player != nil {
			h.EmitPlayerAction(EventPlayerBanned, r.GameSession.RoomID, PlayerInfoOf(ev.Player))
		}
	})
	event.Register(r.EventManage, func(ev *event.PlayerUnBanEvent) {
		if h := Default(); h != nil && ev != nil && ev.Player != nil {
			h.EmitPlayerAction(EventPlayerUnbanned, r.GameSession.RoomID, PlayerInfoOf(ev.Player))
		}
	})
	event.Register(r.EventManage, func(ev *event.PlayerIpBanEvent) {
		if h := Default(); h != nil && ev != nil && ev.Player != nil && ev.Player.SanctionIP() != "" {
			h.EmitPlayerAction(EventPlayerIpBanned, r.GameSession.RoomID, PlayerInfoOf(ev.Player))
		}
	})

	// --- v2: game.start (观察, 开局时刻房间快照) ---
	//
	// 开局前准入 (v1.2.0 veto 档) 不在此处: 它挂在 start 命令的
	// StartGame 之前 (internal/command/clientcommands.go), 经包级
	// AdmitGameStart 进入; 否决的开局不会 fire ServerGameStartEvent,
	// 因此观察档不会为被否决的开局发出通知.
	event.Register(r.EventManage, func(*event.ServerGameStartEvent) {
		if h := Default(); h != nil {
			h.EmitGameStart(r.GameSession.RoomID, matchInfoOf(r))
		}
	})

	// --- v2: player.chat (观察; 消息已过内置过滤, 禁言消息不会到达) ---
	event.Register(r.EventManage, func(ev *event.PlayerChatEvent) {
		h := Default()
		if h == nil || ev == nil || ev.Player == nil {
			return
		}
		h.EmitPlayerChat(r.GameSession.RoomID, PlayerInfoOf(ev.Player), ev.Message)
	})

	// --- v2: unit.operation (观察; 授权后同步否决, 紧超时档) ---
	//
	// 本监听器跑在连接的收包 goroutine 上, 否决调用以 gameplayVetoTimeoutMs
	// 封顶 (默认 250ms), 只阻塞发起者自己的指令流. 否决 = 置 ResultStatus
	// 为假, 该指令包不再转给引擎; 理由只进日志 (对局内无玩家侧呈现通道).
	event.Register(r.EventManage, func(ev *event.PlayerOperationUnitEvent) {
		h := Default()
		if h == nil || ev == nil || ev.Player == nil {
			return
		}
		roomCode := r.GameSession.RoomID
		info := PlayerInfoOf(ev.Player)
		ue := buildUnitOperationEvent(roomCode, info, ev.Actions.Name(), ev.UnitName, ev.X, ev.Y, time.Now())
		body := jsonutil.ToJSON(ue)
		if h.HasVetoConsult(EventUnitOperation) {
			if d := h.AdmitUnitOperationBody([]byte(body)); !d.Allowed {
				ev.ResultStatus = false
				log.Warnf("[Plugin]", "unit.operation vetoed: {0}", d.Reason)
			}
		}
		h.enqueueEvent(EventUnitOperation, ue.EventID, body, TierObserve)
	})

	// --- v2: factory.build (观察; 授权后同步否决, 紧超时档) ---
	event.Register(r.EventManage, func(ev *event.PlayerOperationFactoryBuildUnitEvent) {
		h := Default()
		if h == nil || ev == nil || ev.Player == nil {
			return
		}
		roomCode := r.GameSession.RoomID
		info := PlayerInfoOf(ev.Player)
		fe := buildFactoryBuildEvent(roomCode, info, ev.ActionID, time.Now())
		body := jsonutil.ToJSON(fe)
		if h.HasVetoConsult(EventFactoryBuild) {
			if d := h.AdmitFactoryBuildBody([]byte(body)); !d.Allowed {
				ev.ResultStatus = false
				log.Warnf("[Plugin]", "factory.build vetoed: {0}", d.Reason)
			}
		}
		h.enqueueEvent(EventFactoryBuild, fe.EventID, body, TierObserve)
	})
}
