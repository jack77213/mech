# WebTransport 代理：构建、运行、验证、部署

> **读者**：维护者（改线路、起代理、在浏览器里验证的人）
> **一句话**：浏览器经一个 Go 代理（`quic/`，产物 `mech-wt`）用 WebTransport 连到 C# 服务器；
> 本页讲怎么把它建出来、跑起来、验证通过，以及上线要满足的条件。
> **代码**：`quic/`（`main.go` 监听与站点、`proxy.go` 会话与快照策略、`inflight.go` 在途记账）、
> `go.sh`、`nix/mech.nix`（closure）、`frontend/src/net/client.js`
> **核对**：1.55.0-webtransport / 2026-12-13

帧怎么走、快照何时丢、`LOSS` 怎么算，归 [../product/systems/net.md](../product/systems/net.md)；
本页只有构建、运行、验证与部署。`./quic/README.md` 只列命令。

## 1. 它在链路里的位置

```
浏览器（frontend/src/net/client.js）
   │  HTTPS  ：页面与静态文件
   │  WebTransport（HTTP/3），地址 https://<host>:6802/wt
   │   ├─ datagrams   ：时钟块、fx、`in`
   │   └─ 单向流      ：快照（一帧一条）、文本通道（一条长驻）
   ▼
mech-wt（Go，自己终结 QUIC；TCP 与 UDP 同端口）
   │  ws://127.0.0.1:8010/ws，一条 WebTransport 会话对应一条 WebSocket
   │  /events/kills 逐事件转发到同一主机的服务器端口
   ▼
C# 服务器（Net/Server.cs 的 ws_endpoint 与 kill_stream_endpoint）
```

代理是对外的唯一入口，服务器的端口只留在 loopback 上。两者必须同机（或同一网络命名空间）：
代理对上行的直通、服务器靠 `st` 量出来的滞后，都以这一段 loopback 没有排队为前提。

上行有一种消息不是浏览器的：代理每丢一帧快照，就给服务器写一条 `{"t":"resync"}`，下一帧
快照因此是整行（[../product/systems/net.md](../product/systems/net.md) §1.3.2）。它不是飞行员在
说话，服务器不拿它当心跳。

服务器自己的 `http://127.0.0.1:8010/` 仍能打开页面，但那一页连不上：会话开在页面的源上，
那里只有服务器，而服务器只在 `ws://.../ws` 上说话。

## 2. 构建

```bash
./dev.sh build        # 客户端 -> assets/
./go.sh build         # assets/ 复制到 quic/static/，再 go build -> ./mech-wt
./go.sh test          # 代理的测试
./go.sh vet
```

* 一律经 `./go.sh`：它从 `flake.nix` 取 Go（`MECH_GO` 指向已装的 Go），把模块缓存与构建缓存
  放在 `.go_tmp/`（已 gitignore），并关掉 cgo——`mech-wt` 是一个静态文件，放到哪台机器上都
  能起。其余参数原样交给 `go`（`./go.sh tidy`、`./go.sh fmt ./...`）。
* `go:embed` 只读自己目录下的文件，所以 `build` 先把 `assets/` 镜像到 `quic/static/`
  （已 gitignore，只留一个 `.keep` 让模块在没有客户端时也能编译）。`assets/index.html`
  不在时 `build` 直接报错；一个没编进页面的二进制在启动时报错退出。
* **bundle 与代理出自同一个 commit**：`go:embed` 是这条规则的执行者。只重建客户端、不重建
  代理，代理发出去的仍是旧 bundle；只重建代理、不重建客户端，代理会把上一次的 bundle 发给
  浏览器。改了 `frontend/` 之后两条命令都要跑。
* `./mech-wt` 在仓库根（已 gitignore）。

### 2.1 一个 closure

```bash
./nix.sh build .#mech     # -> result/bin/MechServer、result/bin/mech-wt
```

`nix/mech.nix` 把服务器、代理（内含客户端）和服务器要用的 .NET 运行时打成一个 closure，
产物是 `./result`（已 gitignore）。三个 derivation 出自同一棵树，各自用 `dev.sh`、`go.sh`、
`dotnet.sh` 从 `flake.nix` 取的同一个工具构建；代理模块的测试（§6.1）在构建里跑。
`result` 引用的路径全在 nix store 里，所以能放下这个 closure 的机器只需要 nix。

`frontend/package-lock.json` 或 `quic/go.sum` 变动后，构建以哈希不符收尾：把报错里 `got:`
的值填回 `nix/mech.nix` 的 `npmDepsHash`、`vendorHash`，再构建一次。

## 3. 运行

```bash
# 战斗
./dotnet.sh run -- --port 8010
./mech-wt --listen :6802 --upstream ws://127.0.0.1:8010/ws \
           --cert <证书链.pem> --key <私钥.pem>

# 靶场（./dev.sh range 起的服务器在 :8011）
./mech-wt --listen :6803 --upstream ws://127.0.0.1:8011/ws \
           --cert <证书链.pem> --key <私钥.pem>
```

页面从 `https://<host>:6802/`（靶场 `:6803/`）打开。

| 参数 | 含义 |
| --- | --- |
| `--listen` | TCP 与 UDP 共用的监听地址，默认 `:6802`。`0` 端口先取一个空闲端口，再把它同时绑给两个协议 |
| `--upstream` | 服务器的 websocket，默认 `ws://127.0.0.1:8010/ws`。`/events/kills` 转发到同一主机与端口 |
| `--cert`、`--key` | TLS 证书链与私钥，PEM；两者都必填，最低 TLS 1.3 |

浏览器打开的是页面的源，所以证书要对该主机名有效，`/wt` 才能开起会话。

一个端口只有一套证书；战斗与靶场是两个进程、两个端口，可以共用同一份证书文件。
每个标签页是一个独立的会话、一个独立的飞行员。

## 4. 证书

* 证书启动时加载一次；之后 `SIGHUP` 让代理重新读这两个文件：续期后的证书从那一刻起服务
  新连接，已开的会话继续用它们握手时的那一张。换证书就是覆盖文件再 `kill -HUP`。
* 开发期最省事的是一张公信链成立的证书（正式域名的，或签给一个只写进 `/etc/hosts` 的名字），
  页面与浏览器都用它，不需要任何浏览器开关。

### 4.1 自签证书与 Chromium

Chromium 对 WebTransport 会话的证书校验与页面是两套：页面能带着 `--ignore-certificate-errors`
打开，会话照样拒绝自签证书，读数是页面状态行 `CONNECTION FAILED`、错误行
`WebTransportError: Opening handshake failed.`，代理一侧若开着 `QUIC_GO_LOG_LEVEL=debug`
能看到浏览器以 `CRYPTO_ERROR 0x12e … certificate unknown` 关连接。

让 Chromium 在开发机上接受一张自签证书的是这两个开关一起用（1.54.2-webtransport / 2026-12-09，
Chrome for Testing 156 实测）：

```bash
chrome --origin-to-force-quic-on=localhost:6802 \
       --ignore-certificate-errors-spki-list=<SPKI> \
       https://localhost:6802/
```

`<SPKI>` 是证书公钥的 SHA-256：

```bash
openssl x509 -in cert.pem -pubkey -noout \
  | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64
```

同一次实测里，把自签 CA 放进浏览器的 NSS 信任库只够页面用，会话仍然被拒。

## 5. 日志

代理的行与服务器同形（`时间 级别 模块: 消息`，模块 `mech.wt`），`tail -f` 两个日志读起来是
一份。每分钟一次的聚合在服务器那一侧（`Perf wire`，见 [checks.md](checks.md) §5）；
代理写的是每个会话的两行：

```
2026-12-07 17:00:14,827 INFO mech.wt: session 3 from [::1]:58925 open
2026-12-07 17:00:52,204 INFO mech.wt: session 3 closed, the browser closed the session, 37.379s open: 339 snapshots, 0 dropped (0 reset), 0 resyncs, 916 datagrams, 273 texts, 395 messages from the browser
```

| 字段 | 读法 |
| --- | --- |
| `snapshots` | 交到快照流上的帧数 |
| `dropped (reset)` | 飞行员没拿到的快照：在槽位里被更新的一帧替换的，括号里是其中在流上被重置的 |
| `resyncs` | 代理为丢掉的快照发给服务器的 `resync`（§1），每丢一帧一条，与 `dropped` 相等 |
| `datagrams` | 时钟块与装得下的 fx |
| `texts` | 文本通道上的 JSON 消息 |
| `messages from the browser` | 直通给服务器的上行消息（datagram 与流都在内） |

`dropped` 长期为 0 而玩家仍读到 `LOSS`，说明是服务器在 hold（[checks.md](checks.md) §5 的
`Perf wire: … Held:`）；`dropped` 在涨，说明浏览器确认得比服务器发得慢，预算在起作用。

## 6. 验证

### 6.1 自动

`./go.sh test` 不起服务器、不开浏览器：一个真的 WebTransport 客户端（quic-go 的）对一个
假的上游 websocket，外加把快照策略与在途记账单独拿出来驱动。它证的是：

* 快照、时钟块、fx、文本各走各的载体，字节不变，文本保序；
* 上行的 datagram 与流逐条到达上游，顺序与内容不变；
* 浏览器不回确认时，一串快照里只有第一帧与最新一帧上线，`loss` 按 1 s 窗口报出来，
  浏览器重新回确认后槽位里的那帧随即发出；
* 丢掉的每一帧快照——槽位里让位的、流上被重置的——上游都收到一条 `{"t":"resync"}`，送出去的
  帧一条也不发；
* 会话一关，上游的 websocket 随之关闭；
* 页面、静态文件的 `Cache-Control` 与 `/events/kills` 的逐事件转发。

客户端那一半在 `./run_tests.sh js`（`tests/frontend/datalink/net.test.mjs`）：流的分帧、
`init` 之前与乱序到达的帧被放过并报给服务器、残差行没有行可落的帧整帧放过并报给服务器
（真帧逐帧核对在 `tests/frontend/net/wire.test.mjs`）、被重置的流不成帧、输入 datagram 的打戳
与热烟边沿连发（含排在在途输入后面的那一次）、读不出的一帧抛给页面的错误行。

### 6.2 靶场手测

```bash
./dev.sh range
./mech-wt --listen :6803 --upstream ws://127.0.0.1:8011/ws --cert … --key …
```

1. `https://<host>:6803/` 打开启动页，版本号是本次构建的，状态行进 `READY`。
2. `DEPLOY`：消息栈读 `DEPLOYED AS <呼号>`，`g.net.seq` 以每秒 15 的速度涨，
   `g.net.tps` 读 30，`g.net.rttMs` 是个数。
3. 双臂开火、按 `Q`：弹体与烟罐出现在快照里。
4. 关页面：代理日志在当秒写出该会话的 `closed` 行。

### 6.3 战斗手测

```bash
./dotnet.sh run -- --port 8010            # 或 ./dev.sh start（带 MECH_DEBUG=1）
./mech-wt --listen :6802 --upstream ws://127.0.0.1:8010/ws --cert … --key …
```

1. 启动页进 `READY`：2 MB 的 init 走文本通道。
2. `DEPLOY`、死亡、重生、在基地发一条 `shop`、击杀一台车：HUD 消息栈逐条出现，服务器日志里
   同一句话（`mech.feed: …`）。
3. `curl -sN https://<host>:6802/events/kills`：先收到 `: mech kills`，之后每 15 s 一条
   `: tick N`，击杀一条一条到达。
4. 服务器不带 `MECH_DEBUG` 起时：关页面后 `: tick N` 停在同一个数上（空服暂停），
   再开页面它继续涨。

### 6.4 无头 Chromium

无头自动化里指针锁定会被拒绝，直接写 `g.input.*`（[browser.md](browser.md)）。软件 WebGL
要有两个开关才有上下文：`--use-angle=swiftshader-webgl --enable-unsafe-swiftshader`。
它画 4 km 的靶场约 15 fps，画 16 km 的战场约 1 fps：一帧超过 0.4 s，输入就断，服务器把这位
飞行员 hold 住（`LOSS 100 %`）。测战斗流程时把绘制让开——
`g.renderer.draw = () => {}`——再走 §6.3 的步骤；画面本身在靶场看。

会话收尾：页面关闭时客户端自己关会话（`pagehide`），代理当秒记 `closed`；自动化里若只杀了
浏览器进程，代理要等 QUIC 空闲超时（30 s）才记那一行。

## 7. 部署（NixOS）

1.55.0-webtransport 落地的是代码、closure 与这份清单；上线动作（证书、防火墙、域名解析、单元装到目标机）尚未执行。

| 事项 | 要求 |
| --- | --- |
| 产物 | `./nix.sh build .#mech` 的 `result`（§2.1）；`nix copy --to ssh://<host> ./result` 把整个 closure 送到目标机 |
| 进程 | 两个进程同一台机器，由单元直接启动：`MechServer --host 127.0.0.1 --port 8010`（`Program.cs` 的默认值是 `0.0.0.0`，所以 `--host` 写明）与 `mech-wt --listen :6802`；`dev.sh` 设的 `MECH_DEBUG` 解锁调试消息并关掉空服暂停，属于开发环境 |
| 端口 | `:6802`（靶场 `:6803`），TCP 与 UDP 同时放行；1023 以上，不需要 `CAP_NET_BIND_SERVICE` |
| 证书 | 证书链与私钥放文件（如 `/etc/mech-wt/fullchain.pem`、`/etc/mech-wt/privkey.pem`），续期后 `SIGHUP` |
| UDP 空闲超时 | 代理每 20 s 发一次 QUIC keepalive，低于 NixOS 默认的 `nf_conntrack_udp_timeout`（30 s）；会话开着时代理本身每秒 30 帧，keepalive 管的是浏览器一侧静默的时刻 |
| 关闭 | `SIGTERM` 关两路监听；每个会话随之结束并关掉自己的 websocket，服务器把飞行员清出场 |
| 回滚 | 代理是部署的一部分：回滚等于换回不经代理的客户端与部署 |
| 同源 | closure 里的服务器、代理、bundle 出自同一棵树（§2.1） |

单元的形态（NixOS 模块；`mech` 是本 flake 的 `packages.<system>.mech`，证书路径按目标机改；
`ExecReload` 即 §4 的 `SIGHUP`）：

```nix
systemd.services.mech = {
  wantedBy = [ "multi-user.target" ];
  serviceConfig = {
    ExecStart = "${mech}/bin/MechServer --host 127.0.0.1 --port 8010";
    Restart = "on-failure";
  };
};

systemd.services.mech-wt = {
  wantedBy = [ "multi-user.target" ];
  after = [ "mech.service" ];
  serviceConfig = {
    ExecStart =
      "${mech}/bin/mech-wt --listen :6802 --upstream ws://127.0.0.1:8010/ws "
      + "--cert /etc/mech-wt/fullchain.pem --key /etc/mech-wt/privkey.pem";
    ExecReload = "${pkgs.util-linux}/bin/kill -HUP $MAINPID";
    Restart = "on-failure";
  };
};

networking.firewall.allowedTCPPorts = [ 6802 ];
networking.firewall.allowedUDPPorts = [ 6802 ];
```

## 8. 陷阱

* **改了 `frontend/` 要重建两样**（§2）。启动页上的版本号只说明 bundle 是新的。
* **只杀了浏览器进程，会话要等空闲超时**（30 s）才收尾；关页面、刷新页面都在当秒收尾。
* **QUIC 的调试日志**：`QUIC_GO_LOG_LEVEL=debug ./mech-wt …` 把每个包打到 stdout，用来分辨
  "浏览器没收到"与"浏览器拒绝了证书"；平时不要开。

## 9. 相关页

* 帧映射、快照丢弃、`LOSS`、拥塞的两层：[../product/systems/net.md](../product/systems/net.md)
* 服务器一侧的分钟读数与日志：[checks.md](checks.md)
* 客户端的分层与帧内顺序：[client.md](client.md)
* 在浏览器里驱动游戏：[browser.md](browser.md)
