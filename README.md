# ghfast

让 `git` 访问 GitHub 时连接**测速后的最优 IP**，只为这一次 git 调用生效。

不改 `/etc/hosts`、不改系统代理、不装根证书、不留常驻进程——命令行退出后系统上没有任何残留。

```
$ ghfast git clone https://github.com/xxx/yyy
$ eval "$(ghfast env)"     # 之后当前 shell 里的 git 命令全部加速
```

## 为什么需要它

GitHub 在国内经常能解析出被污染或很慢的 IP，导致 `git clone` / `git push` 卡住或超时。
常见做法（FastGithub 之类）是改 hosts、设系统代理、装 MITM 根证书，甚至常驻后台进程——侵入性大且会影响其它网络访问。

`ghfast` 换了个思路：**只改这一次 git 进程的域名解析结果**。

## 原理

git 2.x 支持配置项 [`http.curloptResolve`](https://git-scm.com/docs/git-config#Documentation/git-config.txt-httpcurloptResolve)，可以指定 `HOST:PORT:ADDRESS`，让 libcurl 跳过 DNS 直接连指定 IP。

```
git -c http.curloptResolve=github.com:443:140.82.121.4 -c ... clone <repo>
```

关键在于 **SNI 仍是 `github.com`**（TLS 握手时声明的主机名没变），所以：

- GitHub 的服务器会返回合法证书
- 证书链校验照常通过
- **完全不需要安装根证书，也不做任何流量解密**

`ghfast` 每次执行时做四件事：

1. **拿候选 IP**：优先用阿里 DoH（`dns.alidns.com`，不受 DNS 污染）解析 `github.com` 等域名，再补充系统 DNS 的结果
2. **测速**：对每个 IP 做一次 TCP 连接 + TLS 握手（SNI=github.com），耗时即延迟，同时这一步也验证了证书是否合法
3. **缓存**：把最快的 1–2 个 IP 写入缓存，有效期 6 小时，避免每次使用都测速
4. **执行**：拼出 `-c http.curloptResolve=...` 参数后 exec `git`，透传所有参数与退出码

## 安装

需要 Go 1.21+ 和一个支持 `http.curloptResolve` 的 git：

```bash
# 检查你的 git 是否支持（有输出即支持）
git help --config | grep http.curloptResolve
```

编译并放到 PATH：

```bash
git clone https://github.com/ifeelok/ghfast.git && cd ghfast
go build -o ghfast .
mkdir -p ~/bin && cp ghfast ~/bin/     # ~/bin 需在 PATH 中
```

验证：

```bash
ghfast status
```

## 用法

| 命令 | 说明 |
| --- | --- |
| `ghfast git <子命令...>` | 只加速这一次 git 调用（推荐） |
| `ghfast <子命令...>` | 同上，可省略 `git` 关键字，如 `ghfast clone <repo>` |
| `eval "$(ghfast env)"` | 让**当前 shell** 里所有 git 命令都加速（不写任何文件，关掉终端即失效） |
| `ghfast status` | 查看当前缓存的 IP、延迟、缓存是否过期 |
| `ghfast refresh` | 强制重新测速并刷新缓存 |

### 示例

```bash
# 单次加速
ghfast git clone https://github.com/rust-lang/rust.git
ghfast git push

# 整个终端会话加速
eval "$(ghfast env)"
git clone https://github.com/xxx/yyy
```

### 环境变量

| 变量 | 说明 |
| --- | --- |
| `GHFAST_IPS` | 手动指定候选 IP，逗号分隔，跳过 DoH 解析。例如 `GHFAST_IPS=140.82.121.4,20.205.243.168` |

## 缓存

| 平台 | 路径 |
| --- | --- |
| macOS | `~/Library/Caches/ghfast/ips.json` |
| Linux | `~/.cache/ghfast/ips.json` |

内容形如：

```json
{
  "updated": "2026-12-30T11:09:50.123456+08:00",
  "entries": [
    { "ip": "57.155.223.240", "latency_ms": 201 },
    { "ip": "20.205.243.168", "latency_ms": 250 }
  ]
}
```

有效期 6 小时；过期后下一次使用会自动重新测速。删除该文件等同于 `ghfast refresh`。

## 和 FastGithub 的区别

| | FastGithub | ghfast |
| --- | --- | --- |
| 根证书 | 必须安装（MITM 解密 HTTPS） | **不需要** |
| 系统代理 | 会修改 | **不修改** |
| `/etc/hosts` | 可能修改 | **不修改** |
| 常驻进程 | 需要 | **不需要** |
| 作用范围 | 全局所有流量 | 只影响显式调用的 git |
| 退出后残留 | 有（证书/代理/进程） | **无** |

## 已知限制

- **只对 HTTPS 生效**。`git@github.com:...` 这类 SSH 方式不走 HTTP 栈，`ghfast` 无法加速（SSH 需要另外的 ProxyCommand 方案）
- **底层网络不通时无效**。如果 443 端口本身被阻断，换 IP 也救不了，程序会提示"候选 IP 全部连接失败"；此时应先启用 VPN
- **IP 会轮换**。缓存 6 小时，若发现变慢可 `ghfast refresh`
- **依赖 git 支持 `http.curloptResolve`**。过老的 git 不支持该配置项，`ghfast` 会静默失效（git 会忽略未知配置），此时 git 行为与不加参数完全一样，不会报错
- 只影响 `github.com` / `api.github.com` / `codeload.github.com` / `gist.github.com` / `raw.githubusercontent.com` / `objects.githubusercontent.com` 这 6 个域名

## 开发

```bash
go test ./...      # 单元测试
go vet ./...       # 静态检查
go build -o ghfast .
```

代码结构（单文件 `main.go`）：

| 函数 | 职责 |
| --- | --- |
| `candidates()` | 汇总候选 IP（`GHFAST_IPS` > DoH > 系统 DNS） |
| `dohLookup()` | 阿里 DoH 解析 A 记录 |
| `probe()` | TCP + TLS 握手测速并校验证书 |
| `selectIPs()` | 并发探测并取延迟最低的 N 个 |
| `resolve()` | 缓存读写与失效判断 |
| `resolveArgs()` | 生成 git 的 `-c` 参数 |
| `runGit()` | 执行 git，透传 IO 与退出码 |
| `printEnv()` | 输出 `GIT_CONFIG_*` 的 export 语句 |

## License

MIT
