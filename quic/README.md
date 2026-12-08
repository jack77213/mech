# mech-wt：WebTransport 代理

浏览器的唯一入口：HTTPS 提供编译好的客户端，WebTransport（HTTP/3 over UDP）承载游戏线路；
代理在 loopback 上用一条 WebSocket 接 C# 服务器。机制、帧映射与丢弃规则见
[`docs/product/systems/net.md`](../docs/product/systems/net.md)，构建、运行、验证与部署见
[`docs/dev/webtransport.md`](../docs/dev/webtransport.md)。

```bash
./dev.sh build                                   # 客户端 -> assets/
./go.sh build                                    # assets/ -> quic/static/，再 go build -> ./mech-wt
./go.sh test                                     # 代理的测试（WebTransport 客户端对一个假上游）
./go.sh vet
./nix.sh build .#mech                            # 服务器 + 代理 + 客户端 -> ./result（nix/mech.nix，一个 closure）

# 战斗：代理在 :6802，上游是 :8010 的 websocket
./mech-wt --listen :6802 --upstream ws://127.0.0.1:8010/ws \
          --cert /etc/mech-wt/fullchain.pem --key /etc/mech-wt/privkey.pem

# 靶场：同一份二进制，另一个端口，上游是 :8011
./mech-wt --listen :6803 --upstream ws://127.0.0.1:8011/ws \
          --cert /etc/mech-wt/fullchain.pem --key /etc/mech-wt/privkey.pem
```

`SIGHUP` 重新加载证书。客户端由 `go:embed` 编进二进制：先 `./dev.sh build`，再 `./go.sh build`。
