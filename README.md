# cpa-sync

让多台 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（CPA）使用同一份配置：在一台上加 API Key、改分组和订阅，其它几台几秒内自动跟上。

典型用法：公网（比如美国）和公司内网各部署一套中转站，按规则分流。以前加一个 API Key 要两边各加一次；现在只在公网那台改，内网那台自动同步，用户拿同一个 Key 在两个中转站之间随意切换。

同步的内容：

- **CPA 的 `config.yaml`**：API Key（`access.api-keys` / `api-keys`）、上游通道和其它配置。每台机器自己的设置（端口、管理密钥、TLS、上游代理、auth 目录、日志等）保留各自的值，见[本机保留的设置](#本机保留的设置)。
- **[cpa-team-manager](https://github.com/CHIMOOO/cpa-team-manager) 插件的配置**：Key 的备注 / 并发 / 分组 / 订阅绑定、订阅计划、路由规则、分组、访问控制、自定义价格、全局设置、风控规则、账号并发、分组消费提醒、通知模板。

不同步的内容：用量与计费记录、额度已用量、请求 / 错误事件、风控事件、抓包、插件日志（这些是每台机器各自产生的），以及其它第三方插件的配置和 CPA 的 OAuth 认证文件（见[常见问题](#常见问题)）。

## 工作方式

```
        你在这里改（CPA 面板 / 插件页面 / cpa-sync 管理页）
                         │
  ┌──────────────────────▼─────────────────────┐
  │ 公网服务器                                  │
  │  CPA ◀── 每 15 秒读取 ── cpa-sync (master)  │──── 管理页面 :8320
  └──────────────────────────────▲─────────────┘
                                 │ 内网节点主动连出（长轮询），签名 + AES-256-GCM 加密
  ┌──────────────────────────────┴─────────────┐
  │ 内网服务器                                  │
  │  CPA ◀── 合并本机设置后写入 ── cpa-sync (follower)
  └────────────────────────────────────────────┘
```

- **主端（master）** 跑在公网服务器上，定时读取本机 CPA 的 `config.yaml` 和插件配置，内容有变化就生成一个新版本（#1、#2……），保留最近 200 个。
- **被同步端（follower）** 跑在内网服务器上，主动连接主端等待新版本（内网不需要开放任何入站端口）。拿到新版本后：先备份本机配置，把主端配置和本机保留的设置合并后写入本机 CPA，再把插件配置导入本机插件，最后把结果报告给主端。
- 被同步端每 5 分钟会再校验一次：如果有人在内网 CPA 上手动改了这些配置，会被改回主端的版本。需要内网单独设置的项目请加到 `keep_local`。
- 主端和被同步端用同一个 `sync_secret`：请求带签名（密钥本身不在网络上传输），配置内容用 AES-256-GCM 加密，即使主端走的是 HTTP 也不会被窃听到 Key。

## 前提

1. 两边 CPA 都开启了管理接口（配置了 `management.secret-key`，旧版写法是 `remote-management.secret-key`），并且知道管理密钥的明文。
2. 两边都安装了 **cpa-team-manager v0.3.32 或更高版本**（提供 `/sync/export` 和 `/sync/import` 接口），而且最好是同一个版本。只装了旧版本时，cpa-sync 只同步 CPA 配置，页面上会提示插件不支持。
3. cpa-sync 和 CPA 装在同一台机器上，通过 `127.0.0.1` 访问 CPA 的管理接口。CPA 跑在 Docker 里、cpa-sync 从容器外访问时，CPA 会把请求当成远程访问，需要在 CPA 配置里设置 `management.allow-remote: true`。
4. 两台服务器的系统时间相差不超过 5 分钟（签名校验需要）。

## 一键部署

### 1. 公网服务器：安装主端

```sh
curl -fsSL https://raw.githubusercontent.com/CHIMOOO/cpa-sync/main/install.sh | sudo bash -s -- master --cpa-key '<本机 CPA 管理密钥>'
```

脚本会下载程序到 `/usr/local/bin/cpa-sync`，生成 `/etc/cpa-sync/config.yaml`（随机生成管理密码和 `sync_secret`），注册并启动 systemd 服务 `cpa-sync`，最后打印管理密码。

打开 `http://<公网地址>:8320/`，用打印出来的密码登录。**建议用 Caddy / nginx 加 HTTPS**（见下文），或者在配置里填写 `tls.cert` / `tls.key`。

常用参数：`--cpa-url`（CPA 地址，默认 `http://127.0.0.1:8317`）、`--listen`（默认 `:8320`）、`--public-url`（内网节点访问主端用的地址，比如 `https://sync.example.com`）、`--name`。

### 2. 内网服务器：安装被同步端

登录主端页面，展开「内网节点 → 添加内网节点」，复制里面的一行命令，把 CPA 管理密钥换成**内网 CPA** 的，在内网服务器上用 root 运行，例如：

```sh
curl -fsSL http://us.example.com:8320/install.sh | sudo bash -s -- follower \
  --master http://us.example.com:8320 --secret '<sync_secret>' \
  --cpa-key '<内网 CPA 管理密钥>' --name intranet
```

程序直接从主端下载，内网机器不需要访问 GitHub。几秒后主端页面的「内网节点」里会出现这台机器和它同步到的版本。

被同步端的页面默认只监听本机 `127.0.0.1:8320`，可以用 `ssh -L 8320:127.0.0.1:8320 <内网服务器>` 后在浏览器打开，查看同步记录、预览变更、手动同步。

### 升级与卸载

再运行一次同样的安装命令即可升级（已有配置会保留；加 `--reconfigure` 才会重写）。卸载：`... | sudo bash -s -- --uninstall`（保留 `/etc/cpa-sync` 和 `/var/lib/cpa-sync`）。

### Docker

镜像：`ghcr.io/chimooo/cpa-sync`。参考 [`deploy/docker-compose.yml`](deploy/docker-compose.yml)：

```sh
mkdir cpa-sync
# 主端
docker run --rm -v ./cpa-sync:/etc/cpa-sync ghcr.io/chimooo/cpa-sync:latest init -mode master \
  -out /etc/cpa-sync/config.yaml -data-dir /var/lib/cpa-sync -listen :8320 \
  -cpa-url http://cli-proxy-api:8317 -cpa-key '<CPA 管理密钥>'
# 被同步端
docker run --rm -v ./cpa-sync:/etc/cpa-sync ghcr.io/chimooo/cpa-sync:latest init -mode follower \
  -out /etc/cpa-sync/config.yaml -data-dir /var/lib/cpa-sync -listen :8320 \
  -cpa-url http://cli-proxy-api:8317 -cpa-key '<CPA 管理密钥>' \
  -master https://sync.example.com -secret '<sync_secret>' -name intranet
docker compose -f deploy/docker-compose.yml up -d
```

容器通过 Docker 网络访问 CPA，CPA 会把它当成远程访问，需要在 CPA 配置里设置 `management.allow-remote: true`。

### HTTPS（推荐）

Caddy 示例（会自动申请证书）：

```
sync.example.com {
    reverse_proxy 127.0.0.1:8320
}
```

然后把主端配置的 `listen` 改成 `127.0.0.1:8320`、`master.public_url` 改成 `https://sync.example.com`，重启服务。nginx 反向代理时注意把 `proxy_read_timeout` 设到 90 秒以上（内网节点用长轮询等待新版本）。

## 日常使用

- 在主端（公网）CPA 的管理面板、插件页面里照常操作，或者直接用 cpa-sync 主端页面的「API Key」：新增（可以留空自动生成）、改备注 / 分组 / 订阅、复制明文、删除。几秒内生成新版本，内网节点随即同步。
- 主端页面能看到每个内网节点当前同步到的版本、是否在线、最后一次结果和警告；「版本记录」写明每个版本新增 / 删除了哪些 Key、改了哪些配置。
- 不要在内网 CPA 上改这些同步的配置，会被改回去。

## 本机保留的设置

被同步端的 `follower.keep_local` 列出的 CPA 设置使用本机自己的值，不跟随主端；本机没有的项会被删掉、由 CPA 用默认值。`a|b` 表示 CPA 新旧两种配置写法的同一个设置。默认列表：

```
server.server-id
host|server.host
port|server.port
tls|server.tls
remote-management|management
auth-dir|oauth.auth-dir
proxy-url|requests.proxy-url
server.trusted-proxies
server.discovery
server.kv-store
server.github-token
logging-to-file|observability.logs
logs-max-total-size-mb
error-logs-max-files
pprof|observability.pprof
plugins.enabled
plugins.dir
plugins.store-sources
```

另外 `plugins.configs` 里其它插件的设置一律保留本机的；本插件的设置跟随主端，但 `state_file` 保留本机的（`follower.plugin_keep_fields`）。

主端在发出配置前会去掉 `master.strip` 里的项（默认是管理密钥、服务器 ID 和 TLS 证书路径），这些内容不会离开公网服务器。

## 配置参考

`cpa-sync init` 生成的配置文件带注释，主要字段：

| 字段 | 说明 |
| --- | --- |
| `mode` | `master` 或 `follower` |
| `node_name` | 节点名，显示在主端页面上 |
| `listen` | 管理页面和同步接口的监听地址 |
| `data_dir` | 版本、备份、日志的目录（相对路径相对于配置文件） |
| `admin_password` | 管理页面密码 |
| `sync_secret` | 主端和所有被同步端相同的共享密钥 |
| `tls.cert` / `tls.key` | 直接提供 HTTPS |
| `cpa.base_url` / `cpa.management_key` | 本机 CPA 地址和管理密钥明文 |
| `cpa.plugin_id` | 插件 ID，默认 `cpa-team-manager` |
| `master.collect_interval` | 读取本机 CPA 的间隔，默认 `15s` |
| `master.keep_revisions` | 保留的版本数，默认 200 |
| `master.public_url` | 内网节点访问主端用的地址，用于页面上的安装命令 |
| `master.strip` | 发出前去掉的设置 |
| `follower.master_url` | 主端地址 |
| `follower.recheck_interval` | 定时校验间隔，默认 `5m` |
| `follower.keep_local` / `plugin_keep_fields` | 本机保留的设置 |
| `follower.sync_cpa_config` / `sync_plugin` | 分别开关 CPA 配置、插件配置的同步 |
| `follower.plugin_sections` | 只同步部分插件配置，例如 `[billing]`；空表示全部。可选：`billing`、`global_settings`、`risk_control`、`account_concurrency`、`group_budget_alerts`、`notification`、`rejections` |
| `follower.dry_run` | 只比较、在页面上显示会改什么，不写入 |
| `follower.allow_empty_keys` | 允许主端版本里一个 API Key 都没有（默认拒绝，防止误删全部 Key） |
| `follower.keep_backups` | 每类备份保留份数，默认 30 |

修改配置后 `systemctl restart cpa-sync`。

## 备份与回退

被同步端每次改写本机 CPA 之前，会把原来的 `config.yaml` 和插件配置保存到 `data_dir/backups/`。需要回退时：先在被同步端配置里打开 `dry_run` 并重启（避免再被同步覆盖），再用 CPA 面板的配置编辑器写回备份的 `config.yaml`；插件配置可用 `PUT /v0/management/plugins/cpa-team-manager/sync/import` 导入备份的 json。

## 常见问题

**为什么不同步 OAuth 认证文件（Codex、Claude 账号等）？** 这些凭证会自动刷新，刷新令牌通常只能用一次。两台 CPA 用同一份认证文件，一边刷新后另一边就会失效。请在各自的 CPA 上分别登录账号；分组和路由里按账号选择的规则会照样同步，内网没有的账号在导入时会给出警告。

**订阅额度在两台中转站之间共享吗？** 不共享。额度、用量和费用由每台 CPA 各自统计；同一个 Key 在两边分别计算额度。

**上游通道（`upstream` / `claude-api-key` 等）的代理地址不一样怎么办？** 全局的上游代理（`requests.proxy-url`）默认保留本机的。单个上游通道里的 `proxy-url` 会参与插件对该通道的识别，两边不一致时插件会把它们当成不同的通道；建议两边通道配置保持一致，只用全局代理区分网络。

**内网 CPA 和公网 CPA 版本不同可以吗？** 尽量保持一致。内网 CPA 较旧时，可能不认识主端配置里的新写法（写入失败，或者新设置不生效）；写入失败时页面上会显示 CPA 返回的原因。插件版本不一致时，页面上会给出提示。

**主端挂了会怎样？** 内网继续使用最后一次同步的配置，正常提供服务；主端恢复后自动继续同步。

## 开发

```sh
go test ./...
go build -o cpa-sync ./cmd/cpa-sync
./cpa-sync init -mode master -out config.yaml -cpa-key test
./cpa-sync run -config config.yaml
```

推送 `v*` 标签后，GitHub Actions 会编译 Linux / macOS / Windows 的程序并发布 Release，同时推送 Docker 镜像。

## 许可证

MIT
