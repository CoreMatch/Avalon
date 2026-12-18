package net

import (
	"context"
	"sync"
	"time"

	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/io/packettype"
	"github.com/CoreMatch/Avalon/internal/net/core"
	"github.com/CoreMatch/Avalon/internal/standalonegyllir"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/util/timeutil"
)

// AcceptorIdleStateTrigger 对应 AcceptorIdleStateTrigger
// 检测 idle 超过阈值的连接并清理
type AcceptorIdleStateTrigger struct {
	AbstractNet *AbstractNet

	connectNum int

	mu sync.Mutex
}

// ChannelActive 对应 channelActive
func (t *AcceptorIdleStateTrigger) ChannelActive() {}

// ChannelUnregistered 对应 channelRegistered -> connectNum.IncrementAndGet
func (t *AcceptorIdleStateTrigger) ChannelUnregistered() {
	t.mu.Lock()
	t.connectNum++
	t.mu.Unlock()
}

// ChannelDisconnected 对应 channelUnregistered -> connectNum.DecrementAndGet
func (t *AcceptorIdleStateTrigger) ChannelDisconnected() {
	t.mu.Lock()
	t.connectNum--
	t.mu.Unlock()
}

// GetConnectSize 对应 connectNum.get
func (t *AcceptorIdleStateTrigger) GetConnectSize() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connectNum
}

// Clear 对应 clear(ctx) 清理连接
func (t *AcceptorIdleStateTrigger) Clear(ch *core.Channel) {
	tc := ch.GetTypeConnect()
	if tc != nil {
		if anc := tc.AbstractNetConnect(); anc != nil {
			anc.Disconnect()
			return
		}
	}
	_ = ch.Close()
}

// TimeoutDetection 对应 TimeoutDetection.checkTimeoutDetection
// 5min 未响应 (inputPassword) 或 3min 未响应 (normal) 即视为超时.
//
// 实测修正: 旧实现拿 ch.LastReceiveMs() (一个"最后收到"时间戳) 当"当前
// 时间"与 anc 的最后收到时间比较 —— 语义错误, 且本函数此前零调用 (死代码):
// 半开连接 (对端进程暴毙 / NAT 断流, 无 RST/FIN, Read 永不报错) 因此
// 永远不会被回收, 玩家永久留在房间里. 现改为与当前时间比较, 并由
// timeoutScanner 周期调用.
func TimeoutDetection(ch *core.Channel) bool {
	idle := timeutil.ConcurrentMillis() - ch.LastReceiveMs()
	tc := ch.GetTypeConnect()
	if tc == nil {
		// 尚未进入协议处理的连接按同款空闲判定, 不秒杀刚进来的连接
		return idle > 180*1000
	}
	anc := tc.AbstractNetConnect()
	if anc == nil {
		return idle > 180*1000
	}
	if anc.ConnectReceiveData.ReceiveBigPacket {
		return false
	}
	if anc.ConnectReceiveData.InputPassword {
		return idle > 300*1000
	}
	return idle > 180*1000
}

// timeoutScanInterval 超时扫描间隔 (上游 checkTimeoutDetection 的周期巡检)
const timeoutScanInterval = 10 * time.Second

// AbstractNet 对应 AbstractNet (Go 版: 抽象启动期行为 + 解码器)
// 与 Netty 版差异: 不用 pipeline, 直接驱动 read 协程 + PacketStream.
type AbstractNet struct {
	protocolProvider core.IProtocolProvider

	IdleTrigger *AcceptorIdleStateTrigger

	// gateway Cascade 网关 (可选): 非 nil 时每条新连接先走
	// mTLS 握手 + CASC 前导 + 会话登记, 再进入常规协议处理
	// (有意修正, 作者已批准, 2026-11-04; DECISIONS D-17/D-18)
	gateway GameGateway

	standalone  *standalonegyllir.Admission
	ingress     context.Context
	stopIngress context.CancelFunc

	// channels 记录本监听器上的存活连接, 供 Close 时统一断开
	channelsMu sync.Mutex
	channels   map[*core.Channel]struct{}

	// scanDone 超时扫描 goroutine 的终止信号
	scanDone     chan struct{}
	scanDoneOnce sync.Once
}

// GameGateway 是游戏端口网关的接缝 (实现方: net/gateway.Gateway).
// 放在消费方定义, 避免 net 反向依赖 gateway 包.
type GameGateway interface {
	// AcceptGame 接管已接受的连接 (TLS+前导+会话); 失败时自行断开并返回 false
	AcceptGame(ch *core.Channel) bool
	// SetReady 标记游戏监听就绪 (health 判据)
	SetReady(v bool)
}

// SetGateway 装配网关 (仅游戏协议监听器使用)
func (n *AbstractNet) SetGateway(gw GameGateway) { n.gateway = gw }

// NewAbstractNet 对应 AbstractNet(protocolProvider).init()
func NewAbstractNet(protocolProvider core.IProtocolProvider) *AbstractNet {
	ctx, cancel := context.WithCancel(context.Background())
	n := &AbstractNet{
		protocolProvider: protocolProvider,
		IdleTrigger:      &AcceptorIdleStateTrigger{},
		channels:         make(map[*core.Channel]struct{}),
		scanDone:         make(chan struct{}),
		ingress:          ctx,
		stopIngress:      cancel,
	}
	go n.timeoutScanner()
	return n
}

// timeoutScanner 周期回收超时连接: 半开连接 (无 RST/FIN) 的 Read 永不
// 报错, 没有巡检就永远走不到读循环的退出清理 (见 TimeoutDetection).
func (n *AbstractNet) timeoutScanner() {
	ticker := time.NewTicker(timeoutScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-n.scanDone:
			return
		case <-ticker.C:
			for _, ch := range n.snapshotChannels() {
				if TimeoutDetection(ch) {
					n.IdleTrigger.Clear(ch)
				}
			}
		}
	}
}

func (n *AbstractNet) snapshotChannels() []*core.Channel {
	n.channelsMu.Lock()
	defer n.channelsMu.Unlock()
	out := make([]*core.Channel, 0, len(n.channels))
	for ch := range n.channels {
		out = append(out, ch)
	}
	return out
}

// trackChannel 登记存活连接
func (n *AbstractNet) trackChannel(ch *core.Channel) bool {
	n.channelsMu.Lock()
	defer n.channelsMu.Unlock()
	if n.ingress.Err() != nil {
		return false
	}
	n.channels[ch] = struct{}{}
	return true
}

// untrackChannel 注销连接
func (n *AbstractNet) untrackChannel(ch *core.Channel) {
	n.channelsMu.Lock()
	delete(n.channels, ch)
	n.channelsMu.Unlock()
}

// ProtocolProvider 对应 abstractNet.protocolProvider
func (n *AbstractNet) ProtocolProvider() core.IProtocolProvider { return n.protocolProvider }

// GetConnectSize 对应 abstractNet.getConnectSize
func (n *AbstractNet) GetConnectSize() int { return n.IdleTrigger.GetConnectSize() }

// HandleChannel 接受一个新连接, 注册并启动 read 协程
//
// 网关模式 (Cascade 后端契约): 连接先经 mTLS 握手 + CASC 前导 +
// 会话登记, 通过后才进入常规协议处理; 任一步失败由网关断开.
func (n *AbstractNet) HandleChannel(ch *core.Channel) {
	if n.gateway != nil {
		if !n.gateway.AcceptGame(ch) {
			return
		}
	} else if n.standalone != nil {
		conn, identity, err := n.standalone.Accept(n.ingress, ch.Conn)
		if err != nil {
			_ = ch.Close()
			return
		}
		ch.Conn, ch.DirectGyllir, ch.DirectIdentity = conn, true, identity
	}
	n.serveChannel(ch, nil)
}

// HandleChannelPeeked 与 HandleChannel 等价, 但先 feed 已 peek 的字节
// 用于 StartMixProtocol 在嗅探后直接送入解码器
func (n *AbstractNet) HandleChannelPeeked(ch *core.Channel, peeked []byte) {
	n.serveChannel(ch, peeked)
}

// serveChannel 读取循环: 解码 -> 分发 -> 退出时清理连接
func (n *AbstractNet) serveChannel(ch *core.Channel, peeked []byte) {
	if !n.trackChannel(ch) {
		_ = ch.Close()
		return
	}
	n.IdleTrigger.ChannelUnregistered()
	handler := NewServerHandler(ch, n)
	dec := NewPacketStream()
	go func() {
		defer func() {
			n.untrackChannel(ch)
			n.IdleTrigger.Clear(ch)
			n.IdleTrigger.ChannelDisconnected()
		}()
		if len(peeked) > 0 {
			ch.RefreshLastAck()
			pkts, closed := dec.Feed(peeked)
			if closed {
				return
			}
			n.dispatchAll(handler, pkts)
		}
		buf := make([]byte, 64*1024)
		for {
			ch.RefreshLastAck()
			readNum, err := ch.Conn.Read(buf)
			if readNum > 0 {
				ch.RefreshLastAck()
				pkts, closed := dec.Feed(buf[:readNum])
				if closed {
					return
				}
				n.dispatchAll(handler, pkts)
			}
			if err != nil {
				return
			}
		}
	}()
}

// dispatchAll 逐包分发
func (n *AbstractNet) dispatchAll(handler func(*packet.Packet) error, pkts []*packet.Packet) {
	for _, p := range pkts {
		if !validPacket(p) {
			continue
		}
		if err := handler(p); err != nil {
			log.Errorf("GamePacket", "handle packet err: {0}", err)
		}
	}
}

// Close 对应 abstractNet.close(): 断开本监听器上的全部存活连接
func (n *AbstractNet) Close() {
	n.stopIngress()
	n.scanDoneOnce.Do(func() { close(n.scanDone) })

	n.channelsMu.Lock()
	chans := make([]*core.Channel, 0, len(n.channels))
	for ch := range n.channels {
		chans = append(chans, ch)
	}
	n.channels = make(map[*core.Channel]struct{})
	n.channelsMu.Unlock()

	for _, ch := range chans {
		if tc := ch.GetTypeConnect(); tc != nil {
			if anc := tc.AbstractNetConnect(); anc != nil {
				anc.Disconnect()
				continue
			}
		}
		_ = ch.Close()
	}
}

// validPacket 检查包是否可处理
func validPacket(p *packet.Packet) bool {
	if p == nil {
		return false
	}
	if p.Type == nil {
		return false
	}
	if p.Type.TypeInt() == int(packettype.NOT_RESOLVED) {
		log.Warn("[GamePacketDecoder] Unknown Protocol")
		return false
	}
	return true
}
