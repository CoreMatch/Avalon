# Avalon Helper Protocol v5

Go 服务端与外部游戏内核（helper，一个 Java 进程）之间的通信协议。

- **权威实现**：`internal/game/external/protocol.go`（Go 侧编解码与校验）。本文档与之
  一一对应；若两者不一致，以 `protocol.go` 为准。
- **helper 侧参考实现**：Avalon-Helper 仓库（SamuelCheston/Avalon-Helper）`Helper/` 模块（`HelperMain.kt` 协议主循环 +
  `GoBridge.kt` 引擎桥接，处理 v5 请求与扩展操作）。构建与部署见
  `README.md`「安装并接入外部游戏内核」。
- **协议版本**：`ProtocolVersion = 5`。握手时版本不一致直接失败，不做尽力兼容。
  升级协议时递增该值。

---

## 传输与线格式

- 通道：helper 子进程的 **stdin / stdout**。Go 侧经 `java [args] <gameHelperPath>` 拉起。
- 编码：**每行一条 JSON，LF 结尾，UTF-8**。
- 游戏包负载：**标准 Base64**（RFC 4648，带填充），与 `java.util.Base64.getEncoder()` 一致。
- JSON 字符串转义：Go 侧序列化关闭了 HTML 转义（地图名可能含 `< > &`），helper 侧
  解析/生成时也应避免额外的 HTML 转义。

### 世代号（gen）

- Go 侧每拉起一个 helper 进程，世代号从 1 递增。
- helper 在握手（`hello`）时学到自己的世代号，此后**每条消息都回带**它。
- Go 侧收到世代号不等于当前世代的消息一律丢弃——用于丢弃上一代 helper 在管道里迟到的
  包，防止串到新一局。

---

## 消息信封

### Go -> helper（请求）

```json
{"v":5,"id":1,"gen":1,"op":"room.start","room":"r1","map":"...","mapPlayer":"...","maxPlayer":10}
```

| 字段 | 说明 |
| --- | --- |
| `v` | 协议版本，恒为 5 |
| `id` | 请求序号，Go 侧单调递增，与应答的 `id` 对齐（必须为正） |
| `gen` | 世代号（必须非 0） |
| `op` | 操作名，见下表 |
| `room` | 房间 ID（`room.*`/`conn.*` 必填） |
| `conn` | 连接 ID，房间内唯一（`conn.*` 必填） |
| `capabilities` | 仅 `hello`（v5）：Go 侧宣告的能力列表；当前为 `waiting_room_host_v1` |
| `generation` | 房间世代（v5）：`room.create` 与 `room.waitingHost` 携带；helper 记录并在 `room.waitingHost` 校验一致 |
| `role` / `label` | 仅 `room.waitingHost`（v5）：`waiting_room_host` 或 `ordinary`，以及已按原生 roster 转义的本地化标签 |
| `map` / `mapPlayer` / `maxPlayer` | `room.start` 的开局参数 |
| `mapType` / `mapFile` | `room.start` 可选（v3 新增）：`mapType` 取 `CustomMap`/`SavedGames`，缺省即默认地图；`mapFile` 为非默认地图的文件名（含后缀，如 `MyMap.tmx`）。文件由 Go 侧在开局前保证已落盘（zip 地图先解包），helper 按 `/SD/rusted_warfare_maps/<mapFile>` 交给引擎装载 |
| `mapSha256` / `mapSize` | `room.start` 必带（v4 新增，仅非默认地图）：地图内容清单。引擎开局会把该文件随 START_GAME 流送给客户端（官方内置通道），helper 在交给引擎前按清单复核盘上字节：缺失应答 `map file missing: <file>`，大小/哈希不符应答 `map content mismatch: <file> (...)`。同名不同内容不当作已有。Go 侧在发送前校验非默认地图必带清单（`validateRequest`） |
| `ptype` / `data` | `conn.packet` 的游戏包类型号与 Base64 负载 |

### helper -> Go（应答 / 主动消息）

所有消息共有判别头 `{"v":5,"type":"...","gen":N}`，按 `type` 分发：

```json
{"v":5,"type":"response","gen":1,"id":1,"ok":true,"running":true,"players":3,"rooms":1}
{"v":5,"type":"packet","gen":1,"room":"r1","conn":"c1","ptype":115,"data":"<base64>"}
{"v":5,"type":"event","gen":1,"event":"player.join","room":"r1","conn":"c1","data":{...}}
{"v":5,"type":"fatal","gen":1,"error":"...","room":"r1"}
```

| type | 说明 |
| --- | --- |
| `response` | 对某次请求的应答，`id` 对齐；`ok` 为 false 时 `error` 给原因 |
| `packet` | 引擎产生、要转发给某客户端连接的游戏包（`room`/`conn`/`ptype` 必填） |
| `event` | 玩家/房间事件（`event`/`room` 必填，玩家级事件还需 `conn`） |
| `fatal` | helper 或其子进程的致命错误（`error` 必填） |

`response` 的扩展字段按操作有效：`running`/`players` 仅 `room.status`，`rooms` 与 `capabilities` 仅 `hello`，`native_row` 仅 `room.waitingHost`。

---

## 操作（Go -> helper）

| op | 必填字段 | 语义 |
| --- | --- | --- |
| `hello` | （无 room/conn） | 握手：校验版本，返回状态（`rooms`=当前房间数）并宣告 `capabilities`；v5 至少包含 `waiting_room_host_v1` |
| `room.create` | room（v5 另带 `generation`） | 创建房间。**幂等**：已存在则返回 OK 并保持原房间；房间或世代变化时清理旧 roster/呈现元数据 |
| `room.destroy` | room | 销毁房间 |
| `room.start` | room（+map/mapPlayer/maxPlayer；v3 起另可选 mapType/mapFile 选自定义地图；v4 起非默认地图必带 mapSha256/mapSize 清单） | 开局（对应 ServerRoom.roomStartGame） |
| `room.stop` | room | 结束当前局（对应 ServerRoom.gr） |
| `room.status` | room | 查询运行状态（`running`）与人数（`players`） |
| `room.waitingHost` | room, role（`waiting_room_host` 时另需 generation, label） | v5：配置等待室系统主机呈现。`generation` 必须与 `room.create` 记录的世代一致，否则 `ok:false`；应答 `native_row` 报告当前原生 roster 是否含 synthetic 主机行。`ordinary` 清除呈现 |
| `conn.open` | room, conn | 登记一条新客户端连接 |
| `conn.close` | room, conn | 关闭一条客户端连接 |
| `conn.packet` | room, conn, ptype（+data） | 把客户端游戏包转给引擎 |

校验规则（Go 侧在发送前拦截，见 `validateRequest`）：
`hello` 不得携带 room/conn；`room.*` 必须带 room；`conn.*` 必须带 room+conn；
`conn.packet` 另需 `ptype>0`。

---

## 事件（helper -> Go，`type:"event"`）

`event` 字段取值与 `data` 负载形状：

| event | 需 conn | data 负载 |
| --- | --- | --- |
| `player.join` | 是 | PlayerProfile |
| `player.leave` | 是 | PlayerProfile |
| `player.update` | 是 | PlayerProfile |
| `chat` | 是 | ChatPayload |
| `command` | 是 | CommandPayload |
| `room.started` | 否 | （无固定负载） |
| `room.stopped` | 否 | （无固定负载） |
| `waiting.host` | 否 | `WaitingHostPayload`：`{"role":"waiting_room_host","generation":"...","label":"...","native_row":true}`（v5） |

### PlayerProfile

```json
{"id":"<玩家唯一标识>","name":"<名字>","team":1,"ready":true,"host":false,"bot":false,"spectator":false}
```

v2-ext 扩展：`room.addai` 应答里的 AI 档案额外携带 **`position`** 字段（0 基整数，
引擎内槽位，指针语义——`0` 必须原样上线）。常规 `player.*` 事件不携带该字段。

### ChatPayload / CommandPayload

```json
{"name":"<发言者/发起者>","text":"<内容>"}
```

---

## v5 变更：等待室系统主机

v5 与 v4 的差异（握手严格版本匹配，不做尽力兼容；Avalon 与 helper 必须作为兼容集合一起升级）：

1. 协议版本从 4 升到 5，`hello` 应答携带 `capabilities`；Go 侧发送
   `"capabilities":["waiting_room_host_v1"]`，helper 至少宣告该能力。缺少能力或版本不匹配
   时 Avalon 将等待室标为未就绪，不接纳人类玩家。
2. `room.create` 可携带房间 `generation`；helper 记录并在 `room.waitingHost` 校验，
   房间或世代变化时清除旧呈现状态。
3. 新增操作 `room.waitingHost` 与事件 `waiting.host`。系统主机角色与人类管理员标记分离：
   等待室中清除人类 `HOST` 标记，在 `TEAM_LIST` 真实槽位范围后追加 presentation-only 记录
   （复用 100 槽上限内的空显示位，饱和时省略并报告 `native_row:false`），绝不创建引擎玩家或发送
   become-server 包。禁用等待室 `room.start`、队伍操作与指向 synthetic 索引的操作。
4. 房间状态 `TEAM_LIST` 写出保留接收方槽位、真实索引、压缩、版本字段与尾部房间设置；
   `SERVER_INFO` 的 host panel grant 保持独立。

回滚注意：v5 与 v4 不兼容。回滚时必须同时回退 Avalon 与 Avalon-Helper 到同一兼容集合，
并先撤回受影响等待室的路由/发布能力；不要在等待室仍承载玩家时混用 v4 helper 与 v5 Avalon。

## 错误约定

- 协议层错误（非法 JSON / 版本不符 / id 不对应 / 空行 / 必填字段缺失）：Go 侧归为
  `external: protocol error`。**未知消息类型视为致命**（静默忽略会让两侧版本悄悄错位）。
- helper 进程退出（管道 EOF 或非 0 退出码）：`external: helper process is not running`。
- 操作失败：应答 `ok:false` + `error` 原因，原样透传到上层日志。

---

## 实现者注意事项

1. `room.create` 必须幂等（Go 侧按世代跟踪房间，但 helper 崩溃重启等时序下仍可能收到
   重复创建，拒绝会导致整条开局链路失败）。
2. 每条消息都要带回正确的 `gen`；握手时记下 Go 给的世代号。
3. 玩家级事件（`player.*`/`chat`/`command`）必须带 `conn`，否则 Go 侧无法定位连接。
4. 游戏包负载一律 Base64；`ptype` 用 Rusted Warfare 协议号（与 `internal/io/packettype` 一致）。
5. 不要在 JSON 里做 HTML 转义。

---

## 扩展操作（protocol v2-ext）

> 设计动机（上游进程内引擎调用为何变成线操作，DECISIONS D-9）：
> `knowledge/0002-game-engine-as-external-dependency.md`。
> 权威实现：`internal/game/external/protocol.go`（操作常量与校验）、
> `internal/game/external/ext.go`（Backend 方法）。

### 版本与向后兼容

- **v2-ext** 是扩展组的沿用名称。当前连接采用 v5 信封、世代号和传输格式。
  扩展包含五个操作名、两个请求字段（`position`、`settings`）与两个应答字段（`result`、`ai`）。
  （前四项为 D-9 扩展；`room.settings` 与 `ai` 应答字段为 Cascade 对接期补充，
  DECISIONS D-15/D-20。）
- **已通过 v5 握手的 helper**收到无法提供的扩展操作时，应答：

  ```json
  {"v":5,"type":"response","gen":1,"id":1,"ok":false,"error":"unsupported"}
  ```

  Go 侧把 `error:"unsupported"` 归一为 `game.ErrUnsupported` 并**降级为空操作、仅记日志**：
  其余 v5 操作继续可用。
- 未配置 helper 时，Go 侧根本不会发起这些操作（走既有降级路径：`ErrNotPortable` /
  空操作 + 日志），行为与扩展引入前一致。

### 扩展操作一览（Go -> helper）

| op | 必填字段 | 语义 |
| --- | --- | --- |
| `room.addai` | room | 让引擎生成一个 AI（对应 `gameScriptMultiPlayer.addAi`）。创建的 AI 档案随应答的 `ai` 字段推回 Go 侧（见下） |
| `room.sync` | room | 引擎全量同步（对应 `gameLinkFunction.allPlayerSync`） |
| `room.removeplayer` | room, position | 按位置移除引擎内的玩家（AI 移除，对应 `playerPrivateData.removePlayer`） |
| `game.result` | room | 查询结算数据（对应 `gameHessData.getGameOverData`） |
| `room.settings` | room, settings | 把房间设置写入引擎 `gameLinkServerData`（Cascade 后端契约的房间门面，DECISIONS D-20） |

校验规则（Go 侧发送前拦截）：五个操作都必须带 `room`；`room.removeplayer` 另需
`position`（**0 基**，0 合法；上游位置即 0..maxPlayer-1）；`room.settings` 的
`settings` 负载至少含一个字段（全空时 Go 侧不发请求）。

### 请求字段扩展

| 字段 | 说明 |
| --- | --- |
| `position` | 仅 `room.removeplayer`：玩家在引擎内的位置（0 基整数）。以指针语义编码——`0` 必须原样上线，不得被当作缺省吞掉 |

```json
{"v":5,"id":4,"gen":1,"op":"room.removeplayer","room":"r1","position":3}
```

| 字段 | 说明 |
| --- | --- |
| `settings` | 仅 `room.settings`：对象负载，字段全为可选，只写提供的项 |

`settings` 负载字段与引擎 `gameLinkServerData` 的对应（helper 侧映射照搬上游
`ClientCommands` 的 credits/nukes/fog/sharedcontrol/startingunits/income 命令）：

| 字段 | 类型 | 引擎字段 | 映射 |
| --- | --- | --- | --- |
| `credits` | int | `credits` | 金额档照上游映射表转引擎档位（0→1、1000→2、2000→3、5000→4、10000→5、50000→6、100000→7、200000→8、4000→0、其余→0） |
| `fog` | int | `fog` | 0=off 1=basic 2=full，原样写入 |
| `income` | float | `income` | 原样写入 |
| `disableNuke` | bool | `nukes` | 否定语义：`nukes = !disableNuke` |
| `sharedControl` | bool | `sharedcontrol` | 原样写入 |
| `startingUnits` | int | `startingunits` | 原样写入 |
| `maxUnits` | int | `maxUnit` | 原样写入 |

```json
{"v":5,"id":5,"gen":1,"op":"room.settings","room":"r1","settings":{"credits":5000,"fog":1,"disableNuke":true}}
```

### 应答字段扩展：`ai`

仅 `room.addai` 有效。登记路径的设计动机（该字段为何是 AI 入房的唯一途径，
DECISIONS D-9）：`knowledge/0001-ai-behavior-runs-in-the-jvm-engine.md`。

```json
{"v":5,"type":"response","gen":1,"id":3,"ok":true,"ai":{
  "id":"AI-zIp74I0J","name":"AI-Hard","team":0,"ready":true,
  "host":false,"bot":true,"spectator":false,"position":0}}
```

- 负载形状为 PlayerProfile + `position`（0 基槽位，指针语义）。
- **引擎没有创建 AI**（无空位，对应上游扫描的静默返回）：应答 `ok:true` 且
  **不带** `ai` 字段，Go 侧不登记。
- 不走 `player.join` 事件：引擎只为真实连接触发 `PlayerJoinEvent`（上游
  `PlayerConnectX`），AI 没有对应事件可搭。

### 应答字段扩展：`result`

仅 `game.result` 有效。**字段与上游 `getGameOverData()` 返回的 `GameOverData` 一一对应**：

```json
{"v":5,"type":"response","gen":1,"id":5,"ok":true,"result":{
  "gameTime":600,
  "allPlayerList":["alice","bob"],
  "winPlayerList":["alice"],
  "mapName":"Crossing Large (10p)",
  "playerData":{
    "alice":{"unitsKilled":12,"buildingsKilled":3,"experimentalsKilled":1,
             "unitsLost":4,"buildingsLost":2,"experimentalsLost":0},
    "bob":{"unitsKilled":4,"buildingsKilled":2,"experimentalsKilled":0,
           "unitsLost":12,"buildingsLost":3,"experimentalsLost":1}
  },
  "replayName":"2026-11-04-1"
}}
```

| 字段 | 说明 |
| --- | --- |
| `gameTime` | 对局时长（秒），对应 `concurrentSecond - startTime` |
| `allPlayerList` | 全部玩家名 |
| `winPlayerList` | 获胜方玩家名 |
| `mapName` | 地图名 |
| `playerData` | 玩家名 -> 战绩键值表，**固定六项**：`unitsKilled` / `buildingsKilled` / `experimentalsKilled` / `unitsLost` / `buildingsLost` / `experimentalsLost` |
| `replayName` | 回放文件名 |

**尚未分出胜负时**（上游 `getGameOverData()` 返回 `null`）：应答 `ok:true` 且**不带**
`result` 字段。Go 侧把它当作"无结算数据"，跳过播报（与上游 `?: return` 一致）。

### Go 侧消费点

| 操作 | 消费方 |
| --- | --- |
| `room.addai` | 控制台/客户端 `addai` 命令 → `PlayerManage.AddAI` → `ServerRoom.AddAI` |
| `room.sync` | `CallManage.SyncAllPlayer`（`addmoney` 等命令收尾的全量同步） |
| `room.removeplayer` | `ServerRoom.RemovePlayer`（AI 移除：引擎侧成功后清房间列表） |
| `game.result` | `CallManage` 检查线程结算播报（`survive.player`），数据暂存房间后随 `ServerGameOverEvent` 发出 |
| `room.settings` | Cascade 后端契约房间门面 `PUT /v1/rooms/{code}/settings` → `ServerRoom.ApplySettings`（`net/gateway`） |
