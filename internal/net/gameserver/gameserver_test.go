package gameserver

import (
	"encoding/base64"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game"
	"github.com/CoreMatch/Avalon/internal/game/external"
	"github.com/CoreMatch/Avalon/internal/game/room"
	gameio "github.com/CoreMatch/Avalon/internal/io"
	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/io/packettype"
	"github.com/CoreMatch/Avalon/internal/net/core"
)

// --- 测试基建 ---

// mockHelper 记录 conn.* 调用的假内核
type mockHelper struct {
	mu      sync.Mutex
	opens   []string // "room/conn"
	closes  []string
	packets []fwdPacket
	openErr error
}

type fwdPacket struct {
	room, conn string
	ptype      int
	bytes      []byte
}

func (m *mockHelper) ConnOpen(room, conn string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.openErr != nil {
		return m.openErr
	}
	m.opens = append(m.opens, room+"/"+conn)
	return nil
}

func (m *mockHelper) ConnClose(room, conn string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closes = append(m.closes, room+"/"+conn)
	return nil
}

func (m *mockHelper) ConnPacket(room, conn string, p *packet.Packet) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.packets = append(m.packets, fwdPacket{
		room:  room,
		conn:  conn,
		ptype: p.Type.TypeInt(),
		bytes: append([]byte{}, p.Bytes...),
	})
	return nil
}

// captureWriter 捕获发包内容的假传输层 (走 UDP 接缝, 避免真实 TCP)
type captureWriter struct {
	mu      sync.Mutex
	packets []*packet.Packet
	closed  bool
}

func (c *captureWriter) WritePacket(p *packet.Packet) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.packets = append(c.packets, p.Clone())
	return nil
}

func (c *captureWriter) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *captureWriter) IsClosedUDP() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *captureWriter) snapshot() []*packet.Packet {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*packet.Packet, len(c.packets))
	copy(out, c.packets)
	return out
}

// newTestServer 构造一个绑定假内核与假传输层的 GameVersionServer
//
// helper 传 nil 表示无内核场景.
func newTestServer(t *testing.T, h HelperBackend) (*GameVersionServer, *captureWriter) {
	t.Helper()

	// ConfigServer 在独立测试二进制里是零值 (MaxMessageLen=0 会让所有聊天走超长分支),
	// 装上游默认值并在结束时还原.
	oldCfg := global.ConfigServer
	global.ConfigServer = bean.NewServerConfig()
	// 测试隔离: 关掉会落盘的 RePlay 写入与自动开局/进场广告 (事件默认监听会读它们)
	global.ConfigServer.SaveRePlayFile = false
	global.ConfigServer.AutoStartMinPlayerSize = -1
	global.ConfigServer.EnterAd = ""
	global.ConfigServer.StartAd = ""
	t.Cleanup(func() { global.ConfigServer = oldCfg })

	SetHelper(h)
	t.Cleanup(func() { SetHelper(nil) })

	room.SetDefault(room.NewServerRoom(game.NewGameSession("room-test", nil)))
	t.Cleanup(func() { room.SetDefault(nil) })

	w := &captureWriter{}
	ca := core.NewUDPConnectionAgreement(w, NewProtocolProvider(core.ServerProtocol), "127.0.0.1:9999", 5123)
	g := NewGameVersionServer(ca)
	t.Cleanup(func() { connections.remove(g.connID) })
	return g, w
}

// --- 版本常量 (验收: 目标客户端 1.15 / 176) ---

// TestVersionConstants 对应 GameVersionServer.kt:72-90 的常量
func TestVersionConstants(t *testing.T) {
	g, _ := newTestServer(t, nil)

	if got := g.Version(); got != "1.15 RW-HPS" {
		t.Fatalf("Version = %q", got)
	}
	if got := g.SupportedVersionGame(); got != "1.15" {
		t.Fatalf("SupportedVersionGame = %q", got)
	}
	if got := g.SupportedVersionInt(); got != 176 {
		t.Fatalf("SupportedVersionInt = %d", got)
	}
	if g.SupportedVersionBeta() {
		t.Fatal("SupportedVersionBeta 应为 false")
	}
	if got := g.PermissionStatus(); got != core.ServerInitialConnection {
		t.Fatalf("PermissionStatus = %v", got)
	}

	// HeadlessTypeConnect.version = "${Data.SERVER_CORE_VERSION}: 1.0.0"
	if got := NewHeadlessTypeConnect().Version(); got != global.ServerCoreVersion+": 1.0.0" {
		t.Fatalf("TypeConnect Version = %q", got)
	}
}

// --- 连接建立 (验收: conn.open 时机与上游 netEngine.aM.add 一致) ---

// TestConnOpenOnConstruction 连接处理器构造时即向内核登记
func TestAttachBackendNilClearsHelper(t *testing.T) {
	SetHelper(&mockHelper{})
	t.Cleanup(func() { SetHelper(nil) })
	AttachBackend(nil)
	if currentHelper() != nil {
		t.Fatal("detaching the backend left a helper installed")
	}
}

func TestConnOpenOnConstruction(t *testing.T) {
	h := &mockHelper{}
	g, _ := newTestServer(t, h)

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.opens) != 1 {
		t.Fatalf("conn.open 次数 = %d, 期望 1", len(h.opens))
	}
	if h.opens[0] != "room-test/"+g.ConnID() {
		t.Fatalf("conn.open = %q, 期望 room-test/<connID>", h.opens[0])
	}
}

// TestConnOpenFailureDoesNotDropConnection 内核登记失败只记日志, 不断连接
//
// 与上游"引擎未就绪"的表现一致: 握手不会有回应, 超时检测收走连接.
func TestConnOpenFailureDoesNotDropConnection(t *testing.T) {
	h := &mockHelper{openErr: core.ErrNotImplemented}
	g, w := newTestServer(t, h)

	if g.IsDis {
		t.Fatal("conn.open 失败不应断开连接")
	}
	if w.IsClosedUDP() {
		t.Fatal("传输层不应被关闭")
	}
	if connections.get(g.ConnID()) != g {
		t.Fatal("连接仍应在路由表中")
	}
}

// --- 分发 (验收: 帧解析后的包按上游分支处理) ---

// TestProcessConnectForwardsGamePackets 非拦截包经 conn.packet 转给内核
//
// 以握手首包 PREREGISTER_INFO_RECEIVE 为例: 上游同样直接进引擎.
func TestProcessConnectForwardsGamePackets(t *testing.T) {
	h := &mockHelper{}
	g, _ := newTestServer(t, h)
	tc := &HeadlessTypeConnect{con: g}

	payload := []byte{0xCA, 0xFE, 0xBA, 0xBE}
	if err := tc.ProcessConnect(packet.NewPacket(packettype.PREREGISTER_INFO_RECEIVE, payload)); err != nil {
		t.Fatalf("ProcessConnect: %v", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.packets) != 1 {
		t.Fatalf("转发包数 = %d, 期望 1", len(h.packets))
	}
	fp := h.packets[0]
	if fp.room != "room-test" || fp.conn != g.ConnID() {
		t.Fatalf("转发目标 = %s/%s", fp.room, fp.conn)
	}
	if fp.ptype != int(packettype.PREREGISTER_INFO_RECEIVE) {
		t.Fatalf("转发包类型 = %d", fp.ptype)
	}
	if string(fp.bytes) != string(payload) {
		t.Fatalf("转发包负载 = %x", fp.bytes)
	}
}

// bindTestPlayer 给连接绑定一个玩家 (经 helper join 事件).
//
// receiveChat 与上游一致要求玩家已注册. 注意 join 事件默认监听会向在场广播
// player.ent, 调用方若断言回包数量, 应在本函数返回后再取基线.
func bindTestPlayer(t *testing.T, g *GameVersionServer, hexID, name string) {
	t.Helper()
	handleHelperEvent(joinEvent(g.ConnID(), hexID, name, 1))
	if g.Player() == nil {
		t.Fatal("前置: 玩家应已绑定")
	}
}

// TestChatCommandIntercepted 合法客户端命令经聊天进入, 被拦下不转引擎
//
// 对应上游: 命令响应为 valid 时 packet.status = STOPPED.
func TestChatCommandIntercepted(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	bindTestPlayer(t, g, "hex-c", "carl")
	base := len(w.snapshot())

	// 在房间 ClientHandler 上挂一个测试命令
	ran := false
	g.room.ClientHandler.Register("testcmd", "HIDE", func(_ []string, _ any) { ran = true })

	o := gameio.NewGameOutputStream()
	o.WriteString(".testcmd")
	if err := (&HeadlessTypeConnect{con: g}).ProcessConnect(o.CreatePacket(packettype.CHAT_RECEIVE)); err != nil {
		t.Fatalf("ProcessConnect: %v", err)
	}

	if !ran {
		t.Fatal("命令应被执行")
	}
	h.mu.Lock()
	n := len(h.packets)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("合法命令不应转发给引擎, 转发了 %d 个包", n)
	}
	// 命令本身不给客户端回包 (valid 分支只 STOPPED)
	if pkts := w.snapshot(); len(pkts) != base {
		t.Fatalf("合法命令不应有回包, 新增 %d 个", len(pkts)-base)
	}
}

// TestChatNormalForwarded 普通聊天通过检查后转发给引擎 (上游 status 保持 CONTINUE)
func TestChatNormalForwarded(t *testing.T) {
	h := &mockHelper{}
	g, _ := newTestServer(t, h)
	bindTestPlayer(t, g, "hex-n", "nina")

	o := gameio.NewGameOutputStream()
	o.WriteString("hello everyone")
	if err := (&HeadlessTypeConnect{con: g}).ProcessConnect(o.CreatePacket(packettype.CHAT_RECEIVE)); err != nil {
		t.Fatalf("ProcessConnect: %v", err)
	}

	h.mu.Lock()
	n := len(h.packets)
	h.mu.Unlock()
	if n != 1 {
		t.Fatalf("普通聊天应转发给引擎, 转发了 %d 个包", n)
	}
}

// TestChatMaxLenReplies 超长消息回 message.maxLen 系统消息且不转引擎
//
// 对应上游 receiveChat 的 maxMessageLen 分支.
func TestChatMaxLenReplies(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	bindTestPlayer(t, g, "hex-m", "max")
	base := len(w.snapshot())

	old := global.ConfigServer.MaxMessageLen
	global.ConfigServer.MaxMessageLen = 5
	t.Cleanup(func() { global.ConfigServer.MaxMessageLen = old })

	o := gameio.NewGameOutputStream()
	o.WriteString("this message is far too long")
	g.ReceiveChat(o.CreatePacket(packettype.CHAT_RECEIVE))

	pkts := w.snapshot()
	if len(pkts)-base != 1 {
		t.Fatalf("应回一条系统消息, 新增 %d 个包", len(pkts)-base)
	}
	if pkts[base].Type.TypeInt() != int(packettype.CHAT) {
		t.Fatalf("回包类型 = %d, 期望 CHAT", pkts[base].Type.TypeInt())
	}
	h.mu.Lock()
	n := len(h.packets)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("超长消息不应转发给引擎, 转发了 %d 个包", n)
	}
}

// TestChatMuteAllSilenced 全员禁言时聊天被静默拦下 (不回包也不转引擎)
func TestChatMuteAllSilenced(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	bindTestPlayer(t, g, "hex-mu", "mute")
	base := len(w.snapshot())
	g.room.MuteAll = true

	o := gameio.NewGameOutputStream()
	o.WriteString("hi")
	g.ReceiveChat(o.CreatePacket(packettype.CHAT_RECEIVE))

	if pkts := w.snapshot(); len(pkts) != base {
		t.Fatalf("禁言时不应有任何回包, 新增 %d 个", len(pkts)-base)
	}
	h.mu.Lock()
	n := len(h.packets)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("禁言时不应转发给引擎, 转发了 %d 个包", n)
	}
}

// TestDisconnectPacket 客户端 DISCONNECT: 关连接 + 通知内核 + 清路由
func TestDisconnectPacket(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	tc := &HeadlessTypeConnect{con: g}

	if err := tc.ProcessConnect(packet.NewPacket(packettype.DISCONNECT, nil)); err != nil {
		t.Fatalf("ProcessConnect: %v", err)
	}

	if !g.IsDis {
		t.Fatal("IsDis 应置位")
	}
	h.mu.Lock()
	closes := len(h.closes)
	h.mu.Unlock()
	if closes != 1 {
		t.Fatalf("conn.close 次数 = %d, 期望 1", closes)
	}
	if !w.IsClosedUDP() {
		t.Fatal("传输层应被关闭")
	}
	if connections.get(g.ConnID()) != nil {
		t.Fatal("连接应从路由表移除")
	}

	// 上游 isDis 守卫: 重复断开不再动作
	if err := tc.ProcessConnect(packet.NewPacket(packettype.DISCONNECT, nil)); err != nil {
		t.Fatalf("重复 ProcessConnect: %v", err)
	}
	h.mu.Lock()
	closes = len(h.closes)
	h.mu.Unlock()
	if closes != 1 {
		t.Fatalf("重复断开不应再次 conn.close, 次数 = %d", closes)
	}
}

// --- 发包布局 (验收: 与上游字节布局一致) ---

// TestSendKickLayout 对应 sendKick: KICK(reason) + DISCONNECT("kicked")
func TestSendKickLayout(t *testing.T) {
	g, w := newTestServer(t, nil)

	if err := g.SendKick("version mismatch"); err != nil {
		t.Fatalf("SendKick: %v", err)
	}

	pkts := w.snapshot()
	if len(pkts) != 2 {
		t.Fatalf("应发两个包, 实发 %d", len(pkts))
	}

	if pkts[0].Type.TypeInt() != int(packettype.KICK) {
		t.Fatalf("首包类型 = %d, 期望 KICK", pkts[0].Type.TypeInt())
	}
	in := gameio.NewGameInputStreamFromPacket(pkts[0], 0)
	if got := in.ReadString(); got != "version mismatch" {
		t.Fatalf("KICK 原因 = %q", got)
	}

	if pkts[1].Type.TypeInt() != int(packettype.DISCONNECT) {
		t.Fatalf("次包类型 = %d, 期望 DISCONNECT", pkts[1].Type.TypeInt())
	}
	in2 := gameio.NewGameInputStreamFromPacket(pkts[1], 0)
	if got := in2.ReadString(); got != "kicked" {
		t.Fatalf("DISCONNECT 负载 = %q, 期望 kicked", got)
	}
}

// TestSendSystemAndChatMessage 系统消息 / 玩家聊天走包构造器
func TestSendSystemAndChatMessage(t *testing.T) {
	g, w := newTestServer(t, nil)

	if err := g.SendSystemMessage("welcome"); err != nil {
		t.Fatalf("SendSystemMessage: %v", err)
	}
	if err := g.SendChatMessage("hi", "alice", 3); err != nil {
		t.Fatalf("SendChatMessage: %v", err)
	}

	pkts := w.snapshot()
	if len(pkts) != 2 {
		t.Fatalf("应发两个包, 实发 %d", len(pkts))
	}
	for _, p := range pkts {
		if p.Type.TypeInt() != int(packettype.CHAT) {
			t.Fatalf("包类型 = %d, 期望 CHAT", p.Type.TypeInt())
		}
	}
}

// --- 内核 -> 客户端 路由 (验收: 握手响应 / 版本拒绝路径) ---

// TestHandshakeResponseRouted 引擎的握手响应经 Go 路由回客户端
//
// 完整链路: 客户端首包 -> conn.packet 进引擎 -> 引擎回 PREREGISTER_INFO ->
// Go 按 connID 找到连接并发出. 引擎侧的握手逻辑在 helper 内 (上游在 JVM 内),
// 这里模拟引擎的应答包.
func TestHandshakeResponseRouted(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	tc := &HeadlessTypeConnect{con: g}

	// 1. 客户端首包进引擎
	if err := tc.ProcessConnect(packet.NewPacket(packettype.PREREGISTER_INFO_RECEIVE, []byte{0x01})); err != nil {
		t.Fatalf("ProcessConnect: %v", err)
	}

	// 2. 引擎应答 PREREGISTER_INFO
	respBody := []byte("server-info-payload")
	routePacket(externalPacketMessageForTest(g.ConnID(), int(packettype.PREREGISTER_INFO), respBody))

	pkts := w.snapshot()
	if len(pkts) != 1 {
		t.Fatalf("客户端应收到握手响应, 实收 %d 个包", len(pkts))
	}
	if pkts[0].Type.TypeInt() != int(packettype.PREREGISTER_INFO) {
		t.Fatalf("响应类型 = %d, 期望 PREREGISTER_INFO", pkts[0].Type.TypeInt())
	}
	if string(pkts[0].Bytes) != string(respBody) {
		t.Fatalf("响应负载 = %x", pkts[0].Bytes)
	}
}

// TestVersionRejectionForwarded 版本拒绝路径: 引擎拒绝错误版本客户端
//
// 上游由引擎在 PREREGISTER 握手内拒绝 (Go 侧不做版本判定, 见 DECISIONS D-4);
// 拒绝表现为引擎发来 KICK + DISCONNECT, Go 必须原样路由给客户端.
func TestVersionRejectionForwarded(t *testing.T) {
	g, w := newTestServer(t, nil)

	kick := gameio.NewGameOutputStream()
	kick.WriteString("unsupported client version")
	routePacket(externalPacketMessageForTest(g.ConnID(), int(packettype.KICK), kick.GetByteArray()))

	dis := gameio.NewGameOutputStream()
	dis.WriteString("kicked")
	routePacket(externalPacketMessageForTest(g.ConnID(), int(packettype.DISCONNECT), dis.GetByteArray()))

	pkts := w.snapshot()
	if len(pkts) != 2 {
		t.Fatalf("客户端应收到拒绝两连包, 实收 %d", len(pkts))
	}
	if pkts[0].Type.TypeInt() != int(packettype.KICK) || pkts[1].Type.TypeInt() != int(packettype.DISCONNECT) {
		t.Fatalf("拒绝包序列 = %d,%d", pkts[0].Type.TypeInt(), pkts[1].Type.TypeInt())
	}
	in := gameio.NewGameInputStreamFromPacket(pkts[0], 0)
	if got := in.ReadString(); got != "unsupported client version" {
		t.Fatalf("拒绝原因 = %q", got)
	}
}

// TestRoutePacketUnknownConn 未知连接的包只丢弃, 不 panic
func TestRoutePacketUnknownConn(t *testing.T) {
	newTestServer(t, nil) // 路由表里有一个合法连接
	routePacket(externalPacketMessageForTest("no-such-conn", int(packettype.PREREGISTER_INFO), []byte{1}))
	// 到达这里即通过: 无 panic, 无可观察副作用
}

// TestDisconnectAll helper 进程退出时断开全部连接
func TestDisconnectAll(t *testing.T) {
	g1, w1 := newTestServer(t, nil)
	g2, w2 := newTestServer(t, nil)

	disconnectAll()

	if !g1.IsDis || !g2.IsDis {
		t.Fatal("全部连接都应断开")
	}
	if !w1.IsClosedUDP() || !w2.IsClosedUDP() {
		t.Fatal("传输层都应关闭")
	}
	if connections.get(g1.ConnID()) != nil || connections.get(g2.ConnID()) != nil {
		t.Fatal("路由表应清空")
	}
}

// --- 玩家生命周期 (里程碑 2: helper 事件驱动实体链) ---

// joinEvent 构造一条 player.join 事件 (负载为 PlayerProfile JSON)
func joinEvent(conn, hexID, name string, team int) *external.EventMessage {
	data := `{"id":"` + hexID + `","name":"` + name + `","team":` + strconv.Itoa(team) + `,"ready":true,"host":false,"bot":false,"spectator":false}`
	return &external.EventMessage{
		V:     external.ProtocolVersion,
		Type:  external.MsgEvent,
		Gen:   1,
		Event: external.EventPlayerJoin,
		Room:  "room-test",
		Conn:  conn,
		Data:  []byte(data),
	}
}

// TestPlayerJoinEventBindsPlayer player.join 事件创建玩家并绑定到连接
//
// 对应上游引擎经 PlayerConnectX 回调 addAbstractPlayer 的那条路.
func TestPlayerJoinEventBindsPlayer(t *testing.T) {
	h := &mockHelper{}
	g, _ := newTestServer(t, h)

	if g.Player() != nil {
		t.Fatal("join 前 Player 应为 nil")
	}
	if g.Name() != "" || g.RegisterPlayerId() != "" {
		t.Fatal("join 前 Name/RegisterPlayerId 应为空")
	}

	handleHelperEvent(joinEvent(g.ConnID(), "hex-abc", "alice", 2))

	p := g.Player()
	if p == nil {
		t.Fatal("player.join 后应绑定玩家")
	}
	if p.Name() != "alice" || p.ConnectHexID() != "hex-abc" || p.Team() != 2 {
		t.Fatalf("玩家档案 = %q/%q/%d", p.Name(), p.ConnectHexID(), p.Team())
	}
	if g.Name() != "alice" || g.RegisterPlayerId() != "hex-abc" {
		t.Fatalf("连接的 Name/RegisterPlayerId = %q/%q", g.Name(), g.RegisterPlayerId())
	}

	r := room.Default()
	if r.PlayerManage.PlayerGroup.Size() != 1 || r.PlayerManage.PlayerAll.Size() != 1 {
		t.Fatalf("房间玩家数 = %d/%d, 期望 1/1", r.PlayerManage.PlayerGroup.Size(), r.PlayerManage.PlayerAll.Size())
	}
}

// TestPlayerJoinUnknownConn 未知连接的 join 事件只忽略
func TestPlayerJoinUnknownConn(t *testing.T) {
	newTestServer(t, &mockHelper{})
	handleHelperEvent(joinEvent("no-such-conn", "hex-x", "ghost", 1))
	// 无 panic, 且未污染房间
	if r := room.Default(); r.PlayerManage.PlayerGroup.Size() != 0 {
		t.Fatalf("未知连接的 join 不应进房间, 得到 %d", r.PlayerManage.PlayerGroup.Size())
	}
}

// TestDisconnectRemovesPlayer 断开时按上游语义清理玩家
//
// 未开局: 从 playerGroup 与 playerAll 都移除, player.clear 解绑.
func TestDisconnectRemovesPlayer(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	handleHelperEvent(joinEvent(g.ConnID(), "hex-d", "dave", 1))

	r := room.Default()
	p := g.Player()
	if p == nil {
		t.Fatal("前置: 玩家应已绑定")
	}

	g.Disconnect()

	if !g.IsDis {
		t.Fatal("IsDis 应置位")
	}
	if r.PlayerManage.PlayerGroup.Size() != 0 || r.PlayerManage.PlayerAll.Size() != 0 {
		t.Fatalf("未开局断开后玩家应全部移除, 剩 %d/%d",
			r.PlayerManage.PlayerGroup.Size(), r.PlayerManage.PlayerAll.Size())
	}
	if p.Con() != nil {
		t.Fatal("player.clear 应解绑连接")
	}
	if !w.IsClosedUDP() {
		t.Fatal("传输层应关闭")
	}
}

// TestDisconnectViaBasePointerRecoversPlayer EOF/RST 清理路径经基类指针分发
//
// 读循环退出清理 (AcceptorIdleStateTrigger.Clear) 只持有基类指针; Go 无
// 虚方法, 必须经 AbstractNetConnect.SetDisconnect 注入的实现对接到具体
// 断开逻辑. 修复前该路径调到空实现, 异常断连的玩家永久留在房间里.
func TestDisconnectViaBasePointerRecoversPlayer(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	handleHelperEvent(joinEvent(g.ConnID(), "hex-e", "erin", 1))

	r := room.Default()
	if r.PlayerManage.PlayerAll.Size() != 1 {
		t.Fatal("前置: 玩家应在房")
	}

	// 模拟读循环 EOF/RST 退出清理: 只能拿到基类指针
	anc := g.AbstractNetConnect
	anc.Disconnect()

	if !g.IsDis {
		t.Fatal("IsDis 应置位")
	}
	if r.PlayerManage.PlayerGroup.Size() != 0 || r.PlayerManage.PlayerAll.Size() != 0 {
		t.Fatalf("异常断连后玩家应被回收, 剩 %d/%d",
			r.PlayerManage.PlayerGroup.Size(), r.PlayerManage.PlayerAll.Size())
	}
	if !w.IsClosedUDP() {
		t.Fatal("传输层应关闭")
	}
	h.mu.Lock()
	closes := len(h.closes)
	h.mu.Unlock()
	if closes != 1 {
		t.Fatalf("conn.close 次数 = %d, 期望 1", closes)
	}

	// 并发/重复触发只清理一遍 (读循环退出与超时扫描可能同时到达)
	anc.Disconnect()
	h.mu.Lock()
	closes = len(h.closes)
	h.mu.Unlock()
	if closes != 1 {
		t.Fatalf("重复断开不应重复清理, conn.close = %d", closes)
	}
}

// TestDisconnectDuringGameKeepsPlayerAll 对局中断线: 上游保留 playerAll
func TestDisconnectDuringGameKeepsPlayerAll(t *testing.T) {
	h := &mockHelper{}
	g, _ := newTestServer(t, h)
	handleHelperEvent(joinEvent(g.ConnID(), "hex-g", "gina", 1))

	r := room.Default()
	// 置开局状态 (直接改状态壳, 不走 Simulation)
	r.GameSession.IsStartGame = true

	g.Disconnect()

	if r.PlayerManage.PlayerGroup.Size() != 0 {
		t.Fatal("断线后应移出 playerGroup")
	}
	if r.PlayerManage.PlayerAll.Size() != 1 {
		t.Fatalf("对局中断线应保留在 playerAll, 得到 %d", r.PlayerManage.PlayerAll.Size())
	}
}

// --- 注册 (验收: NetStaticData.ProtocolProvider() 不再落到 NullProtocolProvider) ---
// 注册相关测试见 protocolprovider_test.go.

// externalPacketMessageForTest 构造一条引擎 -> Go 的包消息
func externalPacketMessageForTest(conn string, ptype int, data []byte) *external.PacketMessage {
	return &external.PacketMessage{
		V:     external.ProtocolVersion,
		Type:  external.MsgPacket,
		Gen:   1,
		Room:  "room-test",
		Conn:  conn,
		PType: ptype,
		Data:  base64.StdEncoding.EncodeToString(data),
	}
}

// --- helper 世代更替重建房间 (HelperReady 接线) ---

// recordingRecreator 记录重建调用的假后端
type recordingRecreator struct {
	calls     int
	room      string
	maxPlayer int
	err       error
}

func (r *recordingRecreator) RecreateRoom(roomID string, maxPlayer int, generation string) error {
	r.calls++
	r.room = roomID
	r.maxPlayer = maxPlayer
	return r.err
}

// TestHelperReadyRecreatesRoom 新一代 helper 就绪: 按当前房间参数重建
//
// 修复前缺陷: HelperReady 是空实现, 新一代无房, conn.* 全部
// "packet without room" 协议自杀, 只能重启整个 Avalon.
func TestHelperReadyRecreatesRoom(t *testing.T) {
	oldCfg := global.ConfigServer
	global.ConfigServer = bean.NewServerConfig()
	t.Cleanup(func() { global.ConfigServer = oldCfg })

	room.SetDefault(room.NewServerRoom(game.NewGameSession("room-hr", nil)))
	t.Cleanup(func() { room.SetDefault(nil) })

	rec := &recordingRecreator{}
	helperRecreateRoom(rec, 2)

	if rec.calls != 1 {
		t.Fatalf("重建调用次数 = %d, 期望 1", rec.calls)
	}
	if rec.room != "room-hr" {
		t.Fatalf("重建房间 = %q, 期望 room-hr", rec.room)
	}
	if rec.maxPlayer != global.ConfigServer.MaxPlayer {
		t.Fatalf("重建 maxPlayer = %d, 期望 %d", rec.maxPlayer, global.ConfigServer.MaxPlayer)
	}

	// 重建失败不 panic (只记日志), 不影响后续世代
	rec.err = core.ErrNotImplemented
	helperRecreateRoom(rec, 3)
	if rec.calls != 2 {
		t.Fatalf("失败后仍应尝试重建, calls = %d", rec.calls)
	}
}

// TestHelperReadyNoRoom 房间尚未建立时不重建
func TestHelperReadyNoRoom(t *testing.T) {
	room.SetDefault(nil)
	rec := &recordingRecreator{}
	helperRecreateRoom(rec, 2)
	if rec.calls != 0 {
		t.Fatalf("无房间时不应重建, calls = %d", rec.calls)
	}
}

func TestSlashChatIsConsumedBeforeEngineForwarding(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	bindTestPlayer(t, g, "hex-slash", "player")
	var argument string
	g.room.ClientHandler.RegisterWith("echo", "<message...>", "HIDE", func(args []string, _ any) {
		argument = args[0]
	})
	base := len(w.snapshot())
	for _, message := range []string{"/AvAlOn:EcHo\tvalue: with  spaces", "/avalon::echo"} {
		o := gameio.NewGameOutputStream()
		o.WriteString(message)
		if err := (&HeadlessTypeConnect{con: g}).ProcessConnect(o.CreatePacket(packettype.CHAT_RECEIVE)); err != nil {
			t.Fatal(err)
		}
	}
	if argument != "value: with  spaces" {
		t.Fatalf("command argument = %q", argument)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.packets) != 0 {
		t.Fatalf("engine received %d command packets", len(h.packets))
	}
	packets := w.snapshot()
	if len(packets) != base+1 {
		t.Fatalf("client received %d replies, want one", len(packets)-base)
	}
}

func TestDirectChatSignInGuidance(t *testing.T) {
	h := &mockHelper{}
	g, w := newTestServer(t, h)
	bindTestPlayer(t, g, "hex-gate", "player")
	const entry = "https://account.example.net/register"
	old := global.Config.DirectChatSignInURL
	global.Config.DirectChatSignInURL = entry
	t.Cleanup(func() { global.Config.DirectChatSignInURL = old })

	g.room.ClientHandler.Register("blocked", "HIDE", func([]string, any) {
		t.Error("direct player command passed the sign-in gate")
	})
	base := len(w.snapshot())
	for _, message := range []string{"private chat text", "/blocked"} {
		o := gameio.NewGameOutputStream()
		o.WriteString(message)
		if err := (&HeadlessTypeConnect{con: g}).ProcessConnect(o.CreatePacket(packettype.CHAT_RECEIVE)); err != nil {
			t.Fatal(err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.packets) != 0 {
		t.Fatalf("engine received %d chat packets", len(h.packets))
	}
	replies := w.snapshot()[base:]
	if len(replies) != 2 {
		t.Fatalf("client received %d replies, want 2", len(replies))
	}
	for _, reply := range replies {
		data := string(reply.Bytes)
		if !strings.Contains(data, entry) || strings.Contains(data, "private chat text") {
			t.Fatalf("unexpected private reply: %q", data)
		}
	}
}

type admissionGate struct {
	confirmations int
}

func (g *admissionGate) AllowPacket(int) bool { return true }

func (g *admissionGate) ConfirmBattleroom(func(string)) { g.confirmations++ }

func TestBattleroomAdmissionWaitsForRoomAndPluginChecks(t *testing.T) {
	for _, roomFirst := range []bool{true, false} {
		g, _ := newTestServer(t, &mockHelper{})
		gate := &admissionGate{}
		g.ConnectionAgreement.Channel = &core.Channel{Gate: gate}
		first, second := g.ConfirmRoomAdmission, g.ConfirmPluginAdmission
		if !roomFirst {
			first, second = second, first
		}
		first()
		first()
		if gate.confirmations != 0 {
			t.Fatal("a single admission stage confirmed the battleroom")
		}
		second()
		first()
		second()
		if gate.confirmations != 1 {
			t.Fatalf("got %d battleroom confirmations, want 1", gate.confirmations)
		}
	}
}

func TestCutoverLegacyChatDoesNotInvokeLocalCommands(t *testing.T) {
	helper := &mockHelper{}
	g, writer := newTestServer(t, helper)
	bindTestPlayer(t, g, "hex-cutover", "player")

	prior := global.Config.CommandCutover
	global.Config.CommandCutover = true
	t.Cleanup(func() { global.Config.CommandCutover = prior })
	baseline := len(writer.snapshot())
	invocations := 0
	g.room.ClientHandler.Register("example", "HIDE", func(_ []string, _ any) { invocations++ })
	for _, message := range []string{".example", "-example", "_example", "!example", "example", "/example"} {
		o := gameio.NewGameOutputStream()
		o.WriteString(message)
		if err := (&HeadlessTypeConnect{con: g}).ProcessConnect(o.CreatePacket(packettype.CHAT_RECEIVE)); err != nil {
			t.Fatal(err)
		}
	}
	if invocations != 1 {
		t.Fatalf("local command invoked %d times, want 1", invocations)
	}
	helper.mu.Lock()
	defer helper.mu.Unlock()
	if len(helper.packets) != 0 {
		t.Fatalf("helper received %d packets that it would discard", len(helper.packets))
	}
	chats := writer.snapshot()[baseline:]
	messages := []string{".example", "-example", "_example", "!example", "example"}
	if len(chats) != len(messages) {
		t.Fatalf("player received %d chat packets, want %d", len(chats), len(messages))
	}
	for i, chat := range chats {
		if !chat.EqualsType(packettype.CHAT) {
			t.Fatalf("message %d did not use the ordinary chat packet", i)
		}
		if text := gameio.NewGameInputStreamFromPacket(chat, 0).ReadString(); text != messages[i] {
			t.Fatalf("displayed chat = %q, want %q", text, messages[i])
		}
	}
}
