package command

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/CoreMatch/Avalon/internal/core/thread"
	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game"
	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/game/manage"
	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/moderation"
	"github.com/CoreMatch/Avalon/internal/plugin"
	"github.com/CoreMatch/Avalon/internal/plugin/plugintest"
	"github.com/CoreMatch/Avalon/internal/util/file"
	cmd "github.com/CoreMatch/Avalon/internal/util/game/command"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// clientConn 记录发给玩家的系统消息 (客户端命令的反馈都走 sendSystemMessage)
type clientConn struct {
	mu  sync.Mutex
	msg []string
}

func (c *clientConn) SendSystemMessage(text string) error {
	c.mu.Lock()
	c.msg = append(c.msg, text)
	c.mu.Unlock()
	return nil
}
func (c *clientConn) SendChatMessage(_, _ string, _ int) error { return nil }
func (c *clientConn) SendKick(string) error                    { return nil }
func (c *clientConn) SendRelayServerType(string, func(string)) {}
func (c *clientConn) SendPacket(*packet.Packet)                {}
func (c *clientConn) SendJumpToAnotherServer(string)           {}
func (c *clientConn) IP() string                               { return "127.0.0.1" }
func (c *clientConn) UseConnectionAgreement() string           { return "TCP" }

func (c *clientConn) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.msg, "\n")
}

// setupClientCommands 构造带房间与带连接玩家的客户端命令环境
func setupClientCommands(t *testing.T, n int) (*cmd.Handler, *room.ServerRoom, []*player.Player, []*clientConn) {
	t.Helper()

	oldCore, oldCfg, oldVote := global.Core, global.ConfigServer, global.Vote
	global.Core = &global.Application{Admin: global.NewAdministration()}
	global.ConfigServer.AutoStartMinPlayerSize = -1
	global.ConfigServer.SaveRePlayFile = false
	global.ConfigServer.OneAdmin = false
	global.ConfigServer.MaxPlayer = 10

	r := room.NewServerRoom(game.NewGameSession("cc-room", nil))
	room.SetDefault(r)

	h := r.ClientHandler
	RegisterClientCommands(h, r)

	ps := make([]*player.Player, 0, n)
	cs := make([]*clientConn, 0, n)
	for i := 0; i < n; i++ {
		con := &clientConn{}
		data := player.NewData()
		idx := i
		data.Apply(func(d *player.Data) {
			d.Name = "cp" + string(rune('0'+idx))
			d.ConnectHexID = "cpx" + string(rune('0'+idx))
		})
		p := r.PlayerManage.AddAbstractPlayer(con, data, nil)
		p.SetPosition(i + 1)
		ps = append(ps, p)
		cs = append(cs, con)
	}

	t.Cleanup(func() {
		thread.CloseTimeTask(thread.AutoStartTask, nil)
		thread.CloseTimeTask(thread.AutoCheckTask, nil)
		thread.CloseTimeTask(thread.GameOverTask, nil)
		thread.CloseTimeTask(thread.VoteTask, nil)
		room.SetDefault(nil)
		global.Core, global.ConfigServer, global.Vote = oldCore, oldCfg, oldVote
	})
	return h, r, ps, cs
}

// TestClientPermissionDenied 非管理员执行管理命令被拒 (err.noAdmin)
func TestClientPermissionDenied(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = false

	h.HandleMessageWith("/kick 1", ps[0])
	if !strings.Contains(cs[0].text(), "err.noAdmin") {
		t.Fatalf("非管理员应收到 err.noAdmin: %q", cs[0].text())
	}
}

// TestClientKick 管理员踢人: 未开局可踢, 目标收到 kick 包
func TestClientKick(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 2)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/kick 2", ps[0])
	// kickPlayer 对无真实连接的假玩家不发系统消息, 只验证未报权限错误
	if strings.Contains(cs[0].text(), "err.noAdmin") {
		t.Fatalf("管理员不应被拒: %q", cs[0].text())
	}
	_ = cs[1]
}

// TestClientKickStarted 开局中禁止踢人
func TestClientKickStarted(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 2)
	ps[0].IsAdmin = true
	if err := r.StartGame(); err != nil {
		t.Skipf("无模拟内核: %v", err)
	}
	h.HandleMessageWith("/kick 2", ps[0])
	if !strings.Contains(cs[0].text(), "err.startGame") {
		t.Fatalf("开局中应拒绝: %q", cs[0].text())
	}
}

// TestClientKickNotNumeric 参数非数字报 err.noNumber
func TestClientKickNotNumeric(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true
	h.HandleMessageWith("/kick abc", ps[0])
	if !strings.Contains(cs[0].text(), "err.noNumber") {
		t.Fatalf("非数字位置应报 err.noNumber: %q", cs[0].text())
	}
}

// TestClientSync sync on/off 切换房间同步位
func TestClientSync(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/sync off", ps[0])
	if r.Sync {
		t.Fatal("sync off 应关闭同步")
	}
	h.HandleMessageWith("/sync on", ps[0])
	if !r.Sync {
		t.Fatal("sync on 应开启同步")
	}
	h.HandlePlayerSlash("/sync of", ps[0])
	if !r.Sync || !strings.Contains(cs[0].text(), "Usage: /sync <on/off>. Type /help") {
		t.Fatalf("invalid /sync argument changed the room or omitted help: %q", cs[0].text())
	}
}

// TestClientAllmute 全体禁言开关
func TestClientAllmute(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/allmute on", ps[0])
	if !r.MuteAll {
		t.Fatal("allmute on 应开启全体禁言")
	}
	if !strings.Contains(cs[0].text(), "全体禁言") {
		t.Fatalf("应有确认消息: %q", cs[0].text())
	}
	h.HandlePlayerSlash("/allmute of", ps[0])
	if !r.MuteAll || !strings.Contains(cs[0].text(), "Usage: /allmute <on/off>. Type /help") {
		t.Fatalf("invalid /allmute argument changed the room or omitted help: %q", cs[0].text())
	}
	h.HandleMessageWith("/allmute off", ps[0])
	if r.MuteAll {
		t.Fatal("allmute off 应关闭全体禁言")
	}
}

// TestClientAm 混战模式开关
func TestClientAm(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/am on", ps[0])
	if !r.IsMixPlayer {
		t.Fatal("am on 应开启混战")
	}
	h.HandlePlayerSlash("/am of", ps[0])
	if !r.IsMixPlayer || !strings.Contains(cs[0].text(), "Usage: /am <on/off>. Type /help") {
		t.Fatalf("invalid /am argument changed the room or omitted help: %q", cs[0].text())
	}
	h.HandleMessageWith("/am off", ps[0])
	if r.IsMixPlayer {
		t.Fatal("am off 应关闭混战")
	}
}

// TestClientIunit 设置玩家初始单位
func TestClientIunit(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 2)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/iunit 2 5", ps[0])
	if ps[1].StartUnit() != 5 {
		t.Fatalf("iunit 应设置 startUnit=5, got %d", ps[1].StartUnit())
	}

	// 位置不存在
	h.HandleMessageWith("/iunit 99 5", ps[0])
	if !strings.Contains(cs[0].text(), "err.player.no.site") {
		t.Fatalf("位置不存在应报错: %q", cs[0].text())
	}
}

// TestClientAddmoney 开局后加钱
func TestClientAddmoney(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 2)
	ps[0].IsAdmin = true

	// 未开局拒绝
	h.HandleMessageWith("/addmoney 2 100", ps[0])
	if !strings.Contains(cs[0].text(), "err.noStartGame") {
		t.Fatalf("未开局应拒绝: %q", cs[0].text())
	}

	if err := r.StartGame(); err != nil {
		t.Skipf("无模拟内核: %v", err)
	}
	ps[1].SetCredits(10)
	h.HandleMessageWith("/addmoney 2 90", ps[0])
	if ps[1].Credits() != 100 {
		t.Fatalf("加钱后应为 100, got %d", ps[1].Credits())
	}
}

// TestClientVote vote 命令挂起全局投票
func TestClientVote(t *testing.T) {
	h, _, ps, _ := setupClientCommands(t, 2)
	h.HandleMessageWith("/vote gameover", ps[0])
	if global.Vote == nil {
		t.Fatal("vote 应创建全局投票")
	}
}

// TestClientMyid myid 回报玩家 ID
func TestClientMyid(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 1)
	h.HandleMessageWith("/myid", ps[0])
	if !strings.Contains(cs[0].text(), "myid") {
		t.Fatalf("myid 应回报: %q", cs[0].text())
	}
}

// TestClientStatus status 回报版本信息
func TestClientStatus(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 1)
	h.HandleMessageWith("/status", ps[0])
	if !strings.Contains(cs[0].text(), "status.version") {
		t.Fatalf("status 应回报版本: %q", cs[0].text())
	}
}

// TestClientHelp help 列出非 HIDE 命令
func TestClientHelp(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 1)
	h.HandleMessageWith("/help", ps[0])
	out := cs[0].text()
	if !strings.Contains(out, "help") {
		t.Fatalf("help 应列出命令: %q", out)
	}
	// HIDE 命令不出现
	if strings.Contains(out, "credits") {
		t.Fatalf("HIDE 命令 credits 不应出现: %q", out)
	}
}

// TestClientBanFiresEventOnTarget 客户端 ban 对被 ban 的目标玩家触发事件.
//
// 有意修正（作者已批准，2026-11-04）: 上游对发起者触发 (ClientCommands.kt:603-611
// 笔误, 会封禁执行命令的管理员自己), 本测试断言修正后的行为 (DECISIONS D-10).
func TestClientBanFiresEventOnTarget(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 2)
	ps[0].IsAdmin = true

	var firedOn *player.Player
	event.Register(r.EventManage, func(ev *event.PlayerBanEvent) { firedOn = ev.Player })

	h.HandleMessageWith("/ban cp1", ps[0])
	if firedOn == nil {
		t.Fatal("ban 应触发 PlayerBanEvent")
	}
	if firedOn != ps[1] {
		t.Fatalf("事件应落在被 ban 的目标上, got %v", firedOn)
	}
	if !strings.Contains(cs[0].text(), "Ban :") {
		t.Fatalf("应有确认: %q", cs[0].text())
	}
}

// TestClientKickx 按名字踢非管理员
func TestClientKickx(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 2)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/kickx cp1", ps[0])
	if !strings.Contains(cs[0].text(), "Kick :") {
		t.Fatalf("kickx 应有确认: %q", cs[0].text())
	}

	// 目标是管理员时拒绝 (不能踢出管理员)
	ps[1].IsAdmin = true
	h.HandleMessageWith("/kickx cp1", ps[0])
	if !strings.Contains(cs[0].text(), "不能踢出管理员") {
		t.Fatalf("应拒绝踢管理员: %q", cs[0].text())
	}
}

// TestClientStartPermission 非管理员 /start 被拒
func TestClientStartPermission(t *testing.T) {
	h, r, ps, _ := setupClientCommands(t, 1)
	ps[0].IsAdmin = false
	h.HandleMessageWith("/start", ps[0])
	if r.IsStartGame {
		t.Fatal("非管理员不应能开局")
	}
}

// TestClientStartMinPlayer 人数不足 startMinPlayerSize 时拒绝
func TestClientStartMinPlayer(t *testing.T) {
	h, _, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true
	global.ConfigServer.StartMinPlayerSize = 5

	h.HandleMessageWith("/start", ps[0])
	if !strings.Contains(cs[0].text(), "start.playerNo") {
		t.Fatalf("人数不足应拒绝: %q", cs[0].text())
	}
}

// TestClientStartBlockedInLobby 遗留大厅 (CascadeLobby + clientStart 缺省)
// 拒绝客户端开局, 即便是管理员.
func TestClientStartBlockedInLobby(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true
	oldLobby := global.Config.CascadeLobby
	global.Config.CascadeLobby = true
	t.Cleanup(func() { global.Config.CascadeLobby = oldLobby })

	h.HandleMessageWith("/start", ps[0])
	if r.IsStartGame {
		t.Fatal("大厅模式不应能开局")
	}
	if !strings.Contains(cs[0].text(), "err.lobbyNoStart") {
		t.Fatalf("大厅模式应拒绝开局: %q", cs[0].text())
	}
}

// --- /start 门控解耦 (cascadeLobby 与 clientStart, DECISIONS D-26) ---

// gateSim 可成功的模拟内核: 门控放行后能真正置开局状态, 与断言直接对应
type gateSim struct{ running bool }

func (s *gateSim) Start(game.MatchConfig) error { s.running = true; return nil }
func (s *gateSim) Stop() error                  { s.running = false; return nil }
func (s *gateSim) Running() bool                { return s.running }
func (s *gateSim) PlayerCount() int             { return 0 }

// setupStartGateRoom 构造带可用内核的客户端命令环境 (门控测试专用).
//
// 检查线程在开局后会以 0 人立即 gr(), 与断言竞态; 用 NeverEnd 让它空转
// (与 room 测试的 quietCheckThread 同语义).
//
// NeverEnd 时序是刻意的: 先于一切全局量写入置 true (挡掉上一个测试残留的
// 在途检查线程 tick), 最后于一切全局量恢复之后才还原 —— CloseTimeTask
// 无法中断已入池的那一次 tick (timetask 包注释), 若先还原 NeverEnd 再写
// global.ConfigServer, 在途 tick 会穿过空转检查读到写入中的配置 (-race 竞态).
func setupStartGateRoom(t *testing.T) (*cmd.Handler, *room.ServerRoom) {
	t.Helper()

	oldNeverEnd := global.NeverEnd.Load()
	global.NeverEnd.Store(true)
	t.Cleanup(func() { global.NeverEnd.Store(oldNeverEnd) })

	oldCore, oldCfg, oldVote := global.Core, global.ConfigServer, global.Vote
	global.Core = &global.Application{Admin: global.NewAdministration()}
	global.ConfigServer.AutoStartMinPlayerSize = -1
	global.ConfigServer.SaveRePlayFile = false
	global.ConfigServer.OneAdmin = false
	global.ConfigServer.MaxPlayer = 10
	global.ConfigServer.StartMinPlayerSize = -1

	r := room.NewServerRoom(game.NewGameSession("cc-gate", &gateSim{}))
	room.SetDefault(r)
	h := r.ClientHandler
	RegisterClientCommands(h, r)

	t.Cleanup(func() {
		thread.CloseTimeTask(thread.AutoStartTask, nil)
		thread.CloseTimeTask(thread.AutoCheckTask, nil)
		thread.CloseTimeTask(thread.GameOverTask, nil)
		room.SetDefault(nil)
		global.Core, global.ConfigServer, global.Vote = oldCore, oldCfg, oldVote
	})
	return h, r
}

// setStartGate 设置门控两配置并登记恢复
func setStartGate(t *testing.T, lobby bool, clientStart string) {
	t.Helper()
	oldLobby, oldClientStart := global.Config.CascadeLobby, global.Config.ClientStart
	global.Config.CascadeLobby = lobby
	global.Config.ClientStart = clientStart
	t.Cleanup(func() {
		global.Config.CascadeLobby, global.Config.ClientStart = oldLobby, oldClientStart
	})
}

// TestClientStartAllowedInLobbyWithClientStart 子服形态 (大厅 + clientStart=allow):
// 管理员 /start 真正开局 —— "能进能待能开局"的开局侧验收.
func TestClientStartAllowedInLobbyWithClientStart(t *testing.T) {
	setStartGate(t, true, "allow")
	h, r := setupStartGateRoom(t)

	data := player.NewData()
	data.Apply(func(d *player.Data) {
		d.Name = "gate-admin"
		d.ConnectHexID = "gatex0"
	})
	p := r.PlayerManage.AddAbstractPlayer(&clientConn{}, data, nil)
	p.IsAdmin = true

	h.HandleMessageWith("/start", p)
	if !r.IsStartGame {
		t.Fatal("clientStart=allow 时大厅内 /start 应真正开局")
	}
}

// TestClientStartExplicitDeny 非大厅 + clientStart=deny: 即便是管理员也显式
// 拒绝, 提示 err.startDisabled (不是大厅文案), 房间不开局.
func TestClientStartExplicitDeny(t *testing.T) {
	setStartGate(t, false, "deny")
	h, r := setupStartGateRoom(t)

	data := player.NewData()
	con := &clientConn{}
	data.Apply(func(d *player.Data) {
		d.Name = "deny-admin"
		d.ConnectHexID = "denyx0"
	})
	p := r.PlayerManage.AddAbstractPlayer(con, data, nil)
	p.IsAdmin = true

	h.HandleMessageWith("/start", p)
	if r.IsStartGame {
		t.Fatal("clientStart=deny 时不应能开局")
	}
	if !strings.Contains(con.text(), "err.startDisabled") {
		t.Fatalf("显式 deny 应回 err.startDisabled: %q", con.text())
	}
}

// TestClientStartAutoPathGatedByLegacyLobby 自动开局路径 (param=nil,
// AutoStartTask 经同一命令入口): 遗留大厅同样被门控, 不静默开局.
func TestClientStartAutoPathGatedByLegacyLobby(t *testing.T) {
	setStartGate(t, true, "")
	h, r := setupStartGateRoom(t)

	h.HandleMessageWith("/start", nil)
	if r.IsStartGame {
		t.Fatal("遗留大厅的自动开局路径应被门控")
	}
}

// TestClientStartAutoPathAllowedInSubForm 子服形态下自动开局倒计时同样放行
// (与 /start 共用门控): 人数达标后的自动开局不被解耦误伤.
func TestClientStartAutoPathAllowedInSubForm(t *testing.T) {
	setStartGate(t, true, "allow")
	h, r := setupStartGateRoom(t)

	h.HandleMessageWith("/start", nil)
	if !r.IsStartGame {
		t.Fatal("clientStart=allow 时自动开局路径应能开局")
	}
}

// --- 插件开局准入 (契约 v1.2.0 game.start veto 档) ---

// isolatePluginBase 把数据根指到临时目录 (插件配置/outbox 落盘隔离)
func isolatePluginBase(t *testing.T) {
	t.Helper()
	old := file.BasePath()
	file.SetBasePath(t.TempDir())
	t.Cleanup(func() { file.SetBasePath(old) })
}

// installStartGatePlugin 装一个对 game.start 有否决能力 (声明 + 授权) 的假插件
func installStartGatePlugin(t *testing.T, deny bool, reason string) *plugintest.Server {
	t.Helper()
	srv := plugintest.Start(t, deny, reason)
	srv.SetVetoDeclare(true)
	plugintest.Install(t, srv.EntryWithVeto("gate", plugin.EventGameStart))
	return srv
}

// TestClientStartVetoedByPlugin 插件否决开局: 不开局, 理由送达发起管理员,
// 且否决发生在 StartGame 之前
func TestClientStartVetoedByPlugin(t *testing.T) {
	isolatePluginBase(t)
	srv := installStartGatePlugin(t, true, "maintenance window")
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/start", ps[0])

	if r.IsStartGame {
		t.Fatal("否决后不应开局")
	}
	if !strings.Contains(cs[0].text(), "maintenance window") {
		t.Fatalf("否决理由应送达发起管理员: %q", cs[0].text())
	}
	if strings.Contains(cs[0].text(), notPortable) {
		t.Fatal("否决应发生在 StartGame 之前, 不应走到引擎缺失分支")
	}
	if n := srv.RequestsOf("/v1/events/game.start"); n != 1 {
		t.Fatalf("准入咨询应恰好 1 次, got %d", n)
	}
}

// TestClientStartAllowedByPlugin 插件放行: 准入通过, 正常进入 StartGame
func TestClientStartAllowedByPlugin(t *testing.T) {
	isolatePluginBase(t)
	srv := installStartGatePlugin(t, false, "")
	h, _, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/start", ps[0])

	// 测试环境无引擎后端: 走到 notPortable 分支即证明准入已放行并
	// 实际尝试了 StartGame (零回归路径不变)
	if !strings.Contains(cs[0].text(), notPortable) {
		t.Fatalf("放行后应进入 StartGame: %q", cs[0].text())
	}
	if n := srv.RequestsOf("/v1/events/game.start"); n != 1 {
		t.Fatalf("准入咨询应恰好 1 次, got %d", n)
	}
}

// TestClientStartVetoAutoStartPath 自动开局路径 (param=nil, AutoStartTask
// 经同一入口): 否决生效, 无玩家侧呈现, 不 panic
func TestClientStartVetoAutoStartPath(t *testing.T) {
	isolatePluginBase(t)
	installStartGatePlugin(t, true, "auto-start blocked")
	h, r, _, _ := setupClientCommands(t, 1)

	h.HandleMessageWith("/start", nil)

	if r.IsStartGame {
		t.Fatal("否决后不应开局")
	}
}

// seedCustomMaps 把若干自定义地图放进扫描目录并重新登记, 结束时恢复.
//
// 路径常量是 const, 经 file.SetBasePath 把数据根指到临时目录.
func seedCustomMaps(t *testing.T, names ...string) {
	t.Helper()
	tmp := t.TempDir()
	oldBase := file.BasePath()
	file.SetBasePath(tmp)
	if err := os.MkdirAll(filepath.Join(tmp, "data", "maps"), 0o755); err != nil {
		t.Fatalf("建 maps 目录: %v", err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(tmp, "data", "maps", n+".tmx"), []byte("<map/>"), 0o644); err != nil {
			t.Fatalf("写地图 %q: %v", n, err)
		}
	}
	manage.ReadMapAndSave()
	t.Cleanup(func() {
		file.SetBasePath(oldBase)
		manage.ReadMapAndSave() // 用恢复后的路径重扫, 清空测试登记
	})
}

// TestClientMapDefaultRegression 默认图回归: DEF 与内置图名行为不变
func TestClientMapDefaultRegression(t *testing.T) {
	h, r, ps, _ := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/map DEF", ps[0])
	if r.Maps.MapType != game.DefaultMap || r.Maps.MapName != "Crossing Large (10p)" {
		t.Fatalf("DEF 应回到默认图: %v / %q", r.Maps.MapType, r.Maps.MapName)
	}

	h.HandleMessageWith("/map SmallIsland(2p)", ps[0])
	if r.Maps.MapType != game.DefaultMap || r.Maps.MapName != "Small_Island (2p)" {
		t.Fatalf("内置图名应选中默认图: %v / %q", r.Maps.MapType, r.Maps.MapName)
	}
}

// TestClientMapCustomSelect 自定义图按序号 (0 基) 选中
func TestClientMapCustomSelect(t *testing.T) {
	seedCustomMaps(t, "CustomA", "CustomB")
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/map 0", ps[0])
	if r.Maps.MapType != game.CustomMap || r.Maps.MapName != "CustomA" || r.Maps.MapData == nil {
		t.Fatalf("map 0 应选中第一张自定义图: %v / %q / data=%v", r.Maps.MapType, r.Maps.MapName, r.Maps.MapData)
	}
	if !strings.Contains(cs[0].text(), "map.custom.info") {
		t.Fatalf("应提示自定义地图注意事项: %q", cs[0].text())
	}
}

// TestClientMapCustomBadInput 非法输入: 越界序号与非数字
func TestClientMapCustomBadInput(t *testing.T) {
	seedCustomMaps(t, "CustomA")
	h, r, ps, cs := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/map 99", ps[0])
	if !strings.Contains(cs[0].text(), "map.no") {
		t.Fatalf("越界序号应回 map.no: %q", cs[0].text())
	}
	if r.Maps.MapType == game.CustomMap {
		t.Fatal("越界序号不应改变房间地图")
	}

	h.HandleMessageWith("/map abc", ps[0])
	if !strings.Contains(cs[0].text(), "err.noNumber") {
		t.Fatalf("非数字应回 err.noNumber: %q", cs[0].text())
	}
}

// TestClientMapSwitchConsecutive 连续换图: 自定义 -> 自定义 -> 默认
func TestClientMapSwitchConsecutive(t *testing.T) {
	seedCustomMaps(t, "CustomA", "CustomB")
	h, r, ps, _ := setupClientCommands(t, 1)
	ps[0].IsAdmin = true

	h.HandleMessageWith("/map 0", ps[0])
	if r.Maps.MapName != "CustomA" {
		t.Fatalf("第一张应为 CustomA: %q", r.Maps.MapName)
	}
	h.HandleMessageWith("/map 1", ps[0])
	if r.Maps.MapType != game.CustomMap || r.Maps.MapName != "CustomB" {
		t.Fatalf("第二张应为 CustomB: %v / %q", r.Maps.MapType, r.Maps.MapName)
	}
	h.HandleMessageWith("/map DEF", ps[0])
	if r.Maps.MapType != game.DefaultMap {
		t.Fatalf("DEF 应切回默认图: %v", r.Maps.MapType)
	}
}

func TestClientDeniedModerationIsAudited(t *testing.T) {
	h, r, ps, cs := setupClientCommands(t, 2)
	oldWaiting, oldModeration := waitingroom.Default(), moderation.Default()
	manager := waitingroom.NewManager()
	generation := waitingroom.NewGeneration(r.RoomID, r.CreatedAt)
	r.RoomGeneration = generation
	manager.Configure(waitingroom.RoleWaitingRoomHost,
		waitingroom.NewActor(waitingroom.RoleWaitingRoomHost, r.RoomID, generation, waitingroom.DefaultLabelEN))
	waitingroom.SetDefault(manager)
	moderation.SetDefault(moderation.NewManager())
	t.Cleanup(func() {
		waitingroom.SetDefault(oldWaiting)
		moderation.SetDefault(oldModeration)
	})

	ps[0].IsAdmin = false
	h.HandleMessageWith("/kick 2", ps[0])
	if !strings.Contains(cs[0].text(), "err.noAdmin") {
		t.Fatalf("denied player command did not report err.noAdmin: %q", cs[0].text())
	}
	reader, _ := moderation.NewReader("console")
	records, err := moderation.Default().Audit(reader)
	if err != nil || len(records) != 1 {
		t.Fatalf("audit records = %#v, %v", records, err)
	}
	got := records[0]
	if got.Result != moderation.OutcomeDenied || got.Authority != moderation.AuthorityCommand ||
		got.Initiator.ID != ps[0].ConnectHexID() || got.Target.ID != ps[1].ConnectHexID() ||
		got.ExecutorName != waitingroom.DefaultLabelEN {
		t.Fatalf("denied command audit = %#v", got)
	}
}
