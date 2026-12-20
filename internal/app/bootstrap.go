// Package app 对应 上游 Main.main.
package app

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/CoreMatch/Avalon/internal/command"
	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game"
	"github.com/CoreMatch/Avalon/internal/game/event"
	"github.com/CoreMatch/Avalon/internal/game/manage"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/invitation"
	"github.com/CoreMatch/Avalon/internal/net"
	"github.com/CoreMatch/Avalon/internal/net/core"
	"github.com/CoreMatch/Avalon/internal/net/gameserver"
	nethttp "github.com/CoreMatch/Avalon/internal/net/http"
	"github.com/CoreMatch/Avalon/internal/net/httpapi"
	"github.com/CoreMatch/Avalon/internal/net/uplist"
	"github.com/CoreMatch/Avalon/internal/plugin"
	"github.com/CoreMatch/Avalon/internal/standalonegyllir"
	"github.com/CoreMatch/Avalon/internal/standalonesignin"
	"github.com/CoreMatch/Avalon/internal/util/file"
	cmd "github.com/CoreMatch/Avalon/internal/util/game/command"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// Start 对应 Main.main 从 SystemSetProperty 到 newThreadCore(inputMonitor) 之间的全部流程
//
// 顺序与原版逐行对应, 每一步的"为什么"写在各段注释里. 没有移植的步骤不是省略,
// 而是明确标注了原因 —— 尤其是插件系统 (batch-1 决定先不做) 与 ASM 字节码改写 (Go 做不到).
func (r *Runtime) Start() error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	r.mu.Unlock()

	// SystemSetProperty.setJlineIdea / setOnlyIpv4 / setAwtHeadless:
	// 三个都是给 JLine 与 AWT 用的 JVM 参数, Go 版没有对应物.

	// Statisticians.addTime("Core.Main")
	global.AddTime("Core.Main")

	// set("TRACK"); Log.set("TRACK")
	log.Set("TRACK")
	// 原版 Log 对象静态初始化时就绑定了日志文件; Go 版需要显式指定目录.
	log.LogPath(global.ServerLogPath)

	// Logger.getLogger("io.netty").level = Level.OFF: 没有 netty, 也没有 JUL 日志器.

	// inputMonitorInit()
	r.initConsole()

	// Initialization() 的构造阶段: 环境检查 + 语言包 + 统计上报定时器.
	// 统计上报 (initGetServerData) 每 60s 连一次 relay.der.kim:6001 上报服务器信息,
	// 是一条对外遥测通道, 不属于服务器自身逻辑, 这里不移植.
	checkEnvironment()
	if err := loadLang(); err != nil {
		return err
	}

	log.Clog(tr("server.login"))
	log.Clog("Load ing...")

	global.Config = bean.StringToCoreConfig()
	coreConfigFile := bean.CoreConfigFile()
	startupConfig, _ := coreConfigFile.ReadFileBytes()
	global.ConfigServer = bean.StringToServerConfig()
	global.ConfigRelay = bean.StringToRelayConfig()

	// 核心配置取值合法性 (如 clientStart 三态): 非法显式失败, 不带着错误语义运行
	if err := bean.ValidateCoreConfig(global.Config); err != nil {
		return err
	}

	standaloneSignIn := global.Config.StandaloneAccounts
	var accounts *standalonesignin.Service
	if standaloneSignIn != nil {
		var err error
		accounts, err = standalonesignin.New(standaloneSignIn.CoreURL, standaloneSignIn.ClientID,
			os.Getenv("AVALON_STANDALONE_CORE_SECRET"), filepath.Join(file.BasePath(), "data", "standalone-account-links"))
		if err != nil {
			return fmt.Errorf("standalone sign-in: %w", err)
		}
	}
	standalonesignin.SetDefault(accounts)

	var gyllir *standalonegyllir.Admission
	if cfg := global.Config.StandaloneGyllir; cfg != nil {
		key, err := hex.DecodeString(os.Getenv("AVALON_STANDALONE_GYLLIR_IDENTITY_KEY"))
		if err != nil || len(key) != 32 {
			return fmt.Errorf("AVALON_STANDALONE_GYLLIR_IDENTITY_KEY must encode 32 bytes in hexadecimal")
		}
		gyllir, err = standalonegyllir.New(*cfg, os.Getenv("AVALON_STANDALONE_GYLLIR_CORE_SECRET"), key)
		if err != nil {
			return fmt.Errorf("standalone Gyllir: %w", err)
		}
	}
	standalonegyllir.SetDefault(gyllir)

	// 进程外插件 hub (ADR-0006): 配置校验 + 首轮 manifest 协商 + 启动投递
	// worker. 配置缺失/非法显式失败; 插件不可达只会在准入时 fail-open,
	// 不阻塞启动. 未配置插件时 hub 空转, 行为与现网完全一致.
	hub, err := plugin.Load()
	if err != nil {
		return err
	}
	plugin.SetDefault(hub)
	// player.kicked 审计 (契约 v1.2.0): 单一踢出咽喉点 -> observe 发射.
	// 钩子全局生效 (不挂房间总线), 须在玩家可能出现前装好.
	plugin.RegisterPlayerKickAudit()
	prevPluginHook := global.CloseServerHook
	global.CloseServerHook = func() {
		prevPluginHook()
		hub.Close()
	}

	// 原版房间由游戏模块加载时创建 (HeadlessModuleManage.hps.room);
	// Go 版没有游戏模块, 这里建一个绑定 game.Backend 的空房间,
	// 让 start / hi / version 有确定的对象可读. 没有后端时 start 会返回 ErrNotImplemented.
	//
	// 后端必须在建房间之前装好: 房间在构造时就把 game.Backend 取走了.
	// 对应原版的哪一行: 没有 —— 原版的内核在进程内, 见 loadSimulation 的说明.
	game.SetBackend(loadSimulation())

	// helper (JVM) 退出时其 Administration 保存池会按 Java 侧 Bean 字段集
	// 整文件重写 Config.json / ConfigServer.json —— Java Bean 没有
	// gameHelperPath/javaPath/gameHelperArgs 等 Go 独有键, 重写即丢键,
	// 下次启动将装不上游戏内核. loadSimulation 已把 backend.Close 挂进
	// CloseServerHook (terminate 会等待 helper 进程退出), 这里再包一层:
	// 钩子末尾 (helper 已退出) 由 Go 最后写回配置, 保住两侧字段集并集.
	prevHook := global.CloseServerHook
	global.CloseServerHook = func() {
		// Capture operator edits before the helper writes its own copy on exit.
		pendingConfig, err := coreConfigFile.ReadFileBytes()
		prevHook()
		if err == nil && !bytes.Equal(pendingConfig, startupConfig) {
			if err := os.WriteFile(coreConfigFile.Path, pendingConfig, 0o644); err != nil {
				log.Errorf("Config", "could not preserve the updated core configuration: {0}", err)
			}
		} else {
			bean.SaveCoreConfig(global.Config)
		}
		bean.SaveServerConfig(global.ConfigServer)
	}

	// 建房准入 (ADR-0006 room.create): 插件可否决启动期单例房间的创建.
	// 否决 = 启动失败并给出可读理由; 插件超时/不可达 = 放行 (fail-open).
	// 单房间模型下这是唯一一次 "server" 种类的准入 (其余两条路径在
	// Cascade 门面与 relay 建房).
	if decision := plugin.AdmitRoomCreate(plugin.RoomCreateRequest{
		Kind:        plugin.KindServer,
		Code:        global.ConfigServer.ServerID,
		MaxPlayers:  global.ConfigServer.MaxPlayer,
		CreatorName: "console",
	}); !decision.Allowed {
		return fmt.Errorf("room creation vetoed by plugin %q: %s", decision.Plugin, decision.Reason)
	}

	// ServerRoom 在 GameSession 状态壳之上装配玩家/广播/命令实体链 (里程碑 2).
	r.Session = room.NewServerRoom(game.NewGameSession(global.ConfigServer.ServerID, game.Backend))
	// 连接层经 room.Default() 取单例房间, 对应上游
	// HeadlessModuleManage.hessLoaderMap[classLoader].room 的取用路径.
	room.SetDefault(r.Session)

	// Waiting-room system actor: explicitly selected from the designated lobby
	// and room identity before any human can be admitted. The actor never enters
	// the player manager, engine, capacity or plugin sessions.
	role := waitingroom.SelectRole(global.Config)
	generation := waitingroom.NewGeneration(r.Session.RoomID, r.Session.CreatedAt)
	r.Session.RoomGeneration = generation
	manager := waitingroom.NewManager()
	if role == waitingroom.RoleWaitingRoomHost {
		manager.Configure(role, waitingroom.NewActor(role, r.Session.RoomID, generation, waitingroom.Label(global.Config)))
	} else {
		manager.Configure(waitingroom.RoleOrdinary, waitingroom.Actor{})
	}
	waitingroom.SetDefault(manager)
	invitation.SetDefault(invitation.NewManager())
	r.Session.AfterStart = func() error { return gameserver.ApplyWaitingRoomHost() }

	if gyllir != nil {
		if err := startStandaloneProjection(gyllir, r.Session); err != nil {
			return err
		}
		if _, err := startStandalonePublisher(gyllir, r.Session); err != nil {
			return err
		}
	}

	// game.over 订阅 (ADR-0006): 对局结束后把结算事件推给全部插件 (异步).
	plugin.RegisterRoomEvents(r.Session)
	if global.Config.CascadeHostedCreatorID != "" {
		event.Register(r.Session.EventManage, func(*event.ServerGameOverEvent) {
			go r.Core.Exit(nil)
		})
		event.Register(r.Session.EventManage, func(ev *event.PlayerLeaveEvent) {
			if player, ok := ev.Player.Con().(interface{ IsHostedCreator() bool }); ok && player.IsHostedCreator() {
				go r.Core.Exit(nil)
			}
		})
	}

	// Cascade 后端契约装配 (方案 B, DECISIONS D-17~D-21): 启用时建网关并
	// 起 /v1 控制面; 未启用时无操作. 材料缺失会使启动失败 (显式配置不降级).
	if err := loadCascadeGateway(); err != nil {
		return err
	}

	// startInit() + loadLib()
	startInit(r.Core.Settings)
	loadLib()

	log.Clog(tr("server.hi"))
	log.Clog(tr("server.project.url"))
	log.Clog(tr("server.thanks"))

	// HeadlessProxyClass(): 在 JVM 内用 ASM 改写 rusted-warfare.jar 的字节码.
	// Go 进程无法执行 Java 字节码, 也没有等价的字节码改写手段 —— 见 game.Simulation 的说明.

	// 命令加载
	log.LoadStatusLog("server.load.command", func() {
		command.Register(global.ServerCommand, global.PingCommand, r.deps())
		// 对应上游引擎模块加载时的 ClientCommands(room.clientHandler):
		// 客户端聊天 "/" 命令挂到房间自己的 Handler 上.
		registerHeadlessPlayerCommands(r.Session.ClientHandler, r.Session)
	})

	// 插件系统 (server.load.plugin / runOnEnable / server.load.plugin.command / runInit)
	// 插件加载框架本身 (JVM 类加载) 不移植; 原内置插件承载的具体功能以普通 Go
	// 代码内建, 在此按上游插件阶段的时序接线 (里程碑 5):
	//   - UpList: runRegisterCoreCommands -> uplist.RegisterCommands
	//             runRegisterServerClientCommands / runRegisterEvents 对应
	//             上游在 ServerHessLoadEvent 时的接线, Go 版收敛到建房后一次性完成
	//   - HttpApi: runOnEnable -> httpapi.Register (WebData 路由),
	//              registerEvents -> httpapi.RegisterRoomEvents (结算缓存)
	uplist.RegisterCommands(global.ServerCommand)
	uplist.RegisterRoomEvents(r.Session)
	// 有意修正（作者已批准，2026-11-04, DECISIONS D-22）: uplistEnable=false
	// 时在启动日志明确说明自报已关闭及原因. 默认 true 时不打印, 行为与现网一致.
	if !global.Config.UplistEnable {
		log.Clog("UPLIST 自报已按配置关闭 (uplistEnable=false); RW 官方服务器列表上报待 Cascade 侧以公网地址接管 (DECISIONS D-22)")
	}
	httpapi.Register(nethttp.DefaultWebData)
	httpapi.RegisterRoomEvents(r.Session)

	// Event 加载
	log.LoadStatusLog("server.load.events", func() {
		// 对应原版 addGlobalEventManage(EventGlobal()) + runRegisterGlobalEvents().
		r.registerEventGlobal()
	})

	log.Set(global.Config.Log)

	log.LoadStatusLog("server.load.maps", func() {
		manage.ReadMapAndSave()
	})

	log.LoadStatusLog("server.load.service", func() {
		loadService()
	})

	// 加载完毕
	log.Clog(tr("server.load.end", global.ComputeTime("Core.Main")))
	r.Events.ServerLoad()

	// 默认直接启动服务器
	if line := global.Config.DefStartCommand; line != "" {
		resp := global.HandleServerLine(line, global.DefPrint)
		if resp != nil && resp.Type != cmd.NoCommand && resp.Type != cmd.Valid {
			log.Clog(tr("server.start.defCommand"))
		}
	}

	// 对应 Threads.newThreadCoreNet { if (Data.config.webPort != 0) { ... } }
	if global.Config.WebPort != 0 {
		go func() {
			web := net.NewNetService(net.CoreID(), manage.AddProtocolProvider(core.HttpProtocol, "CoreWebService"))
			web.OpenPort(global.Config.WebPort)
		}()
	}

	return nil
}

func registerHeadlessPlayerCommands(handler *cmd.Handler, session *room.ServerRoom) {
	command.RegisterClientCommands(handler, session)
	uplist.RegisterClientCommands(handler)
}
