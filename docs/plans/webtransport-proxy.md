# 计划：WebTransport 代理（后端协议不变，把线上线路换成 QUIC）

> 状态：已定案，待实施
> 日期：2026-12-03
> 影响面：新增一个 Go 代理进程与一份 patch 过的前端产物；`Net/` 只加一行聚合日志，
> `Core/`、`Systems/`、`Modes/` 零改动

## 1. 问题

线路的全部内容走一条 WebSocket（TCP）连接，因此一个丢段的重传会把它后面**所有**帧一起按住，
这是 `Client.observe`（`Net/Server.cs`）那套 `floor_ms / slack / held_ticks / WINDOW` 存在的原因，
也是 `Client` 构造里的 24 帧出队队列存在的原因。

目标链路是同一国家内的公网，往返 50–100 ms（多数在 50 ms 以内）。**这个延迟上，链路干净的
玩家没有任何可改进的余量**：30 Hz 的 tick 与 15 Hz 的快照已经覆盖了 50–100 ms 的间隔，
客户端按 `1 - exp(-dt * 14)` 插值。因此本计划的收益全部来自**丢包与抖动的尾部**：

* 一个丢段触发重传（RTO 200 ms 起），它后面的每一帧都在同一个字节流里排队。以 66 ms 一帧计，
  一次重传等于丢掉三帧以上的画面，而 datagram 语义下被丢掉的只是那几帧旧状态。
* 24 帧（0.8 s）的出队队列把“链路慢”转成“队列深”，后端只能用 `held` 在构建前丢弃来应对。
* 上行只有一个通道：丢一个段，服务端握着**旧意图**继续跑一个 RTO 的时间。

一句话：延迟不变，坏链路上**僵住再跳**变成**跳一帧**。

## 2. 目标与非目标

目标：

* 丢包发生时丢掉旧帧，而不是让新帧排队。
* 后端的协议、行布局、tier 表、`meta` 组成一字不改。
* 对外只有一个入口：代理同时提供 HTTPS 静态文件与 WebTransport。

非目标：

* 降低带宽。字节数由 `Net/Netcode.cs` 的行宽与分层决定，传输不参与；`Harness/NetCheck.cs`
  的 `whatif()` 已有压缩、半径、步兵 400 m、int16 位姿四组对照，带宽优化在那个实验台上做。
* 修改行布局、分层表、`meta` 形态。
* 自动重连。断线行为与现在一致。
* 浏览器回落。没有 `WebTransport` 的浏览器不能玩，见 §9。

## 3. 决策

**在浏览器与 C# 服务器之间插入一个 Go 进程：它自己终结 QUIC，把 WebTransport 转成
loopback 上的 WebSocket 发给原版服务器，同时对外提供 HTTPS 静态文件。**

这是 split-TCP / 性能增强代理（PEP）的形态，成立的前提是**代理与 C# 服务器同机，后端那一段走
loopback**：NixOS 上是同一台机器的两个进程，k8s 上是同一 pod 的两个容器（共享网络命名空间）。

**后端那套控制器不会被“抹平”。** 代理对上行是字节直通，客户端每帧发来的 `st`（它看到的最新
tick）原样转给 C#，后端在 loopback 上算 `behind = tick - st`，于是它仍然看得见端到端滞后，
`held` 仍然有效。两层控制器作用在不同时间尺度上：服务器按每秒涨 2 ms 的 floor 与会话级 slack
判断，代理按 4–6 kB 的即时在途预算丢弃。二者不冲突，且后者的响应快一个量级。

```
浏览器（patched frontend/src/net/{client,game}.js）
   │  HTTPS  : 页面与静态文件
   │  WebTransport（HTTP/3）
   │   ├─ datagrams   : 时钟块、fx、`in`
   │   └─ 单向流      : 快照、文本通道（init / meta / joined / shop / info）
   ▼
Go 代理（自己终结 QUIC，TCP+UDP 68020）
   │  ws://127.0.0.1:8010/ws，一条 WT 会话对应一条 WS
   ▼
C# 服务器（`Net/Server.cs::ws_endpoint` 不动）
```

代理是唯一对外入口，C# 容器/进程的端口不对外暴露。

## 4. 三个使这件事便宜的既有事实

1. **WS 的消息边界就是帧边界**：`Client.offer(kind, data)` 一次发一条消息。所以
   “一条 WS 消息 = 一条 WebTransport 流”直接成立，代理不需要理解行布局。
2. **帧类型由前 4 字节 magic 唯一确定**：`MECH` / `MECP` / `MECF`（`Net/Netcode.cs`、
   `frontend/src/net/wire.js`）。于是丢弃策略只读 `u32 at 0`，其余部分代理不需要解析。
3. **上行是逐条 JSON**：`t` 决定语义。代理对上行做字节直通，1:1、不合并、不减频——`in`
   每个 tick 都要到，`Client.heard` 的心跳是 `held` 的判据之一。

## 5. 代理职责

| 职责 | 说明 |
| --- | --- |
| 快照只留最新 | 每会话一个槽位；新快照到达即替换旧快照，正在传的旧流被 reset |
| 在途字节预算 | 4–6 kB（约 2 帧）。链路只有 20 kB/s 时不能照发 68 kB/s |
| 时钟块整帧进 datagram | 16 B，永不丢，是 RTT / TPS / `loss` 的唯一样本 |
| `loss` 改写 | 见 §6.4 |
| 文本通道保序 | init 必须先于任何 meta / 快照被应用 |
| 断连即拆 WS | WT 会话一断立刻关后端 WS，否则 `world.remove_player` 不执行，空服暂停也失效 |
| 读循环不阻塞在写循环 | WS 全速读取，写入进槽位；否则 loopback 反向压满后端队列，`dropped` 开始增长 |
| 上行不解读 | 逐条直通，保序 |
| QUIC keepalive | 20–25 s，须小于 UDP 会话超时（NixOS 默认 `nf_conntrack_udp_timeout` 30 s） |
| `/events/kills` 透传 | 反向代理到 `127.0.0.1:8010`，保留 `X-Accel-Buffering: no` 与 `text/event-stream` |
| 静态文件 | `go:embed` 的 `assets/`，并复制 `Net/Server.cs:configure` 中的 `Cache-Control: no-cache`（旧 bundle 配新格式的表现是解码异常，不是连不上） |

## 6. 帧到 WebTransport 的映射

### 6.1 下行

| 帧 | magic | 载体 | 策略 |
| --- | --- | --- | --- |
| 快照 | `MECH` | 单向流，一帧一条 | 只留最新；新帧到达时 reset 未传完的旧流 |
| 时钟块 | `MECP` | datagram | 全部转发，改写 `loss` |
| fx | `MECF` | datagram，超 `maxDatagramSize` 时退回单向流 | 全部转发（服务端已按耳朵过滤） |
| 文本（init / meta / joined / shop / info） | — | **一条长驻单向流**，每条消息 4 B 长度前缀 | 保序；10 Hz 的 meta 不为每条开流 |

`maxDatagramSize` 由库报告（通常约 1200 B）。fx 单帧上限约 1.2 kB，因此“刚好可能超”这一档
必须显式回落到流，不能依赖 fit。

### 6.2 上行

| 消息 | 载体 | 备注 |
| --- | --- | --- |
| `in` | datagram | 实测不到 300 B（含 `lb`、`dg`、`name`）。电平语义，丢了由下一帧覆盖 |
| `in` 中的 `q` | datagram，连发 3 tick | 边沿语义：`Server.cs` 置位 `pl.smoke_q`，`Systems/Smoke.cs` 消费后清除；重复置位在冷却期内无副作用 |
| `join` / `shop` / `respawn` / `debug_*` | 单向流 | 罕见、必须有 |

`lb`（信念点）与 `dg`（地面瞄准点）**留在 datagram 上**：它们每 tick 刷新，本身就是幂等的；
把它们挪到流上会在持锁的整个时段（最需要低延迟的时刻）把输入降级成可靠传输。

### 6.3 快照的丢弃策略

```text
新快照到达
  ├─ 在途字节 < 预算      → 开新流写入；若上一帧的流未传完，reset 它
  └─ 在途字节 ≥ 预算      → 丢弃本帧（计入 loss 的 dropped）
```

被 reset 的流已发出的 2–3 个包被浪费。以 68 kB/s 的规模这项可忽略；改为按 MTU 分片
（见 §12）可以把丢弃粒度降到一片。

### 6.4 `loss` 的定义

代理改写每一帧时钟块的 `u16 at 14`（`net.md` §2.3 的固定偏移）：

```
loss = min(10000, 10000 × dropped / offered)      // 1 s 窗口，30 tick 闭合一次
```

`offered` 是本秒应当转发的快照数（15），`dropped` 是被 §6.3 丢掉的那些。这与 `net.md` §3
现有的语义逐字对应（*这位飞行员上一秒没有发出的快照比例*），所以 HUD 上那个百分数的含义
不变，只换数据来源。QUIC 库报的包丢失率**不适用**：它的粒度是包，会在“一帧都没丢”的干净
链路上读出非零。

后端自己发出的 `loss` 在 loopback 上恒为 0，因此这个字段是必须改写的；`tps` 与 `echo` 保持
服务器原值。

## 7. 前端 patch 的面

两个文件：

* `frontend/src/app/game.js:43`：`('wss://' : 'ws://') + location.host + '/ws'` 改为
  `new WebTransport('https://' + location.host + '/wt')`。
* `frontend/src/net/client.js`：`connect()` 同时读 `datagrams.readable` 与
  `incomingUnidirectionalStreams`；`send()` 按 §6.2 分流；加 `if (!this.ready) return;`
  （datagram 可能先于 `init` 到达）；文本通道按 4 B 长度前缀切消息。

`isFxFrame` / `isPingFrame` / `_snapshot` 三条分支、`rows.js`、`view.js`、`wire.js`
一律不动。

**没有回落**（`Q20`）：`'WebTransport' in window` 为假时，lobby 本地画一条提示并拒绝
`DEPLOY`。这条属于玩家可见的行为，按 §13 记账。

## 8. 部署

### 8.1 NixOS（先做）

两个进程，同一台机器：

```bash
# 后端：协议与逻辑不变，只是不再对外
./dotnet.sh run -- --host 127.0.0.1 --port 8010

# 代理：TCP 与 UDP 同端口，证书走文件
./mech-wt --listen :68020 --upstream ws://127.0.0.1:8010/ws \
          --cert /etc/mech-wt/fullchain.pem --key /etc/mech-wt/privkey.pem
```

* 端口 68020，TCP 与 UDP 同时监听。`https://<host>:68020` 本身就是安全上下文，
  不需要 443，也不需要 `CAP_NET_BIND_SERVICE`。
* 证书启动时加载，`SIGHUP` 重载（换证不断开会话）。
* 防火墙要同时放行 TCP 与 UDP 68020。
* 靶场是同一份二进制、不同端口：`--listen :68021 --upstream ws://127.0.0.1:8011/ws`。
* 开发期页面从 `https://<证书域名>:68020/` 打开（`/etc/hosts` 指向 127.0.0.1），
  证书公信链成立，不需要 `serverCertificateHashes`。

### 8.2 打包

`go:embed` 把 `assets/` 编进二进制，单一产物，**不提供 `--assets` 覆盖**。发布时 bundle 与
代理必须来自同一个 commit：`MechServer.csproj` 的 `<Version>` 由 webpack 打进 bundle，
代理二进制与 C# 二进制同源构建，这是唯一能保证 wire 格式与前端对得上的做法。

C# 侧是否打包 `assets/` 无关紧要：代理不透传静态请求，`Server.find_assets()` 在目录不存在时
正常运行。

### 8.3 k8s（推迟）

后续形态是一个 pod 两个容器（共享 loopback）+ Gateway API 暴露 UDP。未定项见 §12。

## 9. 语义变化与风险

| 项 | 变化 | 处置 |
| --- | --- | --- |
| `held` | 后端仍有效，输入变成端到端 ack 滞后（含代理丢弃造成的滞后） | 不删除，不标定；`net.md` §1.4 改为两层描述 |
| `LOSS` | 来源从“服务器没发的快照”变成“代理丢掉的快照”，含义与窗口不变 | 改写 §6.4 已覆盖；`net.md` §2.3、§3 更新 |
| 服务器 hold 期间的 `LOSS` | 后端只发时钟块时，`LOSS` 可能读 0 % 而画面确实陈旧 | 客户端橙字 `held` 按 tick 间隔判断（`client.js`），覆盖这一档 |
| 浏览器门槛 | 没有 `WebTransport` 就不能玩，且没有 `/ws` 回落 | lobby 提示，§7 |
| 回滚 | 没有运行时开关，回滚等于改部署 | 接受；这是 `Q20` 的选择 |
| 断线 | 没有重连（与现在一致），但原因多了一类（NAT 重绑、UDP 空闲超时） | keepalive 20–25 s；写进 `docs/dev/webtransport.md` |
| 多一跳 | loopback，延迟可忽略 | — |
| 版本漂移 | bundle 与代理必须同 commit | `go:embed` + 同源构建 |

## 10. 验收

主观感受是判据（`Q18`），日志是留档。

1. **基线**：`perf_stats()`（已是每分钟一行 INFO）加一行聚合：本分钟之间有连接的会话数、发生过
   hold 的会话数、`dropped` 总数。上线前先跑一周，留一份基线。
2. **靶场**：`--listen :68021` 指向 `./dev.sh range`，验证静态文件、`init`、文本通道、
   快照流、时钟 datagram、fx datagram、断连拆链、`/events/kills` 透传。
3. **战斗**：`--listen :68020` 指向战斗服，一局完整打完：加入、买装备、死亡重生、换边、
   小地图、击杀流、关页面后世界暂停。
4. **代理自身没有 `--check`**：`Harness/` 在进程内运行，验证模拟而非传输，读数一字不变
   （这是好事）。代理的验证就是上面三项手工流程，加日志里的丢弃计数。

## 11. 阶段

| 阶段 | 内容 | 退出条件 |
| --- | --- | --- |
| P0 | `perf_stats()` 聚合行 | 上线前有一周基线 |
| P1 | Go 代理骨架：`go:embed` 静态、`/events/kills` 透传、上游 WS 客户端、WT 服务端、文本通道 | 靶场页面能打开、能连上、能发输入 |
| P2 | 快照只留最新 + 在途预算 + `loss` 改写 + reset 过期流 | 靶场开火无异常，丢弃计数与预期一致 |
| P3 | 前端两个文件 patch，砍掉 `/ws`，lobby 提示 | 战斗一局完整走通 |
| P4 | NixOS systemd 单元、证书、防火墙、域名解析 | 玩家可以玩到 |

## 12. 推迟项

* **快照按 MTU 分片**（4 B 分片头：tick、片号）。丢弃粒度从“一帧”降到“一片”，需要代理开始
  理解帧头与行宽，是真正的格式耦合点。
* **`tc netem` 验收**：注入 1 % / 3 % 丢包与 233 / 666 ms 延迟，对齐
  `net.md` §5 已有的手测场景。在此之前，代理只按逻辑正确性验收。
* **k8s / Gateway API**：一个 pod 两个容器、UDP 暴露、`externalTrafficPolicy: Local`、
  UDP 空闲超时与连接迁移的支持声明。
* **合成 ack 与 `echo` 改写**：若实测发现后端 `held` 与代理预算互相振荡，再让代理对上行送
  自己的读取位置、对下行改写 `echo`。届时 `net.md` §3 的 `echo` 语义要重写。
* **客户端自动重连**：会给 `pid`、`spawn_mech`、`born_tick`、`st` 的陈旧守卫带来一串语义问题。
* **443 端口**：正式域名接入时再切，只改端口与 systemd 单元。

## 13. 文档与版本

* 新建 `docs/dev/webtransport.md`：如何构建、运行、验证代理（`docs/dev/` 只服务开发期）。
* 新建 `quic/README.md`：只放构建与运行命令，机制描述全部归 `docs/dev/webtransport.md`。
* `AGENTS.md` 第 5 节功能索引加一行指向 `docs/dev/webtransport.md`。
* `docs/product/systems/net.md`：§1.4（拥塞判据改为两层）、§2.3（`LOSS` 来源）、
  §3（`st`/`echo` 直通、`LOSS` 与 `held` 的分工）。
* `docs/product/CHANGELOG.md` 顶部加条目。
* `MechServer.csproj` 版本按 `AGENTS.md` 的版本规则递增第二位（第三位归 0），基准取落地时
  `main` 上的版本。
* 本文件在 P4 落地后清空。

## 14. 代码位置

新建顶层 `quic/`（Go module，自带 `go.mod`）。`MechServer.csproj` 的默认 glob 只收 `.cs`，
不需要额外排除。代理的日志行与服务器同形（`时间 级别 模块: 消息`），
`tail -f` 两个进程的输出即可对照阅读。
