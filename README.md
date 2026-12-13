# CloakRelay

一台内网中转机，团队共用一个代理地址和共享密码上网；真正的上游代理账号密码只留在这台中转机上，不会发给任何客户端，也不会出现在日志里。

## 它解决什么问题

很多内网环境只有一条通往外网的代理，而上游代理的账号密码属于少数管理员，不能扩散给每个成员。逐个给浏览器、命令行工具、Git、pip、npm 配置上游代理既麻烦，密码一旦轮换又要全部重配。

CloakRelay 把这件事简化成：

- 你在内网部署一个单文件小程序；
- 团队拿到的是 **内网 IP、一个端口、一个共享密码**；
- 成员把 HTTP/HTTPS 代理指向这个地址即可；
- 真实上游账号只存在于 CloakRelay 的配置文件中。

```
团队成员 ──(内网地址 + 共享密码)──> CloakRelay ──(真实上游账号)──> 上游代理 ──> 外网
```

## 适合谁

- 需要让内网团队或内网服务访问外网的管理员；
- 希望隐藏上游代理真实账号、只发放一个共享密码的场景；
- Windows 为主，Linux 和 macOS 同样可用；
- 只需要 HTTP/HTTPS 代理（不支持 SOCKS、FTP、file:// 等）。

## 快速开始（管理员）

程序是单个可执行文件，不需要安装运行时。Windows 使用 `cloakrelay.exe`，Linux/macOS 使用 `cloakrelay`。

**第 1 步：生成配置**

```sh
cloakrelay init -c cloakrelay.yaml
```

它会生成一个随机共享密码和一个管理 token，并在终端打印团队要用的代理地址。如果这台机器已经能直接访问外网、不需要上游代理，用默认的直连模式即可。

如果已经有上游代理，可以在初始化时一次写入：

```sh
cloakrelay init -c cloakrelay.yaml --upstream "http://真实用户:真实密码@10.0.0.1:3128"
```

也可以先初始化，再编辑 `cloakrelay.yaml` 里的 `upstreams` 和 `active_upstream`。真实账号只写在配置文件里。

**第 2 步：检查配置**

```sh
cloakrelay check -c cloakrelay.yaml
```

它只打印脱敏后的信息，不会显示真实上游密码。配置有误会直接指出问题。

**第 3 步：启动**

```sh
cloakrelay serve -c cloakrelay.yaml
```

默认监听 `0.0.0.0:8080`，管理接口监听 `127.0.0.1:8081`（只允许本机访问）。记得在 Windows 防火墙或内网安全组里放行代理端口。

**第 4 步：把地址和密码告诉团队**

初始化时打印的地址形如：

```
http://team:共享密码@10.0.0.5:8080
```

**第 5 步：确认运行状态**

```sh
cloakrelay status
```

可以看到当前生效的上游、活跃连接/请求/隧道数量，以及被限流拒绝的次数。

## 团队怎么设置代理

代理协议是 HTTP 代理，HTTP 和 HTTPS 流量都走同一个地址和端口。

- **Windows**：设置 → 网络和 Internet → 代理 → 手动设置代理，填入地址和端口；首次访问会提示输入用户名和共享密码。
- **macOS**：系统设置 → 网络 → 代理 → 网页代理（HTTP）和安全网页代理（HTTPS），填入同样的地址、端口、用户名、密码。
- **浏览器**：大多数浏览器跟随系统代理；也可以使用 SwitchyOmega 等插件直接填 HTTP 代理。

命令行示例：

```sh
# curl
curl -x http://team:共享密码@10.0.0.5:8080 https://example.com

# 环境变量（Linux/macOS）
export HTTP_PROXY="http://team:共享密码@10.0.0.5:8080"
export HTTPS_PROXY="$HTTP_PROXY"

# 环境变量（Windows PowerShell）
$env:HTTP_PROXY="http://team:共享密码@10.0.0.5:8080"
$env:HTTPS_PROXY=$env:HTTP_PROXY

# Git
git config --global http.proxy "http://team:共享密码@10.0.0.5:8080"
```

共享密码中的特殊字符需要按 URL 规则转义（例如 `@` 写成 `%40`）。如果觉得麻烦，可以在配置里把 `auth.username` 设为空字符串，这样客户端只校验密码。

## 配置文件里改什么

```yaml
listen: "0.0.0.0:8080"          # 团队连接的地址和端口
admin_listen: "127.0.0.1:8081"  # 管理接口，默认只允许本机
admin_token: "..."              # 管理命令使用的令牌
auth:
  username: "team"              # 留空表示接受任意用户名
  password: "共享密码"
active_upstream: "corp"
upstreams:
  corp:
    type: proxy
    url: "http://真实用户:真实密码@10.0.0.1:3128"
    # 也可以写成 address + username + password
    # skip_verify: true         # 仅用于自签证书的 https:// 上游
  direct:
    type: direct
```

`upstreams` 里可以配置多个上游，通过 `active_upstream` 选择当前使用哪一个。`type: direct` 表示不经过上游代理、直接连接目标。

**这个配置文件包含真实上游账号和密码，请当作凭据保管：** 不要提交到 Git，不要发给团队成员。程序在 Linux/macOS 上会把文件写成 `0600`，Windows 下请用文件 ACL 限制为仅管理员和服务账号可读。仓库里的 `.gitignore` 已经忽略了常见的运行时配置文件。

## 日常操作：改完即生效

- **修改配置**：保存 `cloakrelay.yaml` 后约半秒内自动生效，不需要重启。已经建立的连接不受影响，新连接使用新配置。
- **修改监听地址**（`listen` / `admin_listen`）：需要重启程序。
- **轮换共享密码**：`cloakrelay password` 生成新密码并立即生效；或 `cloakrelay password 新密码`。团队成员需要更新代理设置，已有连接不会中断。
- **切换上游**：`cloakrelay use 上游名称`，立即切换新连接。
- **管理上游**：
  - `cloakrelay upstream list`
  - `cloakrelay upstream add 名称 --url "http://用户:密码@10.0.0.2:3128"`
  - `cloakrelay upstream remove 名称`
  - `cloakrelay upstream test 名称`
- **立即重载配置**：`cloakrelay reload`

`status`、`use`、`password`、`upstream` 这些管理命令通过本机管理接口工作，默认只能在部署 CloakRelay 的机器上执行；管理 token 会自动从配置文件读取。

## 常见问题排查

| 现象 | 可能原因与处理 |
|---|---|
| 浏览器反复弹用户名密码 / 407 | 共享密码错误或用户名不匹配。用 `cloakrelay password 新密码` 重新发放 |
| 返回 429 `Too Many Requests` | 触发了连接/请求/隧道限流。先看 `cloakrelay status` 里的 rejected 计数；团队集中在一个 NAT IP 后面时，需要提高 `limits` 里的 per-IP 上限 |
| 返回 502 | 上游代理连不上、拒绝认证或目标不可达。用 `cloakrelay upstream test 名称` 检查 |
| 连接刚建立就被关闭 | 连接数或新建连接速率超限；检查 `limits` 与是否有异常客户端 |
| `check` 报配置错误 | 按提示修正 YAML；监听地址变更需要重启 |
| 客户端提示超时 | 确认代理端口已放行、`listen` 是团队可达的内网地址；注意 `listen: 0.0.0.0` 会监听所有网卡 |

## 安全说明

CloakRelay 会做到：

- 真实上游用户名和密码不会出现在代理响应、管理接口输出或日志中；
- 客户端发来的代理认证头会被剥离，转发时只使用中转机自己的真实凭据；
- 认证失败统一返回相同的 407，避免通过错误信息探测账号；
- 上游代理返回的错误页不会原样转发给客户端；
- 管理接口默认只监听本机，并要求 token；
- 对单来源的连接数、请求数、隧道数、新建速率做限制，空闲隧道和卡死的上传/下载会被清理。

需要你自行保证：

- **配置文件和管理 token 等同于上游账号密码。** 能读到它们的人可以冒充中转机或篡改上游。不要提交到 Git、不要放进共享目录。
- **优先使用 `https://` 上游。** 如果上游是 `http://`，中转机到上游这一段是明文，能嗅探这条链路的人可以看到真实凭据；程序启动时会给出警告。
- **多 IP 的大流量 DDoS 需要在网络层处理。** CloakRelay 的应用层限流能保护进程不被单来源打垮，但无法替代防火墙、ACL、SYN cookie 等边界防护。
- 操作系统层面的访问权限、以及上游代理本身，不在隐藏范围内。

## 命令速查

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

所有命令都支持 `-c/--config PATH`，也可以用环境变量 `CLOAKRELAY_CONFIG` 指定配置文件；默认读取当前目录下的 `cloakrelay.yaml`。
