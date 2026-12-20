package app

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game"
	"github.com/CoreMatch/Avalon/internal/game/external"
	"github.com/CoreMatch/Avalon/internal/hosted"
	"github.com/CoreMatch/Avalon/internal/net/gateway"
	"github.com/CoreMatch/Avalon/internal/plugin"
	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/file/plugindata"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// wireHostedOutbox 把托管子进程的持久 outbox 接到长寿侧 (父 hub).
//
// 长寿性不止于"文件还在": 契约要求 deliver 队列活在 manager 侧, 且房间关闭时
// 收件人离线也要最终送达. 两件事一起做 —— 子进程退出即把它的 WAL 搬进父 hub
// 队列, 并清扫上一轮运行残留的孤儿房间目录. hub 未装配时什么都不做: 记录留在
// 持久目录里, 等父进程下次启动接管 (交接缺席不等于丢弃).
func wireHostedOutbox(rooms *hosted.Manager, outboxRoot string) {
	hub := plugin.Default()
	if hub == nil {
		log.Warnf("[Cascade]", "no plugin runtime, hosted outbox reclaim deferred to the next start")
		return
	}
	rooms.SetOutboxReclaim(hub.ReclaimHostedOutbox)
	if moved := hub.ReclaimHostedOutboxes(outboxRoot); moved > 0 {
		log.Clog("[Cascade] reclaimed {0} undelivered event(s) from hosted rooms of a previous run", moved)
	}
}

// loadCascadeGateway 在启用 Cascade 后端契约时装配网关并启动 /v1 控制面.
//
// 有意修正（作者已批准，2026-11-04）: Go Server 作为 Cascade 的后端,
// 方案 B 单房间合规体 (DECISIONS D-17~D-21); 对端信任为三档
// (open/ip/pinned, DECISIONS D-24): 默认裸奔, 可选 IP 白名单或
// IP + 客户端证书指纹. 未启用 (cascadeEnable=false) 时为无操作,
// 行为与现网完全一致.
//
// 启用但配置缺失/非法时返回错误使启动失败 —— 网关是显式配置,
// 不得静默降级 (那会让代理与后端的信任假设错位).
func loadCascadeGateway() error {
	cfg := global.Config
	if !cfg.CascadeEnable {
		return nil
	}

	roomCode := cfg.CascadeRoomCode
	if roomCode == "" {
		roomCode = global.ConfigServer.ServerID
	}

	// 信任三档解析 (DECISIONS D-24): 档位文本 / IP 白名单 / 指纹集,
	// 任一非法都让启动显式失败.
	trustMode, err := gateway.ParseTrustMode(cfg.CascadeTrustMode)
	if err != nil {
		return err
	}
	trustedIPs, err := gateway.ParseIPAllowList(cfg.TrustedCascadeIPs)
	if err != nil {
		return err
	}
	fingerprints, err := gateway.ParseFingerprints(cfg.CascadePinnedFingerprints)
	if err != nil {
		return err
	}

	// jti 一次性账本: 复用 plugindata Bin 存储, 独立文件 (DECISIONS D-19)
	jtiStore, err := plugindata.Open(file.GetFolder("/data").ToFile("CascadeJti.bin"))
	if err != nil {
		log.Warnf("[Cascade]", "jti store decode failed, starting fresh: {0}", err)
	}

	var endpointsPath string
	if cfg.CascadeReportEndpoints {
		endpointsPath = file.GetFolder("/data").ToFile("CascadeEndpoints.json").Path
	}
	var rooms *hosted.Manager
	if cfg.CascadeHostedCapacity > 0 {
		// Persist a fresh lobby's UUID before the Helper can generate a different one.
		if err := global.Core.Settings.Save(); err != nil {
			return err
		}
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		launch, err := hosted.LocalLauncher(hosted.LocalConfig{
			Executable:        executable,
			Root:              filepath.Join(file.BasePath(), "data", "hosted-rooms"),
			GameData:          filepath.Join(file.BasePath(), "data", "gameData"),
			HelperPath:        anchorPath(cfg.GameHelperPath),
			JavaPath:          anchorPath(cfg.JavaPath),
			HelperArgs:        cfg.GameHelperArgs,
			ServerConnectUUID: global.Core.ServerConnectUUID,
			CommandCutover:    cfg.CommandCutover,
			SignInURL:         cfg.DirectChatSignInURL,
		})
		if err != nil {
			return err
		}
		rooms = hosted.NewManager(cfg.CascadeHostedCapacity, launch)
		root := filepath.Join(file.BasePath(), "data", "hosted-rooms")
		// 竞赛子进程的 deliver 档 WAL 落在临时房间目录之外 (Root 之下),
		// 记录活过房间回收; 回执账本同址.
		outboxRoot := filepath.Join(root, "plugin-outbox")
		rooms.SetOutboxRoot(outboxRoot)
		wireHostedOutbox(rooms, outboxRoot)
		if ledger, err := hosted.NewFileLedger(filepath.Join(root, "receipts")); err != nil {
			log.Warnf("[Cascade]", "hosted receipt ledger unavailable, receipts stay in memory: {0}", err)
		} else {
			rooms.SetLedger(ledger)
		}
		// 操作流水线接缝: 检查咨询/策略/预算取自插件事件运行时 (hosted 不依赖
		// plugin 包), 引擎交接走子进程控制面.
		rooms.SetOperationHooks(hosted.OperationHooks{
			Consult: plugin.ConsultOperationCheck,
			Policy:  plugin.OperationPolicyChecks,
			Budget:  plugin.OperationCheckBudget,
			Start:   hosted.HTTPHandoff,
		})
	}
	gw, err := gateway.New(gateway.Config{
		BackendID:          cfg.CascadeBackendID,
		RoomCode:           roomCode,
		CommandCutover:     cfg.CommandCutover,
		RequireChatSignIn:  cfg.DirectChatSignInURL != "",
		TrustMode:          trustMode,
		TrustedIPs:         trustedIPs,
		PinnedFingerprints: fingerprints,
		TLSCert:            cfg.CascadeTLSCert,
		TLSKey:             cfg.CascadeTLSKey,
		ControlAddr:        cfg.CascadeControlAddr,
		EndpointsPath:      endpointsPath,
		HostedRooms:        rooms,
		HelperReady:        helperReadyProbe(),
		// 0 -> gateway 默认 5 秒 (契约 :58)
		PendingTimeout: time.Duration(cfg.CascadePendingTimeoutSec) * time.Second,
	}, gateway.NewJtiStore(jtiStore))
	if err != nil {
		if rooms != nil {
			rooms.Stop()
		}
		return err
	}

	global.CascadeGateway = gw
	previousClose := global.CloseServerHook
	global.CloseServerHook = func() {
		// 竞赛托管子进程被回收 (房关闭 / 在位租约丢失) 且已开赛未结算:
		// match.settled outcome=abandoned 必须先落盘再走拆除流程; 从未开赛的
		// 房没有绑定比赛身份, 这里不产生任何事件 (契约要求).
		if !plugin.AbandonHostedMatch() {
			log.Warnf("[Cascade]", "hosted match settlement was not durable before shutdown")
		}
		gw.Stop()
		if rooms != nil {
			rooms.Stop()
		}
		previousClose()
	}

	// 控制面独立协程常驻; 游戏口的网关挂接在 startnetservice 命令里完成
	// (那里才创建游戏协议的 NetService).
	go func() {
		if err := gw.ServeControl(); err != nil {
			log.Errorf("[Cascade]", "control API exited: {0}", err)
		}
	}()

	log.Clog("[Cascade] gateway enabled: backend={0} room={1} control={2} trust={3}",
		cfg.CascadeBackendID, roomCode, cfg.CascadeControlAddr, trustMode)
	return nil
}

// helperReadyProbe 返回 /v1/health 的 helper 就绪探针 (DECISIONS D-21 修订):
//   - 未配置 helper: 返回 nil, ready 判据维持现状;
//   - 配置了 helper 且已装上: 返回 external.Backend.Ready (非阻塞);
//   - 配置了 helper 但装载失败 (回落无后端): 返回恒 false 探针 ——
//     配置了就必须等 helper 就绪, 装不上则永不就绪 (不静默降级).
func helperReadyProbe() func() bool {
	if strings.TrimSpace(global.Config.GameHelperPath) == "" {
		return nil
	}
	if eb, ok := game.Backend.(*external.Backend); ok {
		return func() bool {
			return eb.Ready() && waitingroom.Ready()
		}
	}
	return func() bool { return false }
}
