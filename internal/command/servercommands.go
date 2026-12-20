package command

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/game/manage"
	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/moderation"
	"github.com/CoreMatch/Avalon/internal/util/isutils"
	"github.com/CoreMatch/Avalon/internal/util/timeutil"
	"github.com/CoreMatch/Avalon/internal/waitingroom"

	cmd "github.com/CoreMatch/Avalon/internal/util/game/command"
)

// consoleInitiator is the real principal behind console/server commands.
func consoleInitiator() moderation.Initiator {
	return moderation.Initiator{
		ID:            "console",
		Name:          "console",
		Authority:     moderation.AuthorityConsole,
		Authenticated: true,
	}
}

// moderateWaitingRoom routes a console action through the waiting-room system
// host. Other rooms keep their original semantics.
func moderateWaitingRoom(sanction moderation.Sanction, target *player.Player, duration time.Duration, reason string) bool {
	if !waitingroom.IsWaitingRoom() {
		return false
	}
	req := moderation.Request{
		Initiator:    consoleInitiator(),
		Sanction:     sanction,
		Scope:        moderation.ScopeLocal,
		Duration:     duration,
		Reason:       reason,
		Allowed:      true,
		TargetPlayer: target,
	}
	if target != nil {
		req.Target = moderation.Target{ID: target.ConnectHexID(), Name: target.Name()}
	}
	_, _ = moderation.Default().Execute(context.Background(), req)
	return true
}

// normalizeModerationID accepts the 32-hex engine identity used by the
// waiting room and the conventional hyphenated UUID spelling. It is only used
// for stored-ban reversals, never for a live player position.
func normalizeModerationID(value string) (string, bool) {
	id := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), "-", ""))
	if len(id) != 32 && len(id) != 64 {
		return "", false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return "", false
		}
	}
	return id, true
}

func serverCommandOutput(d *Deps, param any) func(string) {
	if reply, ok := param.(func(string)); ok && reply != nil {
		return reply
	}
	return d.print
}

// moderateWaitingRoomID routes an offline reversal through the same system
// host actor and restricted audit trail as online management actions.
func moderateWaitingRoomID(sanction moderation.Sanction, targetID string, reason string) error {
	req := moderation.Request{
		Initiator: consoleInitiator(),
		Sanction:  sanction,
		Scope:     moderation.ScopeLocal,
		Reason:    reason,
		Allowed:   true,
		Target:    moderation.Target{ID: targetID, Offline: true},
	}
	_, err := moderation.Default().Execute(context.Background(), req)
	return err
}

// notPortable 对应"依赖游戏内核 (引擎) 且当前 helper 协议无对应操作"的命令的统一回复.
//
// 上游这些命令直接操作 rusted-warfare.jar 内的引擎对象 (gameLinkFunction /
// gameLinkServerData / netEngine 等), Go 版内核在外部 helper 内, 协议尚未定义
// 这些操作 (DECISIONS D-9), 因此如实报告不可用, 不伪造成功.
const notPortable = "This command needs the game engine (helper protocol), which is not available yet"

// registerServerCommands 对应 ServerCommands(handler): 服务端 (控制台) 命令.
//
// 上游 ServerCommands 挂在游戏模块的 CommandHandler 上; Go 版收敛进
// global.ServerCommand. 全部命令以 d.Session (单例房间) 为操作对象.
func registerServerCommands(h *cmd.Handler, d *Deps) {
	registerServerPlayerCommand(h, d)
	registerServerPlayerStatusCommand(h, d)
	registerServerPlayerCustomEx(h, d)
}

// registerServerPlayerCommand 对应 ServerCommands.registerPlayerCommand
func registerServerPlayerCommand(h *cmd.Handler, d *Deps) {
	h.RegisterWith("say", "<text...>", "serverCommands.say", func(arg []string, _ any) {
		msg := strings.ReplaceAll(arg[0], "<>", "")
		if d.Session != nil {
			d.Session.Call.SendSystemMessage(msg)
		}
		d.printf("All players has received the message : {0}", msg)
	})

	h.RegisterWith("whisper", "<PlayerPositionNoAI> <text...>", "serverCommands.whisper", func(arg []string, _ any) {
		if p := playerPosition(d.Session, arg[0], d.print); p != nil {
			msg := strings.ReplaceAll(arg[1], "<>", "")
			_ = p.SendSystemMessage(msg)
			d.printf("{0} has received the message : {1}", p.Name(), msg)
		}
	})

	h.Register("gametime", "serverCommands.gametime", func(_ []string, _ any) {
		if d.Session == nil {
			return
		}
		if d.Session.IsStartGame {
			// 上游: Time.format(Time.getTimeSinceSecond(room.startTime) * 1000L, 6)
			d.printf("Gameing Time : {0}", timeutil.Format(int64(timeutil.GetTimeSinceSecond(int(d.Session.GetStartTime()))*1000), 6))
		} else {
			d.print("No Start Game")
		}
	})

	h.Register("gameover", "serverCommands.gameover", func(_ []string, _ any) {
		if d.Session != nil {
			d.Session.Gr()
		}
	})

	// addai 对应客户端命令 addai 的控制台镜像 (稳定壳收尾, 2026-11-05):
	// 无头形态下没有客户端可发 addai, 控制台需要这条驱动引擎生成 AI,
	// 否则分发包无法独立开局. 语义与客户端版一致: 需 enableAI 配置.
	h.Register("addai", "serverCommands.addai", func(_ []string, _ any) {
		if d.Session == nil {
			d.print("No room available")
			return
		}
		if !global.ConfigServer.EnableAI {
			d.print("Please enable AI in the config file (enableAI)")
			return
		}
		if err := d.Session.PlayerManage.AddAI(); err != nil {
			d.printf("Add AI failed: {0}", err)
			return
		}
		d.print("Added 1 AI")
	})

	h.Register("save", "serverCommands.save", func(_ []string, _ any) {
		if d.Session == nil {
			return
		}
		if d.Session.IsStartGame {
			// 上游: gameModule.gameLinkFunction.saveGame() —— 引擎侧存档
			d.print(notPortable)
		} else {
			d.print("No Start Game")
		}
	})

	h.RegisterWith("admin", "<add/remove> <PlayerPositionNoAI>", "serverCommands.admin", func(arg []string, _ any) {
		if d.Session == nil {
			return
		}
		if d.Session.IsStartGame {
			d.print(tr("err.startGame"))
			return
		}
		if !(arg[0] == "add" || arg[0] == "remove") {
			d.print("Second parameter must be either 'add' or 'remove'.")
			return
		}
		add := arg[0] == "add"
		if p := playerPosition(d.Session, arg[1], d.print); p != nil {
			if global.Core != nil && global.Core.Admin != nil {
				if add {
					global.Core.Admin.AddAdmin(p.ConnectHexID(), p.Name(), true)
				} else {
					global.Core.Admin.RemoveAdmin(p.ConnectHexID())
				}
			}
			p.IsAdmin = add
			p.SuperAdmin = true
			// 上游随后 player.con!!.sendServerInfo(false) 刷新客户端管理员界面;
			// 该包属引擎握手, Go 版 GameVersionServer 未实现 (见接口延后清单), 跳过.
			d.printf("Changed admin status of player: {0}", p.Name())
		}
	})

	h.Register("clearbanall", "serverCommands.clearbanall", func(_ []string, _ any) {
		if moderateWaitingRoom(moderation.SanctionClearBans, nil, 0, "") {
			return
		}
		if global.Core != nil && global.Core.Admin != nil {
			global.Core.Admin.ClearBanAll()
		}
	})

	// Restricted operator read path for the waiting-room moderation audit.
	// This command is server-only; the reader enforces the operator role
	// independently of the command transport.
	h.Register("audit", "serverCommands.audit", func(_ []string, param any) {
		out := serverCommandOutput(d, param)
		reader, err := moderation.NewReader("console")
		if err != nil {
			out("Audit denied")
			return
		}
		records, err := moderation.Default().Audit(reader)
		if err != nil {
			out("Audit failed: " + err.Error())
			return
		}
		encoded, err := json.Marshal(records)
		if err != nil {
			out("Audit failed: " + err.Error())
			return
		}
		out(string(encoded))
	})

	h.RegisterWith("ban", "<PlayerPositionNoAI>", "serverCommands.ban", func(arg []string, _ any) {
		if d.Session == nil {
			return
		}
		if p := playerPosition(d.Session, arg[0], d.print); p != nil {
			if moderateWaitingRoom(moderation.SanctionBan, p, 0, tr("kick.ban")) {
				return
			}
			d.Session.EventManage.Fire(&event.PlayerBanEvent{Player: p})
		}
	})

	h.Register("mapchange", "#Change Maps", func(_ []string, _ any) {
		if d.Session == nil {
			return
		}
		// 上游取 mapsData 第一个自定义地图 (ObjectMap 有序); Go 侧由
		// mapmanage 的登记顺序表给出同样的确定性.
		if manage.MapDataCount() == 0 {
			d.print("No custom maps loaded")
			return
		}
		nameNoPx, data, _ := manage.MapDataByIndex(0)
		maps := d.Session.Maps
		maps.MapData = data
		maps.MapType = data.MapType
		maps.MapName = nameNoPx
		maps.MapPlayer = ""
		// 上游随后写 netEngine.az / netEngine.ay 并 netEngine.L() 同步引擎, 属引擎侧.
		d.Session.Call.SendSystemMessage(tr("map.to", "Admin", maps.MapName))
	})

	// 有意修正（作者已批准，2026-11-04）: 上游 unban 与 ban 一样 fire PlayerBanEvent
	// (ServerCommands.kt:131-135, 上游笔误). 按作者决定改为真正的解封语义:
	// 触发 PlayerUnBanEvent, 由房间默认监听清除封禁记录 (DECISIONS D-10).
	h.RegisterWith("unban", "<PlayerPositionNoAI|UUID>", "serverCommands.ban", func(arg []string, param any) {
		out := serverCommandOutput(d, param)
		if d.Session == nil {
			return
		}
		if id, ok := normalizeModerationID(arg[0]); ok {
			if waitingroom.IsWaitingRoom() {
				if err := moderateWaitingRoomID(moderation.SanctionUnban, id, tr("unban.yes", id)); err != nil {
					out("Unban failed: " + err.Error())
					return
				}
				out("Player: " + id + " has been removed from the blacklist")
				return
			}
			if global.Core != nil && global.Core.Admin != nil && global.Core.Admin.IsUUIDBanned(id) {
				global.Core.Admin.UnBanUUID(id)
				out("Player: " + id + " has been removed from the blacklist")
				return
			}
			out("No stored ban matches the target")
			return
		}
		if p := playerPosition(d.Session, arg[0], d.print); p != nil {
			if moderateWaitingRoom(moderation.SanctionUnban, p, 0, tr("unban.yes", p.Name())) {
				return
			}
			d.Session.EventManage.Fire(&event.PlayerUnBanEvent{Player: p})
		}
	})

	h.RegisterWith("mute", "<PlayerPositionNoAI> [Time(s)]", "serverCommands.mute", func(arg []string, _ any) {
		if p := playerPosition(d.Session, arg[0], d.print); p != nil {
			// 上游固定 43200s (未使用可选的 Time 参数), 照搬
			if moderateWaitingRoom(moderation.SanctionMute, p, 43200*time.Second, "") {
				return
			}
			p.MuteTime = timeutil.GetTimeFutureMillis(43200 * 1000)
		}
	})

	h.RegisterWith("kick", "<PlayerPosition> [time]", "serverCommands.kick", func(arg []string, _ any) {
		if p := playerPosition(d.Session, arg[0], d.print); p != nil {
			seconds := int64(60)
			if len(arg) > 1 {
				seconds = int64(atoiOr(arg[1], 60))
			}
			if seconds < 0 {
				seconds = 0
			}
			if moderateWaitingRoom(moderation.SanctionKick, p, time.Duration(seconds)*time.Second, tr("kick.you")) {
				return
			}
			p.KickTime = timeutil.GetTimeFutureMillis(seconds * 1000)
			// 上游随后 kickPlayer(kick.you) 会再发 KICK+DISCONNECT 两连包
			p.KickPlayer(tr("kick.you"), 0)
		}
	})

	h.RegisterWith("kill", "<PlayerPosition>", "serverCommands.kill", func(arg []string, _ any) {
		if d.Session == nil {
			return
		}
		if d.Session.IsStartGame {
			// 上游: player.con!!.sendSurrender() —— 引擎侧投降包.
			// 保留 playerPosition 的查找与报错 (边界判断照搬), 投降动作需引擎.
			if playerPosition(d.Session, arg[0], d.print) != nil {
				d.print(notPortable)
			}
		} else {
			d.print(tr("err.noStartGame"))
		}
	})

	h.RegisterWith("giveadmin", "<PlayerPositionNoAI>", "serverCommands.giveadmin", func(arg []string, _ any) {
		if d.Session == nil {
			return
		}
		pm := d.Session.PlayerManage
		pm.PlayerGroup.EachAll(func(i *player.Player) {
			if !i.IsAdmin {
				return
			}
			target := pm.GetPlayer(atoiOr(arg[0], -1))
			if target != nil {
				i.IsAdmin = false
				target.IsAdmin = true
				d.Session.Call.SendSystemMessageLocal("give.ok", target.Name())
			}
		})
	})

	h.Register("clearmuteall", "serverCommands.clearmuteall", func(_ []string, _ any) {
		if d.Session == nil {
			return
		}
		if moderateWaitingRoom(moderation.SanctionClearMutes, nil, 0, "") {
			return
		}
		d.Session.PlayerManage.PlayerGroup.EachAll(func(p *player.Player) {
			p.MuteTime = 0
		})
	})

	h.RegisterWith("team", "<PlayerPosition> <Team>", "serverCommands.team", func(arg []string, _ any) {
		if d.Session == nil {
			return
		}
		if d.Session.IsStartGame {
			d.print(tr("err.startGame"))
			return
		}
		if isutils.NotIsNumeric(arg[0]) && isutils.NotIsNumeric(arg[1]) {
			d.print(tr("err.noNumber"))
			return
		}
		// 上游: n.k(playerPosition).r = newPosition —— 直接改引擎玩家对象的队伍,
		// 属引擎状态, Go 版无协议通道.
		d.print(notPortable)
	})
}

// registerServerPlayerStatusCommand 对应 ServerCommands.registerPlayerStatusCommand
func registerServerPlayerStatusCommand(h *cmd.Handler, d *Deps) {
	h.Register("players", "serverCommands.players", func(_ []string, _ any) {
		if d.Session == nil {
			return
		}
		group := d.Session.PlayerManage.PlayerGroup
		if group.Size() == 0 {
			d.print("No players are currently in the server.")
			return
		}
		d.printf("Players: {0}", group.Size())
		var data strings.Builder
		group.EachAll(func(p *player.Player) {
			data.WriteString(global.LineSeparator)
			data.WriteString(p.PlayerInfo())
		})
		d.print(data.String())
	})

	h.Register("admins", "serverCommands.admins", func(_ []string, _ any) {
		if global.Core == nil || global.Core.Admin == nil {
			return
		}
		admins := global.Core.Admin.Admins()
		if len(admins) == 0 {
			d.print("No admins are currently in the server.")
			return
		}
		d.printf("Admins: {0}", len(admins))
		var data strings.Builder
		for _, p := range admins {
			data.WriteString(global.LineSeparator)
			data.WriteString(p.Name)
			data.WriteString(" / ")
			data.WriteString("ID: ")
			data.WriteString(p.UUID)
			data.WriteString(" / ")
			data.WriteString("Admin: ")
			data.WriteString(boolStr(p.Admin))
			data.WriteString(" / ")
			data.WriteString("SuperAdmin: ")
			data.WriteString(boolStr(p.SuperAdmin))
		}
		d.print(data.String())
	})

	h.Register("reloadmods", "serverCommands.reloadmods", func(_ []string, _ any) {
		if d.Session != nil && d.Session.IsStartGame {
			d.print(tr("err.startGame"))
			return
		}
		// 上游: ModManage.reLoadMods() —— JVM 模组加载, Go 无对应
		d.print(notPortable)
	})

	h.Register("reloadmaps", "serverCommands.reloadmaps", func(_ []string, _ any) {
		size := len(manage.MapsData)
		for k := range manage.MapsData {
			delete(manage.MapsData, k)
		}
		manage.ReadMapAndSave()
		d.printf("Reload Old Size:New Size is {0}:{1}", size, len(manage.MapsData))
	})

	h.Register("mods", "serverCommands.mods", func(_ []string, _ any) {
		// 上游: ModManage.getModsList() —— JVM 模组, Go 无对应
		d.print(notPortable)
	})

	h.Register("maps", "serverCommands.maps", func(_ []string, _ any) {
		var response strings.Builder
		i := 0
		for k := range manage.MapsData {
			response.WriteString(tr("maps.info", i, k))
			response.WriteString(global.LineSeparator)
			i++
		}
		d.print(response.String())
	})
}

// registerServerPlayerCustomEx 对应 ServerCommands.registerPlayerCustomEx
func registerServerPlayerCustomEx(h *cmd.Handler, d *Deps) {
	h.RegisterWith("addmoney", "<PlayerPosition> <money>", "serverCommands.addmoney", func(arg []string, _ any) {
		if d.Session == nil {
			return
		}
		if !d.Session.IsStartGame {
			d.print(tr("err.noStartGame"))
			return
		}
		site := atoiOr(arg[0], 0) - 1
		if p := d.Session.PlayerManage.GetPlayer(site); p != nil {
			p.SetCredits(p.Credits() + atoiOr(arg[1], 0))
		}
		// 上游: gameModule.gameLinkFunction.allPlayerSync() —— 引擎全量同步.
		// 有意修正（作者已批准，2026-11-04）: 经 v2-ext room.sync 完成
		// (DECISIONS D-9); 无 helper 时降级为空操作.
		d.Session.Call.SyncAllPlayer()
	})

	h.RegisterWith("textbuild", "<UnitName> <Text> [index(NeutralByDefault)]", "serverCommands.textbuild", func(_ []string, _ any) {
		// 上游: 把文本按 Font16 点阵展开成多个 gameSummonPacket 塞进引擎指令队列,
		// 完全依赖引擎, Go 无对应.
		d.print(notPortable)
	})

	h.Register("test", "serverCommands.addmoney", func(_ []string, _ any) {
		// 上游: 引擎截图 (GameEngine.mainObject.j!!.a), Go 无对应
		d.print(notPortable)
	})

	h.Register("aaa", "serverCommands.clearbanall", func(_ []string, _ any) {
		// 上游: 用一个伪造的 Cherry 玩家执行 "/am on" (内部调试). Go 版以 nil 玩家
		// 触发同款客户端命令路径.
		if d.Session != nil {
			d.Session.ClientHandler.HandleMessageWith("/am on", nil)
		}
	})
}

// boolStr 对应 Kotlin Boolean 的 toString ("true"/"false")
func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
