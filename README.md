![CloakRelay 标志：两个端点通过中央带锁的盾牌相连](assets/cloakrelay-mark.svg)

# CloakRelay

内网团队共用一个 HTTP/HTTPS 代理地址和共享密码；真实上游代理的账号密码只留在中转机上，不会发给客户端，也不会出现在日志和状态接口里。

**[快速开始](#快速开始)** · [工作原理](#工作原理) · [团队代理设置](#团队代理设置) · [日常运维](#日常运维) · [安全边界与限制](#安全边界与限制)

CloakRelay 是给内网管理员用的单文件中转代理。上游代理账号只在少数管理员手里时，成员只需要内网地址、端口和一个共享密码；轮换密码或切换上游都不必逐台重配客户端。

## 快速开始

需要 Go 1.23+ 来构建（运行时是单个可执行文件，没有外部依赖），以及一个上游 HTTP/HTTPS 代理地址和真实账号；如果这台机器能直接出网，也可以用默认的 `direct` 模式。

1. 构建可执行文件：

   ```sh
   go build -o cloakrelay .
   ```

2. 生成配置，把示例上游换成真实地址和账号：

   ```sh
   ./cloakrelay init -c cloakrelay.yaml \
     --upstream "http://ops:sample-pw@10.0.0.1:3128"
   ```

   成功时会打印生成的共享密码和团队代理 URL（形如 `http://team:<共享密码>@<内网IP>:8080`）。

3. 校验配置：

   ```sh
   ./cloakrelay check -c cloakrelay.yaml
   ```

   看到 `OK`、脱敏后的上游地址 `http://10.0.0.1:3128` 和 `credentials: true` 即配置有效。

4. 启动中转：

   ```sh
   ./cloakrelay serve -c cloakrelay.yaml
   ```

   日志出现 `CloakRelay started` 即启动成功。下一步：把 `init` 打印的代理 URL 和共享密码发给团队，按[团队代理设置](#团队代理设置)配置。

<details>
<summary>Windows 构建、默认直连模式与已有配置</summary>

从 Linux 交叉编译 Windows 单文件：

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=1.0.0" -o cloakrelay.exe .
```

在 Windows 上构建则运行 `go build -o cloakrelay.exe .`，后续命令把 `./cloakrelay` 换成 `cloakrelay.exe`。

不需要上游代理时，`init` 省略 `--upstream` 即使用 `direct` 模式；也可以之后编辑 `cloakrelay.yaml` 的 `upstreams` 和 `active_upstream`，或用 `cloakrelay upstream add` 添加命名上游。

所有命令都支持 `-c/--config PATH` 或环境变量 `CLOAKRELAY_CONFIG`；省略时读取当前目录的 `cloakrelay.yaml`。

</details>

## 实际输出

下面是在本地用演示账号运行 `check` 与 `status` 的真实输出。真实上游用户名和密码没有出现在任何可见输出中：

```text
$ ./cloakrelay check -c /tmp/cr-demo-corp.yaml
OK /tmp/cr-demo-corp.yaml

listen            : 0.0.0.0:8080
admin_listen      : 127.0.0.1:8081
active_upstream   : corp (http://10.0.0.1:3128, credentials: true)
auth              : username "team"
timeouts          : dial 15s, header 30s, idle 1m30s
log level         : info

upstreams:
 * corp         http://10.0.0.1:3128 (credentials: true)
   direct       direct (credentials: false)

warning: upstream credentials are sent over plaintext HTTP to 10.0.0.1:3128; anyone who can sniff that network path can read them. Use an https:// upstream where possible.
warning: listen is bound to all interfaces; make sure this machine's intranet address is the one shared with the team
```

```text
$ ./cloakrelay status -c /tmp/cr-demo-corp.yaml
CloakRelay dev
  config        : /tmp/cr-demo-corp.yaml
  listen        : 0.0.0.0:8080
  admin         : 127.0.0.1:8081
  auth          : username "team"
  active        : corp
  limits        : conns 4096/ip 512, requests 2048/ip 256, tunnels 1024/ip 128
  active        : connections 0, requests 0, tunnels 0
  rejected      : connections 0, requests 0, tunnels 0
  upstreams:
    NAME    TYPE    ENDPOINT              CREDENTIALS  ACTIVE
    corp    proxy   http://10.0.0.1:3128  yes          yes
    direct  direct  direct                no
```

<!-- TODO(author): add a short terminal GIF showing init, serve, and a real curl request through the relay. -->

## 工作原理

```
团队成员 ──(内网地址 + 共享密码)──> CloakRelay ──(真实上游账号)──> 上游代理 ──> 外网
```

CloakRelay 只处理 HTTP 代理和 `CONNECT` 隧道，不代理 SOCKS、FTP 或 `file://` 等协议。

- 客户端用共享用户名和密码访问 `listen` 地址；缺失、格式错误或错误的凭据都返回相同的 `407`。
- 普通 HTTP 请求先剥离客户端的 `Proxy-Authorization` 和 hop-by-hop 头，再由中转机按当前上游转发；上游模式下填入真实凭据，`direct` 模式下不发送任何代理凭据。
- HTTPS 由客户端发起 `CONNECT host:port`。中转机校验目标后，直接连接目标或向上游发起新的 `CONNECT`，成功后再双向转发字节。
- 明文 WebSocket 的 `101 Switching Protocols` 会被接管并双向转发。
- 配置文件变化约 0.5 秒内热重载；新连接使用新配置，已建立的隧道继续运行。修改 `listen` 或 `admin_listen` 需要重启。

## 团队代理设置

代理协议是 HTTP 代理，HTTP 和 HTTPS 共用同一个地址和端口。把 `init` 打印的 URL 拆成地址、端口、用户名和共享密码即可。

| 客户端 | 设置位置 |
|---|---|
| Windows | 设置 → 网络和 Internet → 代理 → 手动设置代理，首次访问时输入用户名和共享密码 |
| macOS | 系统设置 → 网络 → 代理 → 网页代理和安全网页代理 |
| 浏览器 | 大多数跟随系统代理，也可用 SwitchyOmega 等插件填写 HTTP 代理 |

```sh
# curl
curl -x "http://team:共享密码@10.0.0.5:8080" https://go.dev

# 环境变量（Linux/macOS）
export HTTP_PROXY="http://team:共享密码@10.0.0.5:8080"
export HTTPS_PROXY="$HTTP_PROXY"

# 环境变量（Windows PowerShell）
$env:HTTP_PROXY="http://team:共享密码@10.0.0.5:8080"
$env:HTTPS_PROXY=$env:HTTP_PROXY

# Git
git config --global http.proxy "http://team:共享密码@10.0.0.5:8080"
```

共享密码里的 `@`、`:` 等特殊字符要按 URL 规则转义（例如 `@` 写成 `%40`）。在配置里把 `auth.username` 留空，可以让客户端只校验密码、使用任意用户名。

## 日常运维

- **改配置**：保存 `cloakrelay.yaml` 后约半秒自动生效，不需要重启；已经建立的连接不受影响。
- **轮换共享密码**：`cloakrelay password` 生成新密码并立即生效，或 `cloakrelay password 新密码`。
- **切换上游**：`cloakrelay use corp`，新连接立即生效。
- **管理上游**：`cloakrelay upstream list`、`upstream add backup --address 10.0.0.2:3128 --username u --password p`、`upstream remove backup`、`upstream test corp`。
- **立即重载**：`cloakrelay reload`。

`status`、`use`、`password`、`upstream` 通过只监听本机的管理接口工作，token 自动从配置文件读取；默认只能在部署 CloakRelay 的机器上执行。

| 命令 | 用途 |
|---|---|
| `cloakrelay init` | 生成配置文件、随机共享密码和管理 token |
| `cloakrelay serve` | 启动代理、管理接口和热重载 |
| `cloakrelay check` | 校验配置并打印脱敏摘要 |
| `cloakrelay status [--json]` | 查看运行状态和限流统计 |
| `cloakrelay reload` | 立即重载配置文件 |
| `cloakrelay password [新密码]` | 轮换团队共享密码 |
| `cloakrelay use 名称` | 热切换当前上游 |
| `cloakrelay upstream list/add/remove/test` | 管理上游 |
| `cloakrelay genpass` | 生成一个强密码 |
| `cloakrelay version` | 显示版本 |

## 配置参考

```yaml
listen: "0.0.0.0:8080"
admin_listen: "127.0.0.1:8081"
admin_token: "<至少 16 个字符>"
# admin_allow_remote: false

auth:
  username: "team"        # 留空表示接受任意用户名
  password: "共享密码"

active_upstream: "corp"
upstreams:
  corp:
    type: proxy
    url: "http://realuser:realpass@10.0.0.1:3128"
    # 也可以写成 address + username + password
    # skip_verify: true   # 仅用于自签证书的 https:// 上游
  direct:
    type: direct
```

完整的 `timeouts`、`limits` 和 `log` 字段见 [SALUZI.md](SALUZI.md) 的 Config shape。默认限流允许单 IP 128 条并发隧道、256 个并发请求和 400 个连接突发；如果团队集中在一个 NAT IP 后面，需要同时调大 per-IP 上限和对应的全局上限。修改 `limits.max_header_bytes` 需要重启。

## 安全边界与限制

CloakRelay 做到：

- 真实上游用户名和密码不会出现在代理响应、日志、`/status` 和脱敏后的 `/config` 中；
- 客户端发来的 `Proxy-Authorization` 在转发前被剥离，上游模式下只使用中转机自己的凭据；
- 上游代理的 `407` 错误页不会原样回传给客户端，`CONNECT` 失败只报告状态码；
- 管理接口默认只监听回环地址，除 `/healthz` 外都要求 bearer token；
- 单来源的连接数、请求数、隧道数、新建速率有上限，空闲隧道和卡死的上传/下载会被清理，拒绝计数可在 `status` 中看到。

需要自行保证：

- **配置文件和 `admin_token` 等同于上游账号密码。** 能读到它们的人可以冒充中转机或篡改上游。程序在 Linux/macOS 把文件写成 `0600`，Windows 下请用 ACL 限制为仅管理员和服务账号可读。
- **优先使用 `https://` 上游。** 明文 `http://` 上游会让中转机到上游这一段可被嗅探，启动时会打印警告。
- **多 IP 的大流量 DDoS 需要在网络层处理。** 应用层限流能保护进程和普通客户端，但不能替代防火墙、ACL、SYN cookie 和端口访问控制。
- 操作系统层面的访问权限和上游代理本身不在隐藏范围内。

## 常见问题

| 现象 | 可能原因与处理 |
|---|---|
| 浏览器反复弹用户名密码 / 407 | 共享密码错误或用户名不匹配。用 `cloakrelay password 新密码` 重新发放 |
| 返回 429 `Too Many Requests` | 触发了连接、请求或隧道限流。先看 `status` 里的 rejected 计数；团队集中在一个 NAT IP 后时，提高 `limits` 的 per-IP 上限 |
| 返回 502 | 上游代理连不上、拒绝认证或目标不可达。用 `cloakrelay upstream test corp` 检查 |
| 连接刚建立就被关闭 | 连接数或新建连接速率超限；检查 `limits` 与是否有异常客户端 |
| `check` 报配置错误 | 按提示修正 YAML；监听地址变更需要重启 |
| 客户端提示超时 | 确认代理端口已放行、`listen` 是团队可达的内网地址；注意 `listen: 0.0.0.0` 会监听所有网卡 |

## 文档与参考

| 我想了解 | 读这里 |
|---|---|
| 代理请求流程、热重载与安全不变量 | [SALUZI.md](SALUZI.md) |
| 凭据泄露回归测试 | [internal/relay/leak_test.go](internal/relay/leak_test.go) |
| 限流与 DoS 回归测试 | [internal/relay/dos_test.go](internal/relay/dos_test.go) |
| 命令参数 | 运行 `cloakrelay --help` 或查看上文的命令表 |

运行全部测试：`go test ./...`（需要 Go 1.23+）。依赖已 vendor，离线可构建。

## 贡献与许可证

问题和建议请通过 [GitHub Issues](https://github.com/Jialiang6/cloak-relay/issues) 提交。提交改动前请运行 `go test ./...` 和 `go vet ./...`。

本项目采用 [MIT 许可证](LICENSE)。
