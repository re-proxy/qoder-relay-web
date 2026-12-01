# Qoder 网关（qoder-relay-web）

把 [Qoder](https://qoder.com) 的账号池包装成 OpenAI / Anthropic 兼容的 HTTP 网关。单二进制、单容器、零外部依赖，内置深色运维控制台。

移植自 Qoder-Switch2api，前端风格遵循 `TRAE-RELAY-WEB-FRONTEND-STYLE.md`。

## 能力

- **双档位账号池**：国内版（qoder.com.cn）与国际版（qoder.sh）各自独立选号，互不干扰。
- **登录方式**：Qoder 设备码 OAuth（PKCE S256）、导入客户端登录态、导入账号备份、PAT 个人令牌。
- **对外接口**
  - `POST /v1/chat/completions` — OpenAI Chat Completions（流式 / 非流式）
  - `POST /v1/responses` — OpenAI Responses
  - `POST /v1/messages` — Anthropic Messages
  - `POST /v1/messages/count_tokens` — Anthropic token 预估
  - `GET /v1/models` — 模型目录（默认 + 上游 + 管理页别名）
  - `GET /healthz` — 健康检查
- **鉴权**：管理页用 cookie 会话（`RELAY_ADMIN_PASSWORD`）；`/v1` 用多 API Key（`Authorization: Bearer sk-...` 或 `X-API-Key`）。未创建任何密钥时 `/v1` 放行，创建后立即强制校验。
- **双后端**：有 PAT 走 Cloud 会话后端，有登录 token 走 Legacy SSE 后端，按账号自动分派。
- **选号策略**：两种模式可切换——**负载均衡**（按并发与剩余额度摊到整个账号池）与**顺序耗尽**（固定用一个账号，额度用尽后自动换下一个，依次类推，游标持久化）。
- **额度守卫**：额度清零的账号自动停止接取请求；周期性巡检额度，额度恢复（下个周期或手动「恢复接单」）后自动回到池子里。
- **可用性检测（手动检修）**：在「模型」页按模型检查所有账号，或在账号行检查单个账号；每次发一条 `max_tokens=16` 的极小请求，结果进入矩阵，不做任何定时扫描。
- **额度与计划**：一键拉取剩余额度、订阅档位、到期时间。
- **每日签到**：按设定时间自动领取积分活动，可在账号页手动触发，结果写入签到日志。
- **内置反代**：为两个档位各开一个端口（默认 7891 / 7892），客户端直接指向 `http://主机:端口/v1`，无需额外请求头。
- **加密落盘**：AES-256-GCM 单文件 `state.enc`，密钥来自 `RELAY_MASTER_KEY`。

## 快速开始（Docker）

官方镜像发布在 Docker Hub：`painwind/qoder-relay-web`（`linux/amd64` + `linux/arm64`）。

```bash
# 1. 生成状态加密密钥
docker run --rm painwind/qoder-relay-web:latest keygen
# 或本地：go run . keygen

# 2. 写 .env
cat > .env <<'EOF'
RELAY_ADMIN_PASSWORD=换成你的管理密码
RELAY_MASTER_KEY=上一步输出的base64密钥
EOF

# 3. 启动（使用已发布镜像）
docker compose up -d

# 或者直接 docker run
docker run -d --name qoder-relay-web \
  -p 8317:8317 -p 7891:7891 -p 7892:7892 \
  -v qoder-relay-data:/data \
  -e RELAY_ADMIN_PASSWORD=你的管理密码 \
  -e RELAY_MASTER_KEY=上一步输出的base64密钥 \
  painwind/qoder-relay-web:latest
```

打开 `http://主机:8317`，用管理密码登录。

只想部署、不需要仓库其余部分时，用 `deploy/` 目录（稀疏检出约 5 KB，含 compose、
`.env.example` 与部署说明）。这条路只用 Docker Hub，服务器不需要访问 GitHub，也不需要本地构建：

```bash
git clone --filter=blob:none --sparse https://github.com/re-proxy/qoder-relay-web.git
cd qoder-relay-web && git sparse-checkout set deploy && cd deploy
cp .env.example .env && docker compose up -d
```

想从源码构建，用 `docker compose up -d --build`；只想拉官方镜像，用 `docker compose pull && docker compose up -d`。

> **在稀疏检出里从源码构建会失败**：`git sparse-checkout set deploy` 只保留根目录文件与
> `deploy/`，不含 `web/`，而前端是用 `//go:embed web` 打进二进制的，构建会报
> `COPY web ./web: "/web": not found`。先补齐再构建：
>
> ```bash
> git sparse-checkout add web      # 或 git sparse-checkout disable 恢复完整工作树
> docker compose up -d --build
> ```

数据落在命名卷 `qoder-relay-data`（`state.enc` 属主 uid 10001）。若要改用宿主机目录挂载，
先执行 `chown -R 10001:10001 <目录>`，否则容器会因权限不足反复重启。

镜像标签：`latest`（main 分支）、`main`、`sha-<短提交>`、以及打 tag 时的 `v1.2.3` / `v1.2`。

### CI/CD

`.github/workflows/docker-publish.yml` 在每次 push 到 `main`、打 `v*` tag、或手动触发时运行：

1. `test` 作业：`gofmt -l` 无差异、`go vet ./...`、`go test ./...`、`node --check web/app.js`。
2. `publish` 作业（仅非 PR）：多架构构建并推送到 `painwind/qoder-relay-web`，带 GHA 层缓存。

需要在仓库 `Settings → Secrets and variables → Actions` 配置一个 Secret：

| Secret | 说明 |
| --- | --- |
| `DOCKERHUB_TOKEN` | Docker Hub 账号 `painwind` 的 Access Token（Read & Write）。缺失时 `publish` 作业会直接失败并提示，不会静默跳过。 |

## 本地运行

```bash
go build -o qoder-relay-web .
./qoder-relay-web keygen                       # 生成 RELAY_MASTER_KEY
RELAY_ADMIN_PASSWORD=dev \
RELAY_MASTER_KEY=<上一步输出> \
RELAY_DATA_DIR=./data \
./qoder-relay-web
```

需要 Go 1.25+。构建产物是单个静态二进制，前端资源通过 `//go:embed` 内嵌，无需 Node 与构建步骤。

### 网络受限 / 镜像加速

如果连 `docker compose pull` 都报 `production.cloudfront.docker.com` 解析失败，说明到 Docker Hub
的 blob CDN 不通。先用镜像站把镜像拉下来、打回原名，再启动（不需要构建）：

```bash
docker pull dockerproxy.net/painwind/qoder-relay-web:latest
docker tag  dockerproxy.net/painwind/qoder-relay-web:latest painwind/qoder-relay-web:latest
docker compose up -d --no-build
```

`dockerproxy.net`、`docker.m.daocloud.io`、`docker.1ms.run` 等都可以试，哪个能拉用哪个；
也可以用 `QODER_IMAGE=<镜像站>/painwind/qoder-relay-web:latest` 直接改 compose 用的镜像名。

本地构建会拉 `golang:1.25-alpine`（约 300MB）和 `alpine:3.20`。如果构建机解析不了 Docker Hub
的 CDN 或下载很慢，有两种选择：

1. **不构建**，直接用已发布镜像（约 7MB，见上文 `docker compose pull`）。
2. **换基础镜像**，无需改 Dockerfile，在仓库根目录的 `.env` 里指定可用镜像站：

   ```bash
   QODER_GOLANG_IMAGE=docker.m.daocloud.io/library/golang:1.25-alpine
   QODER_ALPINE_IMAGE=docker.m.daocloud.io/library/alpine:3.20
   ```

   然后照常 `docker compose up -d --build`。镜像站地址请换成你自己网络里可用的；
   `docker compose build --build-arg GOLANG_IMAGE=...` 也可以直接覆盖。

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `RELAY_ADMIN_PASSWORD` | 无（必填） | 管理页登录密码 |
| `RELAY_MASTER_KEY` | 无（必填） | base64 编码的 32 字节密钥，用于加密 `state.enc`；丢失后已存账号无法恢复 |
| `RELAY_ADDR` | `:8317` | 主监听地址 |
| `RELAY_DATA_DIR` | `/data` | 数据目录（容器内） |
| `RELAY_DEFAULT_EDITION` | `domestic` | 请求未指定档位时使用：`domestic` 或 `international` |
| `RELAY_CHECKIN_ENABLED` | `true` | 是否启用每日自动签到 |
| `RELAY_CHECKIN_HOUR` | `8` | 签到小时（0–23） |
| `RELAY_CHECKIN_MINUTE` | `30` | 签到分钟（0–59） |
| `RELAY_SECURE_COOKIE` | `false` | 反代到 HTTPS 后设为 `true`，让管理 cookie 带 Secure |
| `QODER_IMAGE` | `painwind/qoder-relay-web:latest` | compose 使用的镜像名，可指向镜像站 |
| `TZ` | `Asia/Shanghai` | 时区，影响签到与日志时间 |

机器身份相关（仅国际版签到需要，通常留空）：`QODER_MACHINE_TOKEN`、`QODER_MACHINE_TYPE`、`QODER_MACHINE_CODE`。

## 使用流程

1. **加账号**：账号页 →「登录新账号」→ 选择档位 → 浏览器完成 Qoder 登录，页面自动轮询并在成功后拉一次额度。
2. **建密钥**：密钥页 →「新建密钥」，列表会显示完整密钥并提供复制按钮。
3. **接客户端**：把 `http://主机:8317/v1` 作为 Base URL，密钥填进 API Key 字段。OpenAI 兼容客户端直接可用；Anthropic 客户端指向同一 Base URL 并勾选 `/v1/messages`。
4. **分档位（可选）**：设置页开启内置反代，把国内客户端指向 `:7891/v1`、国际客户端指向 `:7892/v1`。也可以在主端口上用请求头 `X-Qoder-Edition: international` 或模型前缀 `intl/` 指定档位。
5. **选策略（可选）**：账号页顶部选择「负载均衡」或「顺序耗尽」，按需开启额度守卫、调整额度巡检；需要检修时到「模型」页按模型手动触发可用性检测。

## 接口细节

### 档位判定顺序

1. 请求头 `X-Qoder-Edition`
2. 请求体 `edition` 字段
3. 模型名前缀 `domestic/`、`cn/`、`international/`、`intl/`
4. `RELAY_DEFAULT_EDITION`

### 模型名

模型目录优先取上游 `/algo/api/v2/model/list`（缓存 10 分钟），取不到时回落到内置目录（auto、Qwen3.8-Max/Flash、DeepSeek-V4-Pro/Flash、GLM-5.3/Flash、Kimi-K3.1-Pro/K2.8-Preview、Step-5-Preview、MiniMax-M3.1-Flash、lite）。常见别名会归一化到上游 key，例如 `qwen3.8-max` → `qmodel_38max`、`deepseek-v4-pro` → `dmodel`、`glm-5.3` → `gmodel`、`kimi-k3` → `kmodel_latest`、`step-5-preview` → `jmodel`。也可在模型名后追加 `-high` / `-low` 等后缀指定推理强度。

管理页可给任意模型设置展示别名或隐藏它。

### 账号选择与重试

账号页顶部的「选号策略」卡片控制两种模式：

- **负载均衡**（默认）：先按进行中的请求数分层，同层里优先额度剩余比例高的账号，再按「最近最少使用」与轮转均摊。适合把多个账号的额度同时用起来。
- **顺序耗尽**：每个档位固定使用一个账号（最早上架的那个），直到它的额度用尽或被标记不可用，再顺延到下一个，依次类推。当前账号（游标）持久化，重启后继续。

两种模式共用以下规则：

- 跳过：已停用、冷却中、无凭证、`needs_relogin` 且无刷新手段、反代场景下的「桌面端」分组。
- **额度守卫**：额度用尽的账号不再接取请求（顺序耗尽模式恒开启；负载均衡模式由开关控制）。触发来源有三个：额度巡检、请求返回额度类错误（402 / 含 quota、余额等关键词的 429）、可用性检测。
- 额度恢复：额度巡检发现仍有剩余、到达周期结束时间、或手动点「恢复接单」后，账号重新接单。
- 可用性检测：结果 3 小时内有效；该模型已知不可用的账号会排在已知可用与未检测之后（全都不可用时仍会尝试，避免整池停摆）。
- 冷却：普通失败 120 秒，401/403 冷却 10 分钟。
- 重试：单个请求最多 3 次换号；首个响应事件后不再换号；`400/404/413/415/422` 视为请求本身问题，直接返回且不冷却账号。顺序耗尽模式下，失败换号会同步把游标推进到下一个账号。
- 续期：token 5 分钟内过期或遇到 401/403 时用 refresh token / PAT 续期，成功后同一账号立即重试一次。

### 可用性检测（手动检修）

检测是检修手段，不做定时扫描，只有手动触发才会发请求：

- **按模型**：模型页每行的「检测」检查该模型在所有普通账号上的表现（PAT / Cloud 账号会跳过，避免批量新建会话）。
- **按账号**：账号行的「检测账号」检查该账号在模型目录前 12 个模型上的表现（包含该账号的 Cloud 后端）。
- 每次检测对被检查的（账号 × 模型）真实发一条 `max_tokens=16` 的请求，会消耗少量额度；单次任务上限 200 个组合。
- 结果按（账号 × 模型）落盘：账号页显示矩阵，模型页显示「可用 x/y」并在悬停时列出失败原因。额度类失败会同时把账号标记为额度用尽。
- 3 小时内的结果会作为选号的软优先级（已知可用 > 未检测 > 已知不可用），过期后不再影响选号；所有账号都不可用时仍会照常尝试。

### 额度巡检

默认每 15 分钟查一次每个账号的额度（账号页可改，0 表示关闭）。巡检失败只记日志，不会改动账号状态；额度用尽会写入账号的「额度用尽」标记并显示预计恢复时间。

## 已知限制

- **可用性检测成本**：检测是手动动作，每次会对目标（账号 × 模型）发一条真实请求（`max_tokens=16`）；一次性检查很多账号时请注意额度消耗。
- **国际版自动签到**：上游按 `Cosy-Machine*` 头过滤设备定向活动。容器内没有 Qoder 客户端原生桥，拿不到真实机器身份，因此国际版只能领到营销活动，无法领到「每日 100 Credits」。国内版不受影响。需要时可通过环境变量注入真实机器身份。
- **不移植的能力**：写 Qoder 客户端本地登录态、本机会话导出、托盘常驻、应用内自动更新、Tauri 桌面壳。
- **端点覆盖**：上游端点写死在 `editions.go`，暂不提供管理页覆盖入口。
- **Cloud 后端**：仅 PAT 账号可用，会先自动创建环境与 Agent，首轮请求延迟较高。

## 目录结构

```
main.go            入口、配置、//go:embed、控制台路由
editions.go        两档位端点与 RSA 公钥
cosy.go            Cosy 头签名（AES-CBC + RSA + MD5）与 legacy 编解码
http.go            JSON 请求与 SSE 流读取
models.go          模型 key / 别名 / 上游目录缓存
chat.go            legacy 与 cloud 双后端流式实现
oauth.go           设备码登录、token 续期
account_info.go    额度、计划、活动签到
store.go           AES-GCM 加密状态存储、账号与额度标记
router.go          选号策略（负载均衡 / 顺序耗尽）与模型可用性加权
probe.go           逐账号逐模型可用性检测（手动）与额度巡检
machine.go         机器身份（国际版签到）
gateway.go         对外 /v1 接口与错误映射
checkin.go         每日签到调度
admin.go           管理 API 与 cookie 会话
proxy.go           内置分档位反代监听
web/               零依赖控制台（index.html / style.css / app.js）
deploy/            快速部署（compose + .env.example + README，不含源码）
```

## 安全说明

- `state.enc` 内含完整登录凭证，权限 0600，目录 0700。备份请按密钥处理。
- 管理 API 只接受 JSON 写请求，并校验 `Origin` 与 `Host` 一致，避免 CSRF。
- `/admin/accounts/export` 导出明文凭证，仅用于本人迁移，不要上传或分享。
- 建议把控制台放在内网或反向代理鉴权之后，并设置 `RELAY_SECURE_COOKIE=true`。
