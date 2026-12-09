// Package global 对应 上游 data.global.Data / NetStaticData
package global

import (
	"strings"
	"sync/atomic"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/util/file/load"
	"github.com/CoreMatch/Avalon/internal/util/game/command"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/util/systemprops"
)

// 服务器路径常量 (与原版一致)
const (
	ServerDataPath         = "/data"
	ServerSavePath         = "/data/saves"
	ServerCachePath        = "/data/cache"
	ServerLibPath          = "/data/libs"
	ServerLogPath          = "/data/log"
	ServerPlayerPath       = "/data/player"
	ServerMapsPath         = "/data/maps"
	ServerPluginsPath      = "/data/plugins"
	PluginGameCoreDataPath = "/data/gameData"
	PluginModsPath         = "/data/mods"
	PluginRePlaysPath      = "/data/replays"
)

// 插件默认变量
const (
	// ServerID 自定义包名
	ServerID = "net.corematch.avalon"
	// ServerIDRelay 自定义 RELAY ID
	ServerIDRelay = "net.corematch.avalon.relayCustomMode.Dr"
	// ServerIDRelayGet RELAY 诱骗 UUID-Hex 时的 UUID
	ServerIDRelayGet = "net.corematch.avalon.relayGetUUIDHex.Dr"
	// ServerCoreVersion 服务器主版本
	ServerCoreVersion = "1.0.0"
	// ServerRelayUUID RELAY 使用的 UUID
	ServerRelayUUID = "Dr (dr@der.kim) & Tiexiu.xyz Core Team"

	UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36 Edg/114.0.1823.51"

	// DefaultEncoding 服务器默认编码
	DefaultEncoding = "UTF-8"

	HeadlessName = "Avalon Core Headless"
)

const LineSeparator = "\n"

// 命令处理器
var (
	// ServerCommand 服务端 服务端命令
	ServerCommand = command.NewHandler("")
	// LogCommand 服务端 Log 命令
	LogCommand = command.NewHandler("!")
	// RelayCommand 服务端 Relay 命令
	RelayCommand = command.NewHandler(".")
	// PingCommand Ping 命令
	PingCommand = command.NewHandler("")
)

// HandleServerLine is the entry point for textual operator commands.
func HandleServerLine(line string, reply func(string)) *command.CommandResponse {
	if Config.CommandCutover || strings.HasPrefix(line, "/") {
		return ServerCommand.HandleOperatorSlash(line, reply)
	}
	return ServerCommand.HandleMessageWith(line, reply)
}

// 配置与全局状态
var (
	Config       bean.CoreConfig
	ConfigServer bean.ServerConfig
	ConfigRelay  bean.RelayConfig

	I18NBundle    *load.I18NBundle
	I18NBundleMap = map[string]*load.I18NBundle{}

	// URLData 对应 Data.urlData (URL.ini)
	URLData *load.Ini

	// DefPrint 对应 Data.defPrint
	DefPrint = func(obj string) { log.Clog(obj) }

	Vote          any
	RunPid        int64
	StartServer   bool
	ServerCountry = "EN"

	// NeverEnd 对应 Data.neverEnd (NeverEndGame 插件开关).
	// 检查线程每秒读、运行期可能写, 用原子量避免数据竞态.
	NeverEnd atomic.Bool

	// CascadeGateway 持有 *net/gateway.Gateway (启用 Cascade 后端契约时).
	// 有意修正（作者已批准，2026-11-04）: DECISIONS D-17. 用 any 避免
	// global 反向依赖 net/gateway; 由 app 启动链装配, 命令层按接口断言取用.
	// 未启用时为 nil, 一切行为与现网一致.
	CascadeGateway any
)

// MainParameters 对应 BeanMainParameters
type MainParameters struct {
	NoPrint bool
	NoGui   bool
}

// CreateMainParameters 对应 BeanMainParameters.create
func CreateMainParameters(args []string) MainParameters {
	systemprops.Init(args)
	p := MainParameters{}
	for _, arg := range args {
		switch arg {
		case "-noPrint":
			p.NoPrint = true
		case "-noGui":
			p.NoGui = true
		}
	}
	return p
}

// 全局参数 (由 Main 初始化)
var MainParametersValue MainParameters
