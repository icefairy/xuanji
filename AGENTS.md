# 璇玑 Xuanji —— AI 协议网关（快速介入指南）

> 生成于 2026-09-10，基于当前代码库实测探测。**本文件是权威上下文**；根目录 CLAUDE.md 与 PLAN.md 是早期规划，已完成/过期的内容以本文件为准。

## 项目是什么

Go 单二进制 + SQLite 的轻量 AI 网关：对外暴露 **OpenAI 协议** 与 **Anthropic 协议** 双入口，上游为多个 OpenAI 兼容端点（vLLM、硅基流动、商汤、DeepSeek 中转、OpenRouter、Ollama、mimo TTS 等），按**计费层级 + 权重 + 优惠时段 + 延迟**自动分流、故障切换、熔断恢复。

定位：个人/小团队自用的一站式网关（one-api / LiteLLM / CC Switch 的轻量替代）。Apache 2.0。

- 仓库：`github.com/icefairy/xuanji`（自建 Gitea `192.168.1.10:3000/icefairy/xuanji-gateway`）；~~Gitee 镜像~~ 已停用（2026-10 删除）
- 最新 tag：v1.7.0（release notes 模板在 `scripts/release_notes_*.md`）
- 测试：`go build ./... && go test ./...`，当时 ~189 个测试全绿

## 运行中的生产实例（勿随意动）

- **主网关**：`/data/xuanji/xuanji-server --port 3001 --db /ssd/migrated/xuanji/xuanji.db`（supervisor 管理，worker `xuanji`）
- **备用网关**：`/data/codes/xuanji-fallback/xuanji-fallback -port 3004`（自研备用 18MB，替代曾经的 oneapi）
- 数据库已从本目录迁移到 `/data/migrated/xuanji/`（本目录下 `xuanji.db` 是 0 字节占位，勿当真实库）
- 本地测试 mock 上游跑在 `/tmp/xuanji-test/`（mock_upstream.js / mock_gemini.js，node 常驻）

## 技术栈

- Go 1.26+（本机），标准库 `net/http`（1.22 增强路由）+ `log/slog`，**无 Web 框架**
- SQLite：`modernc.org/sqlite`（纯 Go 无 CGO），WAL 模式；**全部配置存 SQLite**（首次启动自动建库 + 写入默认配置），config.yaml 仅作样例/兼容
- gjson + sjson（JSON 操作）、tiktoken-go（非流式 token 估算）、yaml.v3、bcrypt+自实现 JWT（HMAC-SHA256，零依赖）
- 前端：Vue 2 CDN + 原生 HTML，`go:embed` 嵌入二进制，无构建工具

## 代码结构

```
cmd/server/main.go        入口：DB 打开 → 组件装配 → buildServeMux 路由 → 优雅退出
cmd/server/web/           管理界面（admin_vue.html + vue/ 第三方静态资源），go:embed 进二进制
internal/proxy/            核心代理：messages(chat)、completions、media(images/audio)、
                           thinking(思考强度归一化)、reasoning_cache/reasoning_content、
                           prompt_cache、fastfail(熔断)、tokenlimit、request_override、
                           strip_fields(字段剥离)、video(视频透传)、maxtokens、imageurl、
                           errordetail、role、tokenizer、arrears(欠费)
internal/admin/            管理 JSON API（JWT 鉴权 + 管理 API key 双轨）
internal/store/             SQLite 数据层（最大文件 ~2700 行）：upstreams/routing_rules/
                           discounts/api_tokens/request_logs/metrics/probes/backups/
                           groups(配额矩阵)/config 表，CRUD 即热重载
internal/auth/             API Key（Bearer / x-api-key 双风格）+ JWT 签发校验
internal/router/           模型 → 上游组路由
internal/health/           每上游独立健康探测 + 三态（healthy/degraded/dead）
internal/quota/            配额策略服务（组×模型 白名单 + 模型级配额，key 可覆盖）
internal/provider/          厂商账号池（codebuddy/cline/qoder，见下节）
internal/anthropic/        对外 Anthropic 协议（/v1/messages）转换
internal/gemini/           Gemini 上游协议转换
internal/ollama/           OLLAMA 上游协议转换
scripts/                   build.sh(编译注入 buildDate) / deploy.sh(编译+supervisor 部署) /
                           create_github_release.sh / create_gitee_release.sh /
                           nightly_push.sh(定时推远端) / pi-autofix.sh(定时自愈) /
                           eval_models.py 评测工具(评分 57 题)
tools/                     模型评测脚本（eval_models.py / run / report）
docs/                      使用说明.md(小白图文)、CHANGELOG、screenshots、usage-guide
dist/                      三平台发布二进制（gzip）
config.example.yaml        YAML 样例（演示 ${ENV} 占位符）
```

## 厂商账号池（internal/provider/）

多个上游不是「一个 base_url + 一个 api_key」，而是一批 OAuth 账号（各自 accessToken /
refreshToken / 有效期 / 额度），需要选号、令牌保鲜、换号重试。这些能力按厂商各自实现，
**共同契约在 `internal/provider/vendor`**，网关只认 `vendor.Pool` 接口。

| 厂商标识 (`upstream.<name>.vendor`) | 包 | 端点 | 说明 |
| --- | --- | --- | --- |
| `codebuddy` | provider/codebuddy | **按账号 domain 自动选**（见下） | 国内版 + 国际版统一池，有签到/积分/OAuth 网页登录 |
| `cline` | provider/cline | — | refresh token 导入（免费额度已耗尽，前端隐藏） |
| `qoder` | provider/qoder | — | 账号由本机设备码登录自产，COSY 签名字段存 credential_json |
| ~~`workbuddy`~~ | ~~provider/workbuddy~~ | — | **2026-11-09 已删除并合并进 codebuddy**（历史标识仍兼容） |

### CodeBuddy 双平台（国内版 / 国际版）—— 2026-11-09 合并后的口径

**为什么合并**：国内版 WorkBuddy 与国内版 CodeBuddy 是同一套账户/积分体系；国际版
WorkBuddy 与国际版 CodeBuddy 也是同一套。上游对话后端同源，官方 CLI 指纹对
`www.codebuddy.ai` 与 `www.workbuddy.ai` 都通（实测均 200）。因此只保留一个厂商池
`codebuddy`，平台差异完全由**账号的 `domain`** 决定。

**平台端点写死在代码里**（`internal/provider/codebuddy/client.go`）：

| 平台 | 端点 | 归属 domain |
| --- | --- | --- |
| `PlatformChina` | `https://copilot.tencent.com` | `*.codebuddy.cn` / `*.tencent.com` / `*.copilot.qq.com` |
| `PlatformInternational` | `https://www.codebuddy.ai` | `*.codebuddy.ai` / `*.workbuddy.ai` |

- **token 是平台绑定的**（2026-11-09 实测）：国际版 token 打 `copilot.tencent.com` 直接
  401，国内版 token 打 `www.codebuddy.ai` 同样 401；refresh_token 更是只在自己平台的
  端点上能换（跨平台回 `12153 invalid_grant`）。
- 因此所有账号相关的出站请求（刷新令牌 / 拉账号信息 / 签到 / 积分 / 转发）都必须走
  `Client.endpointFor(domain)`，**不要**直接用 `c.endpoint()`。
  例外：`Client.Endpoint` 指向非官方地址（本地 mock / 自建反代 / 单测 httptest）时以它为
  准——调用方明确指定了「都去这里」，按 domain 改写会绕过它（`usesOfficialEndpoint`）。
- **用户不需要填任何地址**：`vendor_endpoint` 输入框已从管理页移除；手工导入只要粘贴
  `refresh_token`，平台由 JWT 的 `iss` 自动识别（`DomainFromJWT`），识别不出就依次试
  两个端点（`refreshOnAnyPlatform`）。OAuth 登录一次给出国内/国际两条授权链接。
- **CLI 指纹通吃**：转发统一用 CLI 指纹（`User-Agent: CLI/<v> CodeBuddy/<v>`），国内与
  国际端点都接受。原先 WorkBuddy 的 `User-Agent: WorkBuddy/<v>` + `X-IDE-Type: WorkBuddy`
  指纹在 `www.codebuddy.ai` 会被判 11128，已不再用于转发。
  但**签到/积分接口**仍用 WorkBuddy 桌面端身份头（`workBuddyHeaders`，`X-IDE-Version:
  5.3.14`）——两个平台实测都 200。
- **签到与积分保留**：`/v2/billing/meter/*`（checkin-activity-status / daily-checkin /
  get-user-resource）在两个平台都可用，积分查询是真的能拿到数据，
  「国内版签到赚积分」这条能力完整保留（`scheduler.go` 按账号 domain 各打各的端点）。
- **免费模型**：国际版 `deepseek-v4.1-flash`、`hy3`、`hy4free` 标价 x0.00。
  但 x0.00 ≠ 不受额度限制：账户周期额度耗尽时 `deepseek-v4.1-flash` 仍回
  429 `code 14018 Credits exhausted`，而 `hy3` / `hy4free` 不校验额度照常 200。
- **合并进来的能力**（原 workbuddy 包，现有测试覆盖）：
  会话 id 派生（`SessionIDFromHeader` / `SessionIDFromMessages` /
  `ConversationIDForRequest`）、模型目录（`catalog.go`）、`ProbeAccount` 真实对话探测
  （用免费 `hy3`）、400「原始 body」自愈（`looksLikeParamRejection`）。

### CodeBuddy 指纹版本（升级 CLI 后必看）

网关转发时把请求头伪装成官方 CLI，**版本号必须与官方客户端大体同步**，明显落后容易被风控
认出。当前对齐基准：**codebuddy 2.178.1（2026-10-29）**。

| 字段 | 值 | 说明 |
| --- | --- | --- |
| `User-Agent` | `CLI/<v> CodeBuddy/<v>` | 形态自 2.158.0 起未变（老版本是 `CodeBuddy/1.0`） |
| `X-IDE-Version` / `X-Product-Version` | `<v>` | 二者同值，等于 CLI 版本 |
| `X-Stainless-Package-Version` | `7.39.0` | 2.158.0 及以前是 `6.25.0`，2.17x 起升到 7.39.0 |
| `X-Stainless-Runtime-Version` | `v26.3.0` | 2.151.0 → 2.178.1 一直没变 |

- 常量在 `client.go`：`DefaultCLIVersion` / `DefaultSDKVersion` / `DefaultRuntimeVersion`。
- **版本号自动跟随**：`main.go` 的 `newVendorPool` 用 `codebuddy.DetectCLIVersion()` 覆盖
  `Client.CLIVersion`，读 `~/.local/share/codebuddy/versions/x.y.z` 目录取最大值（且不低于
  `DefaultCLIVersion`）——本机升级 CLI 后网关自动同步，无需改代码。
- 升级跨度大时要重新核对的三处：① 上表四个头 ② `x-codebuddy-request: 1` 这类内部头是否仍在
  ③ 认证/签到/积分路径（`/v2/plugin/auth/*`、`/v2/billing/meter/*`）是否变化。
  核对方法：`grep -aoE "X-[A-Za-z0-9-]{3,40}" ~/.local/share/codebuddy/versions/<v>/codebuddy | sort -u`
  对比新旧版本的头集合；`X-Agent-Runtime`（2.166 起）、`X-Agent-Purpose`、`X-Agent-Type` 等
  都是近年新增，转发属「其他形态」故取 `other` / `conversation` / `main`。
- 管理页 `admin_vue.html` 里 `CODEBUDDY_UA` 预设与提示文案要同步改（纯展示用）。
- 回归测试：`internal/provider/codebuddy/fingerprint_version_test.go` 锁定了上表的值。

### CodeBuddy 接口要点（两个平台通用）

- **认证路径**：token 刷新 `POST /v2/plugin/auth/token/refresh`（带 `X-Refresh-Token` /
  `X-Auth-Refresh-Source: plugin` / `X-Domain`）；账号信息 `GET /v2/plugin/login/account`
  （拿 uid，即转发的 X-User-Id）；OAuth state `POST /v2/plugin/auth/state?platform=VSCode`
  + 轮询 `GET /v2/plugin/auth/token?state=...`（state 与端点必须同平台）。
- **对话**：`POST /v2/chat/completions`（**不套 /v1**）。
- **上游只支持流式**：非流式请求必须先把 body 里 `stream` 改成 true 再发，本地聚合
  SSE → chat.completion（`vendor.AggregateSSEToCompletion`），否则上游返回 11101。
- **首条消息必须是 system**：否则回 `11128`（`ensureSystemFirst` 补空 system）。
- **X-Conversation-ID 必须是 UUIDv7 形态**：缺头/空值/格式不符一律 11128。
- **接入 checklist（新增/改厂商池时照这个过一遍）**：
  1. `newVendorPool` 加分派 case + `canonicalVendor`/`vendorAliases`（main.go）
  2. `setEndpoint` type switch 登记（否则 `vendor_endpoint` 热更新对该厂商不生效）
  3. `importVendorAccount` 分派（管理页「+ 手工导入」）
  4. 管理页 `admin_vue.html`：`vendorList` / `vendorNames` / `vendorProfiles` / `vendorCanManualImport` / `vendorCanOAuth`（**不要**再提供 `vendor_endpoint` 输入框：端点应写死在 provider 包里）
  5. 测试：`internal/provider/<vendor>/` 下补 `*_test.go`（身份头、刷新解析、非流式聚合、换号重试）

---

## 核心行为（必须理解再做改动）

1. **协议**：内部统一 OpenAI 结构；Anthropic /gemini /ollama 只在入口/出口转换；SSE 流式一般**逐行透传不解析**，仅转换时解析
2. **路由优先级**（写死在 proxy）：`tier（免费 free < 包月 subscription < 按量payg）→ weight 高优先 → 优惠时段 → 健康延迟低优先`；同层失败逐个尝试，整层失败升级下一计费层，全失败返回 502
3. **健康检查**：按上游 `kind`（chat/emb/rerank/tts/asr/image）选探测端点，占位模型名 + 无凭证请求，零推理消耗；**2xx 与全部 4xx 算"服务在线"，仅 5xx/超时/断连判 dead**——不要误判纯 TTS/embedding 上游；客户端断连（context.Canceled）不拉黑上游
4. **思考强度归一化**：客户端传标准 `reasoning_effort: none|low|medium|high`，网关按模型族自动转换（DeepSeek=原生、商汤=output_config.effort、Kimi/GLM=thinking.type 开关、Qwen=enable_thinking + 分档 budget、OpenAI=透传）；无 reasoning_effort 时零开销原样透传
5. **最佳思考等级**：DB 预置推荐值（deepseek-v4-flash=high 等），系统设置"自动设置"/"强制覆盖"两开关
6. **reasoning_content 回传**：仅对 DeepSeek 模型注入指纹；缓存双写(内存+SQLite, 保留7天)，自动学习模型 token 上限并 clamp
7. **配额**：internal/quota 组×模型矩阵；数据库 `admin.groups` 表；API Key 可设 policy 覆盖；有 management 页「分组配额」
8. **配置热重载**：admin CRUD → 写 DB → 触发 reload（`reloadConfig`），在途请求用旧配置，新请求用新
9. **User-Agent**：上游默认 UA = config.DefaultUpstreamUserAgent（可系统设置改），放 Header

## 鉴权体系

- **管理页**：`/` 登录（默认 admin / xuanji123，**生产已改**），JWT `Bearer` 携带，`/admin/*` 全走 `adminAuth`（除 /admin/login）
- **管理 API key**：config 表 `admin.api_key`，AI 助手免登录改配置用（`/api/admin/*` 需单独 header）——见 main.go `adminKeyAuth`
- **下游客户端**：签发 API Key（auth 包），支持 `Authorization: Bearer <key>` 或 `x-api-key: <key>` 双风格请求
- **磁盘上的 web/ 目录 vs 嵌入资源**：磁盘 `web/` 存在则优先（开发热改）；发布/部署后**不要**在磁盘放 web/，会遮蔽嵌入资源（详见 deploy.sh 注释）

## 数据库注意

- 库表（`internal/store/store.go`，唯一数据访问层，含自动建列 `ensureColumn`——加字段时在 store.go 里做，旧库自动 ALTER）：upstreams、routing_rules、discounts、api_tokens、groups + group_model_quota（配额矩阵）、client_profiles、effort_config（思考等级）、model_prices、model_token_limits（token 上限自动学习）、reasoning_cache、request_log、daily_stats、health_probe_log、upstream_model_arrears、video_jobs、users、config
- 配置文件化后 **config.yaml 不再管运行**（仅样例）；任务标志 `-db`、`-port` 控制运行参数

## Git 工作流

- 分支：`main`（主开发）、`public`（对外公开版）、`backup-public`（备份）
- 远端 3 个：github（git@ssh）、gitee（https）、gitea（内网 http，**URL 含凭据，勿提交到任何文档**）
- **daily_push.sh**（cron 每日 + pi-autofix.sh 自愈）：auto-commit 未提交变更（`chore: auto-commit pending changes at %s`）
- 发版：先 build.sh 编译三平台 → 按 xuanji-release skill 走（写 release notes → 推 tag → GitHub Release；Gitee 镜像已停用）
- **push 前必看**：`git status` 工作区是否干净，.env / config.yaml / *.db / 二进制不得入版本

## 常用命令

```bash
go build ./... && go test ./...          # 全量构建+测试（改动后必跑）
./scripts/build.sh vX.Y.Z              # 编译 xuanji-server（注入 buildDate）
./deploy.sh 3001                       # 一键部署到 supervisor（生产用，别在本地瞎跑）
./xuanji-server --port 8787 --db ./xuanji.db  # 本地起服务
curl http://127.0.0.1:3001/healthz    # 探活
```

## 踩过的坑（写代码时避免）

- 客户端断连时 `context.Canceled` 曾导致上游被误拉黑——判死前必须区分"客户端断"与"上游断"
- token 计数：流式用 `stream_options.include_usage` 逐 chunk 解析；非流式回退 tiktoken 估算（内部有 cl100k_base.tiktoken 内置文件）
- image_url 曾强制拍平嵌套，后改**上游可配开关，默认保留 OpenAI 标准嵌套格式**（反转了，注意别又拍平）
- `reasoning_content` 注入只能对 DeepSeek 模型，防伤其他模型（严格上游 400 校验测试别删）
- 透传的 4xx（如 413）不算上游健康失败——透传状态码决定是否熔断
- supervisor 部署用 `--port` / `-db` 参数，端口改在 supervisor 配置而非 config