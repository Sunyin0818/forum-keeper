# AGENTS.md

面向在本仓库里改代码的人（和 AI agent）。用户文档、部署、配置见 [README](README.md)。

## 项目结构

```
cmd/forum-keeper/   入口与命令行参数
internal/config/    config.yaml 解析、默认值与环境变量覆盖
internal/v2ex/      V2EX API 2.0 客户端（提醒）
internal/libra/     2libra v1 客户端（OAuth、令牌刷新、SSE 通知）
internal/checkin/   签到（V2EX / 2libra）+ 调度
internal/ptsite/    PT 通用签到 / NexusPHP 站内信 / 去重与重试 + 内置预设
internal/feishu/    飞书 webhook 与卡片渲染
internal/store/     bbolt：已推送提醒 id、PT 日状态、PT 消息去重/待发送
internal/app/       组装与主循环
compose.yaml        云端运行定义（钉镜像版本）
Dockerfile          CI 构建镜像的唯一入口
config.example.yaml 配置模板（可提交）
scripts/            smoke / mock 服务器
.github/workflows/  CI：test → image → release
```

## 本地开发

```bash
cp -n config.example.yaml config.yaml && chmod 600 config.yaml   # 仅首次
$EDITOR config.yaml

go build -o bin/forum-keeper ./cmd/forum-keeper
./bin/forum-keeper              # 常驻；开发时也可 go run ./cmd/forum-keeper
```

应用按 `CONFIG_FILE` 找配置；没设置时依次尝试 `config.yaml`、`config/config.yaml`、
`/config/config.yaml`。一次性调试直接用命令行参数：

```bash
CONFIG_FILE=config.yaml go run ./cmd/forum-keeper --once --dry-run
./scripts/smoke.sh      # 离线端到端：mock V2EX + mock 飞书 + mock PT
```

命令行参数（`--once`、`--checkin`、`--pt-messages`、`--check-config`、`--dry-run`、
`--notify-startup`、`--libra-auth`、`--version`）见 README「命令」。

## 提交前验证

与 CI 的 `test` job 保持一致：

```bash
gofmt -l . && go vet ./... && go test ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
./scripts/smoke.sh
```

CI 还会跑 `go test -race`（本地需要 `CGO_ENABLED=1`）。测试不得访问真实站点：
HTTP 一律用 `httptest`，端到端用 `scripts/smoke.sh` + `scripts/mockserver.py`。

## 工程约束

### 运行时形态

- **不内置浏览器**。Cloudflare / Turnstile / 图片验证码直接报失败，绝不假装成功。
- **不监听端口**，没有 HTTP server；常驻进程只做轮询、定时任务和出站请求。
- **不依赖 GitHub Actions 运行时**。Actions 只负责测试、构建镜像和发布。
- PT 功能默认关闭：`pt.sites` 为空即关闭。
- 凭据存在即启用对应功能；不要新增「空值也算启用」的隐式开关。
- 2libra 提醒与签到都走 OAuth v1：提醒是通知 SSE 与关注流，签到是
  `POST /api/v1/me/sign`（scope `write:economy`）。默认 scope 含
  `read:economy write:economy`；没有 OAuth 令牌就没有 2libra 签到，**不要**
  再加回站点 cookie 那条路（`/api/sign` 只认浏览器会话，过期无预警）。
  `libra.reminders: false` 只关闭提醒（不连 SSE、不轮询），令牌仍用于签到。

### 签到与状态

- 签到必须**幂等**：站点返回「今天已签到」按成功处理，重复执行不出错。
- **成功必须有证据**。V2EX 的 `redeem` 可能 302 却不入账，只有签到页变成「已领取」或
  `/balance` 出现**当天日期**的奖励流水才算成功；没证据就如实报失败。
- **403 不等于是凭据失效**：Cloudflare 人机验证（`CF-Mitigated: challenge`、页面标题
  `Just a moment...`）说明请求根本没到 V2EX；登录失效是 302 `/signin`，两步验证过期是
  302 `/2fa`。三种原因必须分别报，不能统一写成「token 失效」或「页面结构可能已变化」。
  浏览器指纹类请求头（`Sec-Fetch-*`、`sec-ch-ua`）在 2026-11 起会被 V2EX 前置的
  Cloudflare 直接挑战，抓站点时不要再加。
- **V2EX 会话靠首页续期**：带有效 cookie 访问 `GET /` 会下发新的 `A2O`（到期 +30 天）
  和 `V2EX_TAB`（+14 天），签到页本身不下发。程序启动时和每 24h 续期一次，把合并后的
  Cookie 写到 `v2ex.cookie_file`（默认 state.db 同目录的 `v2ex_cookie`，0600），启动时
  优先读它。config.yaml 在容器里只读，只当首次种子；续期请求别走 CookieJar，否则
  host-only 旧 cookie 会和 `Domain=.v2ex.com` 的新 cookie 同时发出。
- **不可恢复的错误不重试**：V2EX 拒绝 token（`ErrUnauthorized`）时只推一张「通知已
  停止」卡并结束轮询，改 token 重启才恢复；Cloudflare 挑战（`ErrBlocked`）静默重试，
  提醒间隔至少 6 小时；签到的 cookie/2FA/人机验证失败只报一次，不进入 `pending`
  重试（重试也只会得到同样的 403/302）。
- 卡片投递失败不能让状态前移：签到只做一次，卡片重发不重复签到；最终没发出就不记为
  「今天已签」，重启补发。
- 每天只签一次、只发一张卡；PT 站点各自记录状态，一个站失败不挡其他站。
- 状态库是 bbolt（`server.state_path`，默认 `state.db`，0600）。`seen` / `pt_checkin` /
  `pt_seen` / `pt_pending` / `pt_card` / `libra_seen` / `libra_follows_seen` 各桶的语义
  由 `internal/store` 集中管理；`libra_follows_seen` 的 value 带时间戳，用于 90 天清理。
  丢状态只会导致重推/重试，不应影响凭据。
- 配置目录只读、状态目录可写：容器里 `/config` 是 `:ro`，持久状态只写 `/data`
  （根文件系统只读，`/tmp` 是 tmpfs）。

### 配置

- 配置只有一份 `config.yaml`，结构按模块分组：`feishu` / `v2ex` / `libra` / `checkin` /
  `reminders` / `notify` / `pt` / `server`。字段名就是 YAML 键。
- 2libra 提醒走官方 OAuth：`libra.client_id` + `redirect_uri` 存在即启用，
  `client_secret` 只给机密客户端；公开客户端（CLI）留空，换令牌只靠 PKCE，且
  **不要发送空的 `client_secret`**。令牌由 `--libra-auth` 写入 `libra.token_file`
  （默认与 `state.db` 同目录的 `libra_token.json`，0600），进程内单飞刷新。
  访问令牌 1 小时、刷新令牌滑动 30 天、绝对上限 90 天，到期或 `401` /
  `403 insufficient_scope` 只推一张卡片并停止，与 V2EX 令牌失效的处理一致。
- 2libra 通知的**快路径是 SSE**：`GET /v1/me/notifications/stream`（只认
  `Authorization` 头），收到 `notification_update` 或重连后的 `ready` 再拉一次列表。
  断线按 5s → 60s 指数退避；服务端每 15 分钟主动断开是正常节奏。SSE 响应没有
  `{c,m,d,t}` 信封；`429` 按 `retry_after` 退避。
- SSE **不是投递保证**：`pandora` 这类批量生成的提醒，2libra 可能在 `created_at`
  之后 4–13 分钟才发 `notification_update`（线上日志实测），只靠事件会让卡片迟到。
  因此按 `reminders.interval` 还要兜底轮询列表；两条路径共用 `libraPollMu`，否则
  同一页通知会被判两次「新」而重复推送。推送日志带 `lag`（`created_at` 到发送的
  间隔），滞后原因先看它，不要归咎于飞书 webhook。
- 2libra 关注流雷达默认关闭（`libra.follows.enabled`）。开启后先查
  `/v1/me/follows/unread-count?last_read_at=`，只有未读数大于 0 才拉
  `/v1/me/follows/timeline`；条目按 `post:<id>` / `comment:<id>` 去重，卡片发送成功
  后才推进 `libra_follows_last_read_at`。首次运行 `skip` 只记录不补推历史。
- `libra.mark_read` 默认关闭；开启后只在卡片发送成功时把本次推送的 id 传给
  `POST /v1/me/notifications/read`（每 100 条一批），标记失败不能让同一条重推。
- YAML 解析用 `yaml.Decoder` + `KnownFields(true)`：**拼错的键直接报错**，不静默忽略。
- 只写要改的项，其余走 `config.Default()` 的默认值。新增配置项要同时更新
  `config.example.yaml` 和 README 表格。
- 环境变量是覆盖层（`FEISHU_WEBHOOK`、`V2EX_COOKIE`、`CHECKIN_TIME`、`TZ` 等），
  用于一次性运行和 CI；文件是主来源。
- secret 只放 `config.yaml` 和续期落盘文件：gitignored、不进镜像（`.dockerignore` 已排除
  `config.yaml`）。容器以 UID/GID 10001 只读挂载 config，部署机上用
  `chown root:10001 config.yaml && chmod 640 config.yaml`（0600 会让容器读不到）；
  本地开发可 600。会话续期写到 `v2ex.cookie_file`（0600），不写状态库。PT 站点可直接写
  `cookie`；需要提交站点列表时改用 `cookie_env` 引用环境变量。
- 新增凭据要保证：日志、错误、卡片、状态库都不出现原值。OAuth 令牌只写
  `libra.token_file`；`--libra-auth` 的终端输出只回显用户名与 scope，不打印令牌。

### 飞书卡片与隐私

- V2EX 通知、PT 站内信、2libra 通知/关注流正文都来自他人，**必须用 `plain_text`
  渲染**，禁止放进 `lark_md`（否则可注入链接或 `<at id=all>`）。
- 错误信息进卡片或日志前要脱敏：webhook URL 是凭据，统一走
  `feishu.RedactWebhook`；不要把 cookie/token 拼进 `Detail`。
- 卡片内容与条数上限（10 条）是用户可见契约，改文案或布局要同步更新
  `internal/feishu/*_test.go` 和 `scripts/smoke.sh` 的断言。
- 飞书限流（`code=11232`）按限流退避重试，不能当成永久失败。

### PT 站点

- 请求必须绑定配置的站点 host：`resolve()` 拒绝跨主机路径/表单提交，避免把 cookie
  带到第三方。
- 站点按 NexusPHP 通用流程处理；内置预设（`internal/ptsite/presets.yaml`）只覆盖
  路径/方法/文案/token，用户显式字段优先。
- 维护页、验证码、登录失效要区分成不同失败原因，不要统一报「签到失败」。
- 消息正文提取要认准消息表：某些主题在标题与消息表之间还有一张导航表，取错表会把
  删除/回复/转发按钮当成正文。

### 时间

- V2EX 任务日从 08:00（UTC+8）开始；`checkin.time` 默认 `08:10`，08:00 前跑要报
  `pending` 并等待窗口，不能误记「已签过」。
- 调度和时间戳统一用 `checkin.timezone`（默认 `Asia/Shanghai`）。

## 发布

镜像从 `v*` tag 发布：测试 → 多架构构建并推送 → 创建 GitHub Release。

```bash
git tag -a v0.6.0 -m "v0.6.0" && git push origin v0.6.0
# -> ghcr.io/sunyin0818/forum-keeper:0.6.0 / :0.6 / :latest（amd64 + arm64）
```

- 发布后把 `compose.yaml` 的 `image:` 钉到新版本。
- Docker Hub 是可选目标：仓库 Secrets 里同时配 `DOCKERHUB_USERNAME` /
  `DOCKERHUB_TOKEN` 才会多推一份。
- 改名不会连带改 GHCR 的包名；旧的 `ghcr.io/sunyin0818/v2ex-notifier` 需要在
  GitHub Packages 页面手动删除。
- 镜像只含静态二进制，`config.yaml`、`state.db`、`*.md` 都被 `.dockerignore` 排除。

## 文档分工

- `README.md`：项目简介、效果、Docker 部署、配置、命令。
- `AGENTS.md`：目录结构、开发命令、工程约束、发布流程。
- `config.example.yaml`：配置模板与逐项注释。
