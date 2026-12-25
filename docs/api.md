# API 契约 v1

所有 `/api/v1/**` 返回信封 `{ "code": 0, "msg": "ok", "data": … }`（规范见 `CONVENTIONS.md` §4）。
字段命名 camelCase；时间 RFC3339（UTC）；分页参数 `page` / `page_size`。

## 语言

`msg` 和 `data.fields[].msg` 按请求的 `Accept-Language` 渲染，支持 `zh-CN`（默认）和 `en`；
认不出的语言回落到默认。**以 `code` 为准，不要匹配 `msg` 文本** —— 同一个码在不同语言下
文案不同，且文案可能改，码不会。

```
Accept-Language: en     → {"code":1002,"msg":"Please sign in"}
Accept-Language: zh-CN  → {"code":1002,"msg":"请先登录"}
```

两个例外不翻译：上游（Kargo / Argo CD / Registry）的错误按下面 4002 / 5002 的约定不翻译，去掉地址和凭据并截断后透传；
审计记录的 action 与 detail 固定英文（留证材料应当与读者无关）。详见 `docs/designs/i18n.md`。

## 错误码

下表的 msg 是 `zh-CN` 下的文案，仅供辨识；程序判断请用 code。

| code | HTTP | 默认 msg（zh-CN） | 说明 |
|---:|---:|---|---|
| 0 | 200 | ok | |
| **通用** ||||
| 1001 | 400 | 请求格式错误 | JSON 无法解析、未知字段、同一对象里字段重复（大小写不同也算）、body 过大 |
| 1002 | 401 | 请先登录 | 无 session 或已过期 |
| 1003 | 403 | 没有权限 | 非管理员 / 无环境权限 |
| 1004 | 404 | 资源不存在 | |
| 1005 | 409 | 状态冲突 | |
| 1006 | 429 | 请求过于频繁 | |
| 1007 | 400 | 参数校验失败 | `data.fields: [{field, msg}]` |
| 1008 | 415 | 请使用 application/json | |
| 1009 | 403 | 跨站请求被拒绝 | Origin/Referer 与 Host 不一致 |
| 1099 | 500 | 服务内部错误 | msg 附带 request id |
| **认证 / 账号 / setup** ||||
| 2001 | 401 | 用户名或密码错误 | 用户不存在、密码错、账号停用统一此码 |
| 2002 | 429 | 尝试次数过多，请 15 分钟后再试 | |
| 2003 | 409 | Tide 尚未初始化 | 未初始化时访问业务接口 |
| 2004 | 403 | setup token 不正确 | |
| 2005 | 409 | Tide 已经初始化 | |
| 2006 | 403 | 请先验证 setup token | |
| 2010 | 409 | 用户名已存在 | |
| 2011 | 404 | 用户不存在 | |
| 2012 | 400 | 不能对自己执行该操作 | 停用自己、移除自己的管理员、重置自己的密码 |
| 2013 | 400 | 至少需要保留一个可用的管理员 | |
| 2014 | 400 | SSO 账号的密码请在身份提供方修改 | |
| 2015 | 400 | 请输入验证码 | 该账号或 IP 近期失败次数达到阈值，需要验证码 |
| 2016 | 400 | 验证码错误或已过期，请重新输入 | 验证码一次性，校验后即作废 |
| 2017 | 400 | SSO 账号的资料请在身份提供方修改 | |
| 2018 | 403 | 本地账号登录仅限管理员 | 「登录与安全」开启了 localLoginAdminsOnly，且密码已校验通过 |
| 2020 | 404 | 角色不存在 | |
| 2021 | 400 | 内置角色不能修改或删除 | |
| 2022 | 409 | 角色 ID 已存在 | |
| 2023 | 409 | 该授权已存在 | 角色 + 主体 + 环境 + 项目 + 类型完全相同时才算重复 |
| 2024 | 404 | 授权不存在 | |
| 2025 | 404 | 组不存在 | |
| 2026 | 409 | 组已存在 | |
| 2030 | 401 | CI 令牌无效或已撤销 | 只用于 `/ci/releases`、`/ci/registry`；撤销和不存在给同一个答复 |
| **发布单** ||||
| 3001 | 404 | 发布单不存在 | |
| 3002 | 409 | 该服务在这个环境已有进行中的发布单 | |
| 3003 | 425 | 请先阅读清单 | 阅读时间未到（发布策略 `confirmReadSeconds`，最低 3 秒；没有需要注意内容的单不等待） |
| 3004 | 410 | 确认已过期，请取消后重新建单 | |
| 3005 | 409 | 发布单当前状态不允许该操作 | |
| 3006 | 409 | 确认的制品与发布单不一致，请刷新 | |
| 3007 | 400 | 制品不可用于该环境 | msg 为具体原因 |
| 3008 | 423 | 该环境处于封版期 | msg 含封版名称；建单和确认都会拒绝 |
| 3009 | 409 | 前序类型还有进行中的变更 | 服务目录配置了批量维度时，同项目同环境里排在前面的类型（如后端）有在途变更，不能发起后面的类型（如前端）；msg 含具体发布单 |
| 3010 | 422 | 未满足该环境强制的发布阈值 | 发布策略把最短验证时长（`soakEnforced`）、跨版本阈值（`versionJumpEnforced`）或未同步配置（`configDriftEnforced`）设为强制的环境里，候选制品验证时长不足、跨越版本过多，或部署仓有未同步的配置且没有选择同时同步；msg 写明哪一项、差多少 |
| 3011 | 403 | 你不是这张发布单的审批人 | 发布策略的审批规则里没有你（按用户或组匹配） |
| 3012 | 403 | 不能审批自己发起的发布单 | |
| 3013 | 409 | 审批已超时，发布单已取消 | |
| 3014 | 409 | 你已经审批过这张发布单 | 每人每张单只能表态一次 |
| 3020 | 403 | 该环境未开启 CI 触发发布 | 环境的 `ci` 为 `off`（默认）；该环境的 Kargo Stage 从上游 Stage 取货（不是 `sources.direct`）时也用这个码，msg 说明新镜像到不了这个环境 |
| **上游与服务目录** ||||
| 4001 | 503 | 还没有配置上游 | |
| 4002 | 502 | 上游返回错误 | msg 为上游的错误，去掉地址和凭据并截断（800 字符）；完整内容在服务端日志，按 `request_id` 查 |
| 4003 | 504 | 上游响应超时 | |
| 4004 | 422 | 上游连通性检查未通过，未保存 | `data.results` 为检查结果（此码例外带 data） |
| 4005 | 404 | 服务不存在 | |
| 4006 | 404 | 服务未部署到该环境 | |
| 4007 | 400 | 该环境未被 Kargo 管理 | 服务所在上游没配 Kargo（只读上游）时也是这个码，msg 写明上游名 |
| 4008 | 409 | 服务名有冲突，不能发起变更 | msg 带冲突说明，见 `Service.conflicts` |
| **设置** ||||
| 5001 | 404 | 未知的设置项 | |
| 5002 | 502 | 测试消息发送失败 | msg 为渠道返回的错误，处理同 4002 |

## 公共

### `GET /healthz` · `GET /readyz`
纯文本 `ok`。`/readyz` 检查数据库连通。

### `GET /metrics`
Prometheus 文本格式，不走信封。由 `server.metrics` 开关（默认开）；配置了 `server.metrics_token` 时要求 `Authorization: Bearer <token>`。指标清单见 `docs/architecture.md` §可观测性。

## 认证

### `GET /api/v1/auth/methods`
→ `{ initialized: bool, sso: bool }`

### `GET /api/v1/auth/challenge?username=`
→ `{ captchaRequired: bool, captchaId?: string, captchaImage?: string }`（`captchaImage` 为 PNG data URI）。
需要验证码时每次调用签发一张新的，5 分钟有效，一次性。错误：2002。

### `POST /api/v1/auth/login`
`{ username, password, captchaId?, captchaCode? }` → `{ user: User }`，并设置 session Cookie。
错误：1007、2001、2002、2003、2015、2016。

**防爆破**（计数来自审计日志，15 分钟窗口，多副本一致）：

| 条件 | 结果 |
|---|---|
| 账号失败 ≥ 3 次，或同一 IP 失败 ≥ 5 次 | 需要验证码（2015 / 2016）；未通过验证码时不校验密码 |
| 账号失败 ≥ 10 次，或同一 IP 失败 ≥ 30 次 | 直接拒绝（2002），直到窗口过去 |

账号成功登录后，该账号之前的失败不再计入。前端在登录失败（2001/2015/2016）后调用 `/auth/challenge` 刷新是否需要验证码。

### `POST /api/v1/auth/logout`
→ `null`

### `GET /api/v1/auth/sso/login?return=/path` · `GET /api/v1/auth/sso/callback`
浏览器跳转（302），不返回信封。失败跳 `/login?error=<msg>`。`return` 只接受站内相对路径。

## Setup

页面入口 `/sso?return=/path`（前端路由，不是接口）：给 SSO 应用门户用。没登录且配置了 SSO 时直接跳 `sso/login`，不经过登录页；已登录直接进 `return`；没配置 SSO 时显示普通登录页。SSO 失败回到 `/login?error=`，不会循环。

SSO 登录时，Tide 从 ID Token 的 `groupsClaim` 字段（默认 `groups`）读取角色或组，作为用户的组，角色绑定用 `group:<名字>` 授权。支持的形状：字符串列表、单个字符串（逗号或空格分隔）、对象列表（依次取 `code`、`value`、`key`、`id`、`name`、`role`）；字段名带点且没有同名字段时按嵌套路径取，如 `resource_access.tide.roles`。每人最多 100 个，每个最长 255 字符，其余形状一律忽略。每次登录刷新。登录审计 `auth.login` 的 `detail.claims` 记录令牌里的字段名（不含值），用来确认角色放在哪个字段。

飞书艾特：SSO 设置的 `larkIdClaim`（如 `lark_user_id`）指定 ID Token 里放用户飞书 user_id 或 open_id 的字段，每次登录有值就更新用户的飞书 ID（来源记为 `sso`）；没有值则保留原值。管理员也可以用 `PUT /api/v1/users/:user/lark`（权限 users.manage）`{ larkId }` 手动设置，空字符串为清除，来源记为 `manual`，写审计 `user.lark`。飞书 ID 只接受 `[A-Za-z0-9_-]{1,64}`（数据库约束同样检查），因为它会写进消息卡片。`User` 多两个字段 `larkId?`、`larkIdSource?`（`sso` | `manual`）。

发到飞书渠道的发布单卡片会艾特：在 Tide 上发起这张单的人（该单的所有事件都艾特），等待审批时另加审批规则里的审批人（`user:` 和 `group:`，组含 IdP 组和 Tide 组）。CI 建的单不艾特，CI 构建通知也不艾特。没有飞书 ID 或已禁用的人跳过，最多 50 人。每条通知规则可用 `noMention: true` 关掉艾特（默认艾特）；同一渠道被多条规则命中时，任一条没关就艾特。

Teams 渠道发 Adaptive Card（`{"type":"message","attachments":[{"contentType":"application/vnd.microsoft.card.adaptive","content":…}]}`），传入 Webhook 和 Power Automate 工作流都接收这个格式，内容与飞书卡片一致。Teams 艾特用 Microsoft Entra 用户 Object ID：卡片文字里写 `<at>名字</at>`，`msteams.entities` 里给出 `mentioned.id`；艾特对象和规则开关与飞书相同。用户的 Teams ID 来源同飞书 ID：SSO 设置 `teamsIdClaim`（如 `entra_oid`），或 `PUT /api/v1/users/:user/teams` `{ teamsId }` 手填（权限 users.manage，审计 `user.teams`），只接受 36 位 GUID。`User` 多 `teamsId?`、`teamsIdSource?`。卡片超过 26 KB 时从末尾截掉明细行并注明省略了几行（Teams 上限 28 KB）。点渠道的「测试」时，测试卡片会艾特点测试的人（有飞书 ID 时），用来确认这个渠道能艾特到人。

Telegram 渠道调用 `sendMessage`，`parse_mode` 为 `HTML`，内容与飞书卡片一致，所有取自发布单、构建和用户的值都做 HTML 转义；有 `baseUrl` 时带一个跳回发布单的按钮，关掉链接预览，超过 4000 字从末尾截掉明细行。Telegram 艾特用数字用户 ID（`<a href="tg://user?id=…">名字</a>`），艾特对象和规则开关与飞书相同。用户的 Telegram ID 只能由管理员用 `PUT /api/v1/users/:user/telegram` `{ telegramId }` 设置（权限 users.manage，审计 `user.telegram`），只接受 `^[1-9][0-9]{0,15}$`，空字符串为清除。`User` 多 `telegramId?`。发送失败的错误信息里，地址只保留协议和主机（Token 在路径里）。

### `GET /api/v1/setup/state`
→ `{ initialized: bool, tokenVerified: bool, passwordPolicy: PasswordPolicy }`
已初始化后所有 setup 接口返回 1004。

### `POST /api/v1/setup/token`
`{ token }` → `null`，设置 setup Cookie（2 小时）。错误：1007、2004、1006。

### `POST /api/v1/setup/admin`
`{ username, name, password, confirmPassword }` → `{ user: User }`，同时完成初始化并登录。
错误：2006、1007（字段：username / name / password / confirmPassword）、2005。

`PasswordPolicy = { minLength: 12, maxBytes: 72 }`

## 权限

每个接口声明所需权限（见 `docs/designs/admin-console.md` §3）。全局权限不足返回 1003；环境权限在处理时按目标环境检查，同样返回 1003，并写审计 `permission.denied`。

`Permission = "services.view" | "releases.view" | "audit.view" | "users.manage" | "roles.manage" | "environments.manage" | "notifications.manage" | "settings.manage" | "pipelines.generate" | "ci.manage" | "pods.view" | "releases.create" | "releases.restart" | "releases.sync" | "releases.scale" | "releases.cancel_any"`

`Tier = "development" | "testing" | "staging" | "production"`

| 接口 | 权限 |
|---|---|
| `/me/**`、`/auth/**` | 登录即可 |
| `/overview`、`/services/**`（除 pods） | services.view |
| `/services/:service/envs/:env/pods/**` | pods.view @ env |
| `GET /releases`、`GET /releases/:id` | releases.view |
| `POST /releases`、`confirm` | 升级条目 releases.create @ env，重启条目 releases.restart @ env，配置同步条目 releases.sync @ env；确认只能由发起人本人 |
| `GET /services/:service/envs/:env/config-diff` | releases.create 或 releases.sync @ env |
| `cancel` | 自己的单：同上；他人的单 releases.cancel_any @ env |
| `/audit` | audit.view |
| `/users/**`、`/groups/**` | users.manage（GET 也允许 roles.manage） |
| `/roles/**`、`/role-bindings/**`、`/rbac/**` | roles.manage |
| `/settings/**` | 按分区，见「设置」 |

## 当前用户与个人中心

### `GET /api/v1/me`
```
{ user: User,
  permissions: Permission[],                 // 全局权限（admin 为全部）
  envPermissions: { [env]: Permission[] },   // 环境作用域权限（不区分项目 / 类型，只用于粗粒度展示）
  scopedGrants: ScopedGrant[],               // 按服务判断用这个
  canOperate: { [env]: bool },               // = envPermissions[env] 含 releases.create
  envOrder: string[],
  environments: EnvironmentInfo[],
  app: AppInfo }
```
- `User = { id, sub, name, email?, groups: string[], localGroups: string[], method: "local" | "oidc", username? }`
- `EnvironmentInfo = { name, displayName, tier: Tier, description }`
- `ScopedGrant = { permissions: Permission[], envs: string[], projects: string[], types: string[] }`：一条授权给出的环境权限，`envs` 已把 `tier:` 展开成环境名；`projects`、`types` 为空或含 `*` 表示不限。判断某个服务能不能操作：存在一条 grant 同时满足权限、环境、项目、类型（类型取服务目录 `batchDimension` 维度的取值；服务目录里查不到项目 / 类型时，只有不限范围的授权命中）。
- `AppInfo = { siteName, announcement?: { level: "info" | "warning", text }, jiraBaseUrl?, jiraRequired: string[], reasonRequired: string[], soakEnforced: string[], versionJumpEnforced: string[], configDriftEnforced: string[], minSoakMinutes, multiVersionJump, confirmReadSeconds, activeFreezes: Freeze[], approvals: ApprovalInfo[], dimensions: Dimension[], batchDimension }`，其中 `activeFreezes` 只含当前时刻生效的封版。`ApprovalInfo = { envs, projects, types, rule }`，`rule = { name, approvers, mode, minApprovals, timeoutMinutes }`，用来在建单前告诉人「这一单会不会进审批、谁批」。

### `PUT /api/v1/me/profile`
`{ name }`（1–64）→ `User`。SSO 账号返回 2017。

### `PUT /api/v1/me/password`
`{ currentPassword, newPassword, confirmPassword }` → `null`；成功后该账号所有 session 失效。
错误：2014、1007（currentPassword 不正确也以字段错误返回）。

### `GET /api/v1/me/sessions`
→ `{ items: Session[] }`，`Session = { id, current: bool, createdAt, expiresAt, clientIp?, userAgent? }`

### `DELETE /api/v1/me/sessions/:id`
下线自己的另一个会话 → `null`。`id` 为 64 位 hex。不能下线当前会话（2012，请用退出登录）。错误：1004。

### `GET /api/v1/me/bindings`
我生效的授权 → `{ items: EffectiveBinding[] }`
`EffectiveBinding = RoleBinding & { via: "user" | "group" | "all" }`

### `GET /api/v1/me/activity?page=&page_size=`
我作为操作人的审计记录 → `{ items: AuditEntry[], total, page, page_size }`

## 总览与服务

### `GET /api/v1/overview`
→ `{ upstreams: UpstreamStatus[], upstreamError?: { code, msg }, envOrder, envStats: { [env]: { services, unexpected } }, unexpected: Deployment[], serviceCount, domainCount, inFlight: Release[], myInFlight, recentFailed: Release[], recent: Release[], today: { total, succeeded } }`

### `GET /api/v1/services?fresh=true`
`Service = { name, project, short, domain, dimensions, envs }`

`short` 是去掉项目前缀的服务名：项目 globex 下的 `globex-x` 短名为 `x`；没有这个前缀时等于 `name`。服务身份仍是 `name`（Argo CD Application 名在整套 Argo 里唯一，服务名重名的业务线因此带前缀），`short` 只用于显示和识别人输入的名字（批量页粘贴时，全名匹配不到就在该环境的服务里按短名找，多个项目都有时按页面所选项目区分，仍区分不了就报错）。
→ `{ services: Service[], envOrder, upstreams: UpstreamStatus[], at, inFlight: { "<service>/<env>": releaseId } }`
错误：4001。

`Service.envs[env].tag / digest / freight` 是 Kargo 记录的当前版本，新发布单以它为起点。
`running` 只在实际运行的版本和它不一致、且不是发布进行中时出现（Argo CD 已同步、没有进行中的操作和晋级、不在滚动中），值是 Pod 实际运行的 tag。蓝绿或金丝雀在 Tide 之外被中止、或有人绕过 Kargo 改了版本时会这样；页面显示实际运行的版本，并标出 Kargo 的记录。

`UpstreamStatus.kargoConfigured` 为 `false` 表示只读上游，此时 `kargoOk` 也是 `false`，但不算故障、没有 `kargoError`。`Deployment.readOnly` 为 `true` 表示它所在上游是只读的。

`UpstreamStatus.expiring = CredentialExpiry[]`（`{ upstream, kind, expires, days }`，`kind` 为
`kargo` / `argocd` / `registry`，`days` 过期后为负）列出 14 天内到期的上游凭据，按剩余天数升序。
只有在「管理 → 上游」里填了到期日的凭据才会出现——Tide 不解析 token 本身。没有填的、以及
还早的，这个字段整个不出现。

`UpstreamStatus.registryFailed / registryError / registryAuth`：本次读镜像元数据失败的个数、
其中一条错误（处理同 4002）、以及这些失败是不是**认证被拒**。失败不影响服务列表，
只让语义版本、构建时间这些字段变空；`registryAuth: true` 表示换凭据能解决，网络等不来。

`UpstreamStatus.catalog = { applications, kept, noEnv, otherEnv }` 是这个上游本次读到的
Application 去向。`applications > 0 && kept == 0` 表示服务目录的配置一条都没匹配上——
上游不是空的，`noEnv` 说明环境维度取不到（通常是环境 label 配错），`otherEnv` 是解析出的
环境不归这个上游管（正常，平台类应用会落在这里）。

### `GET /api/v1/kargo/generate?upstream=&domain=`
权限 pipelines.generate 或 environments.manage。按业务域生成 Kargo 流水线配置，**只返回文本，不写任何地方**。
`domain` 为空时生成全部。`upstream` 选上游（一套 Argo CD + Kargo），为空取第一个上游。只生成该上游负责的环境：同一个服务的 dev/qa 在一个站点、uat/prod 在另一个站点时，各站点只拿到自己的 Stage，另一站点的环境不会出现。

→ `{ result: { domains: [{name, services, warehouses, stages, files: [{path, yaml}]}],
skipped: [{service, env?, reason}], services, warehouses, stages, fileCount },
domains: [{name, services}], at, pushable, upstream, upstreams }`

`pushable` 表示流水线仓库已配置、可以推送。页面据此决定推送按钮，不去读设置：
只有 pipelines.generate 的人读不到仓库配置。

生成结果**按业务域分组**：业务域就是一个 Kargo Project，也是人 review 的单位。

- 一个业务域一个 Kargo Project，一个 Project 一个共享的 `PromotionTask`
- 一个服务一个 Warehouse；服务**实际部署到**的每个环境一个 Stage，按环境顺序串成晋级链，
  第一个环境 `sources.direct: true`（CI 推的新镜像只能落在 direct 的环境）
- 生成不了的逐条进 `skipped` 并说明原因，不静默跳过

### `GET /api/v1/kargo/generate.zip?upstream=&domain=`
同上，返回 zip 文件（`application/zip`，**不走信封**）。范围内没有可生成的内容时返回 1004。

### `POST /api/v1/kargo/push`
权限 pipelines.generate 或 environments.manage。`{ upstream?, domain?, message? }` → `{ commit: {id, short_id, web_url}, branch, files, result }`

把生成的内容**一次提交**到「流水线仓库」设置里配置的仓库，写 git 不写集群。支持 GitLab
和 Gitea，两家的接口差别关在各自的客户端里：GitLab 要纯文本、没有 upsert，Gitea 要
base64、更新还得带被替换文件的 blob SHA；创建分支的方式也不同。分支不存在时从默认分支
创建。该上游没有自己的流水线仓库配置时返回 4001，**不会退回到别的上游的仓库**。只有该上游的 Argo CD 连不上才拒绝推送，另一个上游的故障不影响。写审计 `kargo.push`（含 `upstream`、`pathPrefix`）。

整个请求（含重建目录）最多 50 秒，到点返回 4003，`msg` 写明是没有推送，还是提交已发出、结果未知。结果未知时也写审计，`detail.incomplete = true`、`detail.unknown = "commit"`，没有 `commit`。

### `GET /api/v1/services/:service?env=`
→ `{ service: Service, releases: Release[] }`。错误：4005。

`releases` 是这个服务最近 20 条发布记录，**跨全部环境**；`env` 把它收窄到一个环境。
收窄在服务端做：客户端过滤那 20 条，会在某个环境记录较多时把其他环境显示成「没有发布记录」。

### `GET /api/v1/services/:service/envs/:env`
→ `{ deployment: Deployment, live: Live, canOperate: bool, can: { create, sync, restart, pods }, releases: Release[], promotions: PromotionView[], promotionsError?: string, conflicts?: string[] }`（`can` 按这个服务的项目 / 类型判断；`canOperate` = `can.create`）
错误：4005、4006。

### `GET /api/v1/services/:service/envs/:env/candidates?all=true`
→ `Candidates { deployment, upstreamStages, warehouses, direct, items, availableCount, totalCount }`。
只列该 Stage 的 `requestedFreight` 里声明的 Warehouse 产出的制品（同一 Kargo 项目里的其他 Warehouse 不出现）；
`upstreamStages` 为空、`direct=true` 表示该环境直接使用 CI 制品。
旧仓库的制品：Stage 的晋级变量 `imageRepo` 是晋级时取镜像用的仓库。制品里没有这个仓库的镜像（Warehouse 改过订阅地址后留下的旧制品，tag 和 digest 可能都相同），标 `available=false`、`stale=<旧仓库>`，建单时拒绝（3007）。CI 按 digest 找制品时只认非旧仓库的那份。
跨站点验证：环境配置了 `promotesFrom`，且该服务在来源环境属于另一个 Kargo 项目（通常是另一个站点）时，返回 `gate = { env, upstream, project, stage, label, problem? }`：
- 到来源 Kargo 查 Freight，按镜像 digest 匹配在来源 Stage 的 `verifiedIn`；匹配不到的候选 `available=false`，匹配到的在 `verifiedIn` 追加 `{ stage: label, since: verifiedAt }`（最短验证时长也按它计算），`label` 同时加入 `upstreamStages`。
- 该服务没部署到来源环境、来源不受 Kargo 管理或读取失败时写入 `problem`，所有候选不可用（失败即拒绝）。
- 同一 Kargo 项目内由 Kargo 自己的上游 Stage 保证，不返回 `gate`。
建单时校验同样规则（3007，msg 写明未在哪里验证），并把来源记入 `ImagePayload.verified = { env, upstream, project, stage, digest, verifiedAt }`；执行前再查一次，已不在来源的验证记录里则条目失败。
错误：4005、4006、4007、4002、4003。

### `GET /api/v1/services/:service/envs/:env/config-diff?refresh=true`
同步该服务在 Argo CD 中的应用会改变什么（部署仓 git 与集群的差异，不限镜像）。`refresh=true` 先让 Argo CD 重新读取 git（最多等 8 秒）；只读上游不触发重新读取，照常返回比对结果。
→ `ConfigDiff = { app, revision, sync, changes: ResourceChange[], needsRestart }`
- `ResourceChange = { group?, kind, namespace?, name, action: "create" | "update" | "delete", diff, truncated? }`：`diff` 为清单的统一 diff（YAML，去掉 status、managedFields 等集群字段；Secret 值由 Argo CD 打码），单项超过 16 KiB 截断。
- 删除只列 Argo CD 标记为需要清理（`requiresPruning`）的资源。hook 资源不计入。
- `needsRestart`：只有 ConfigMap / Secret 被修改、没有工作负载变化，Pod 不会自动拿到新值。
错误：4005、4006、4002、4003。

### `GET /api/v1/services/:service/envs/:env/pods/:pod/logs?container=&tail=500`
`tail` 1–5000。→ `{ lines: LogLine[] }`

### `GET /api/v1/services/:service/envs/:env/pods/:pod/events?uid=`
`uid` 必填（UUID）。→ `{ events: Event[] }`

路径参数规则：`service` 为 DNS-1123 名称（≤ 253）；`env` 必须在已配置的环境中；`pod` 为 DNS-1123 子域名；`container` 为 DNS-1123 label。

## 发布单

### `POST /api/v1/releases`
```json
{ "env": "uat", "jiraTicket": "OPS-1234", "reason": "…", "title": "",
  "items": [{ "kind": "image", "service": "web-portal", "freight": "<40 hex>", "sequence": 1, "withConfig": false }] }
```
条目类型 `kind`：
- `image`（默认）：晋级 `freight` 指定的制品，经 Kargo 执行。
- `restart`：保持当前版本，滚动重启该服务在 Argo CD 中的 Deployment / StatefulSet / DaemonSet（Argo CD 内置 `restart` 动作，token 需要 `applications, action/apps/<Kind>/restart` 权限）。不需要 `freight`，也不要求环境被 Kargo 管理。用于配置变更（如 Nacos、ConfigMap）后让服务重新加载。
  环境由 Kargo 管理时，Stage 有进行中的晋级（例如 dev 自动晋级）则拒绝建单，执行前再检查一次。
  重启只给 Pod 模板加 `kubectl.kubernetes.io/restartedAt` 注解；Argo CD 以 last-applied 做比对，应用仍是 Synced，
  之后 Kargo 的 argocd-update 同步也不会移除它或再触发滚动（已在本地环境实测）。
- `sync`：保持当前版本，把部署仓里镜像以外的变更（环境变量、资源、ConfigMap、新增或删除的资源）同步到集群。不需要 `freight`。建单时按 `config-diff` 计算并把差异存入条目（`SyncPayload.changes`），没有差异返回 1007。
  - `prune`：差异里有删除时必须为 `true`，否则 1007（`items.N.prune`）。
  - `restart`：同步后滚动重启工作负载；只改了 ConfigMap / Secret（`needsRestart`）时自动为 `true`。
  - 执行前重新比对：差异（资源、动作、diff 文本）与建单时不一致则条目失败，需要重新建单；部署仓是共享的，git 修订号本身可以变。之后调用 Argo CD sync（token 需要 `applications, sync` 权限），等同步操作成功、（需要时）重启完成、全部工作负载滚动就绪才算成功。
  - 回滚配置不在 Tide 里做：在部署仓 revert 后再发一张 `sync`。
- `image` 的 `withConfig`：Kargo 晋级会同步整个应用，部署仓里未同步的配置会随升级生效。建单时总是比对一次：有差异时记入 `ImagePayload.configChanges`；`withConfig=false` 时追加异常 `config_drift`，发布策略 `configDriftEnforced` 选中的环境里返回 3010（先发 `sync`，或勾选同时同步）；`withConfig=true` 表示发起人已查看并同意一起同步。
- `image` 在没有开自动同步的应用上：晋级只到推 git 为止，Argo CD 不会自己应用，所以 Tide 在晋级成功后调一次 sync（token 需要 `applications, sync` 权限），再等滚动就绪。开了自动同步的应用不调。
  - 同步前重新比对，只放行这张单展示过的东西：建单时记下的 `configChanges`，加上工作负载里的镜像行。此后才进 git 的改动（别的资源、工作负载里镜像以外的行、新的删除）都会让条目失败并且不同步；此时新 tag 已在 git 里，需要重新建单。
  - 删除只在两个条件都满足时执行：这项删除在建单时已列入 `configChanges`，并且 `withConfig=true`。否则同步不带 prune，资源留在集群里。
  - `Namespace` 永不删除，`sync` 单同样拒绝。
  - 同步固定在刚比对过的修订号上；同步操作失败则条目失败，带上 Argo CD 的原话。
- `prune`、`restart` 只能用于 `sync`，`withConfig` 只能用于 `image`（1007）。

同一服务同一环境同时只能有一个进行中的变更（升级、重启或配置同步）。

多条目（批量）规则：
- 所有条目同一种 `kind`（1007，`items.N.kind`）。
- 所有服务属于同一个项目，且项目非空（1007，`items.N.service`）。项目取服务目录的 `projectLabel`，没有时取 Kargo 项目。
- 服务目录配置了 `batchDimension` 时，所有服务该维度取值相同（1007，`items.N.service`）；并且按该维度配置的取值顺序先后变更：同项目同环境里排在前面的取值还有在途（待确认 / 执行中）的发布单时，拒绝排在后面的取值（3009），单个服务的发布单同样受此约束。
- `sequence` 相同的条目并行执行；较大的等较小的全部结束再开始，前面有失败则后面跳过。

建单时每个条目要问上游三件事：这个 Stage、这个 Stage 能收的制品、以及整个 Kargo 项目的制品。
后两者里**整个项目的制品**和 Stage 本身与条目无关——同项目的条目问的是同一个问题，
所以在一次请求内只问一遍（`ListStages` 一次顶一个项目的全部 Stage）。
50 个同项目服务的一张单，由 150 次上游调用降到 52 次。剩下的 50 次是
「这个 Stage 能收哪些制品」，每个 Stage 的答案不同，Kargo 没有批量形式。

规则：`title` ≤ 200，留空时服务端按条目生成（`服务 → 环境`、`服务 重启 @ 环境`、`服务 配置同步 @ 环境`），列表、详情和通知都显示它；`jiraTicket` 形如 `ABC-123`（自动转大写）；`reason` 4–2000 字；两者是否必填由发布策略 `jiraRequired` / `reasonRequired` 按环境决定（默认：生产类环境必填 Jira，所有环境必填原因），不必填时可为空串；`items` 1–50，服务不重复，`sequence` 1–100。
→ `ReleaseView`（状态 `confirming`）。
错误：1003、1007、3002、3007、4001、4005、4006、4008。

### `GET /api/v1/releases?status=confirming,executing&env=&service=&jira=&project=&kind=&creator=&mine=&decided=&awaiting=&since=&until=&page=1&page_size=20`
- `status` 只接受状态枚举，逗号分隔多选。
- `service` 服务名包含该文本（≤ 100）；`project` 服务目录里该项目下的服务（按当前目录解析，≤ 100）；`jira` 包含匹配。
- `kind`：`image` | `restart` | `sync`，发布单里含该类条目。
- `creator` 发起人姓名或 sub 包含该文本（≤ 100）；`mine=true` 只看自己发起的；`decided=true` 只看自己审批过（同意或拒绝）的。
- `since`/`until` 按建单时间，RFC3339 且 `since ≤ until`。
- 条件之间为「且」。→ `{ items: ReleaseView[], total, page, page_size }`

### `GET /api/v1/releases/:id?live=false`
`id` 形如 `REL-20260917-003`。→ `{ release: ReleaseView, can: { confirm, cancel, pods }, live?: ItemLive[] }`；`can` 已按条目服务的项目 / 类型判断（确认只给发起人本人）。错误：3001。
`ItemLive.supersededBy`：这个条目之后，同一服务同一环境又有别的发布单执行过，值是最新那张的 id。
这时 `live` 是那张单造成的状态，不能再拿本条目的目标去比。

### `POST /api/v1/releases/:id/confirm`
`{ digests: string[] }`（必须与发布单各条目的 digest 集合完全一致：升级取目标 digest，重启取当前运行的 digest；未知的不计入）→ `ReleaseView`。
人工建的单**只有发起人本人能确认**（十秒阅读是他的阅读）；`source = "ci"` 的单没有发起人可言（建单的是令牌），持有该环境权限的人都能确认，digest 回显照旧。
错误：1003、3001、3003、3004、3005、3006。

### `POST /api/v1/releases/:id/items/:item/rollout`
`{ action: "next" | "full" | "abort" }` → `ReleaseView`。对条目正在等待的 Argo Rollout（蓝绿或金丝雀）做决定，经 Argo CD 的资源操作执行，Tide 不直连集群。
- `next`：蓝绿切换流量；金丝雀进入下一步。对应 Argo CD 操作 `resume`。
- `full`：金丝雀跳过剩余步骤直接全量。对应 `promote-full`。
- `abort`：中止，流量回到之前的版本，条目随后记为失败。对应 `abort`。进行中未暂停时也可用。
- 权限同确认：人工建的单只有发起人本人；CI 建的单由持有该环境权限的人决定。写审计 `release.rollout`。
- 整个请求最多 20 秒，到点不再发新的操作，返回 4003，`msg` 写明哪些已执行、哪个结果未知（可能已生效）。已执行一部分或结果未知时也写审计，`detail.incomplete = true`，`detail.done` 是已执行的 Rollout，`detail.unknown` 是结果未知的那个。
- 错误：1003（不是发起人）、3001、3005（发布单或条目不在执行中）、1005（`next`、`full` 时没有在等待决定的 Rollout）、4003。

执行中的行为：
- 条目的工作负载是 Rollout 时，按 Rollout 的状态判断：已暂停为「等待切换」，终止或降级为失败，切换完成（蓝绿还要求正式 Service 已指向新版本）为成功。用 `workloadRef` 接管 Deployment 的 Rollout，镜像从被接管的 Deployment 读，该 Deployment 本身不参与判断。
- 等待切换期间不计执行超时。条目的 `pausedSince` 记录开始等待的时间；等待超过发布策略的 `switchTimeoutMinutes`（默认 1440）自动中止。开始等待和过半时各发一次 `release.awaiting_switch` 通知，多副本只发一次。等待结束后执行超时重新计时。
- 中止后（发起人点中止、批量全部中止、超时自动中止、在 Tide 之外中止都一样）流量已回到旧版本，但 git 和 Kargo 仍记着新版本。条目会再向 Kargo 晋级发布前的 Freight，把 git 改回旧版本（未开自动同步的应用由 Tide 触发同步），等工作负载回到旧版本后以失败结束，`error` 写明已放回上一版；回退晋级名记在条目的 `revertRef`，写审计 `item.revert`，执行超时从此重新计时。首次部署（没有上一版）、上一版的 Freight 已被回收、或 Kargo 在此期间已被晋级到别的版本时不回退，`error` 说明原因，需要发一次实际运行的版本来对齐。超时自动中止写审计 `release.rollout`（操作人为系统，`detail.reason` 说明超时）。
- `ItemLive.rollouts`：`[{ name, strategy: "blueGreen"|"canary", phase, message?, paused?: { since, strategy, reason?, step?, steps?, weight }, desired, updated, ready, stable?, current?, weight }]`，`weight` 为新版本流量百分比，未知为 -1。`ItemLive.deadline`：无人决定时自动中止的时间。

### `POST /api/v1/releases/:id/rollout`
`{ action: "next" | "full" | "abort", items: number[] }` → `{ release: ReleaseView, results: [{ itemId, service?, ok, error? }] }`。批量单里一次对多个等待中的条目做同一个决定。只处理 `items` 里列出、并且此刻 Tide 已记录在等待（`pausedSince` 不为空）的条目；列出但已不在等待的条目在结果里给出原因，其余照常执行。每个条目单独调用 Argo CD、单独写审计 `release.rollout`（`detail.batch = true`），一个失败不影响其他。权限同单条目接口。列出的条目都不在等待时返回 1005。整个请求最多 50 秒：到点后没轮到的条目在结果里写明没有执行，正在执行的写明结果未知；一个都没来得及执行时返回 4003。审计同单条目接口。

通知：同一张发布单里多个条目同时等待时，「等待切换」和过半提醒都只发一次，由当前编号最小的等待条目发出，消息里的条目清单把等待中的标为「等待切换」。

### `POST /api/v1/releases/:id/approve`、`POST /api/v1/releases/:id/reject`
审批一张 `approving` 状态的发布单。approve body `{ note? }`（≤ 500）；reject body `{ note }`（2–500，必填）→ `ReleaseView`。
- 发布策略 `approvals` 中第一条匹配环境的规则在**确认时**快照到发布单（`approvalRule`、`approvalExpiresAt`），之后改规则不影响已提交的单。
- 审批人按规则的 `approvers`（`user:<sub>` / `group:<组名>`，组含 SSO 组与本地组）匹配；发起人不能审批自己的单；每人每单只能表态一次。
- `any` 一人同意、`count` 至少 `minApprovals` 人同意、`all` 规则里列出的全部用户（发起人除外）同意后立即转为 `executing`；任何人拒绝即 `rejected`（终态，条目取消，释放在途锁）。
- 超过 `approvalExpiresAt` 未完成的由执行器自动取消（审计 `why: approval expired`）。审批期间发起人可以撤回（cancel）。
- `ReleaseView.canApprove`：当前查看者是否还能审批这张单。`GET /api/v1/releases?awaiting=true` 只返回当前用户可以审批的单。
- 错误：3001、3005（不在待审批状态）、3011、3012、3013、3014、1007。

### `POST /api/v1/releases/:id/cancel`
`{ reason?: string }`（≤ 500）→ `ReleaseView`。错误：1003、3001、3005。

`ReleaseView = Release & { confirmableAt?, expiresAt?, automatic, ciToken? }`，倒计时以服务端时间 `now` 计算。

阅读时间只对有需要注意内容的单生效：任一条目带提醒（「首次部署」这类纯提示除外，以后新增的提醒默认也算）、镜像升级带着未同步的配置变更、配置同步单、副本数单。只有无提醒的镜像升级和滚动重启的单，提交后立即可确认，`confirmableAt` 等于提交时间。服务端在确认时按库里的条目重新判断，确认审计 `release.confirm` 的 `detail.readRequired` 记录当时是否要求阅读。
CI 建的单：`createdBy` 是 `ci:<令牌id>`（据此区分人和 CI），`createdByName` 是上报里的 `actor`（触发流水线的人，为空时退回令牌名），`ciToken` 是令牌名。
详情里的 `changes`（按条目）`note` 取值：`firstDeploy`（没有正在运行的上一版可比）、`noBuild`、`noHistory`、`tooFar`。
`Release.source` 是 `"ui"`（默认）或 `"ci"`。`automatic` 表示**没有人放行**（CI 建的单且确认主体就是那个令牌）；
它是推断出来的，成立的前提是令牌只能打 `/ci/releases` 和 `/ci/registry`，够不到确认端点。

## CI 触发发布

流水线推完镜像通知 Tide 一次即结束，不等发布结果。设计与取舍见
[`docs/designs/ci-trigger.md`](designs/ci-trigger.md)。

### `POST /api/v1/ci/releases`

**不走会话**，用 `Authorization: Bearer <令牌>` 认证（令牌在设置 → CI 触发里创建）。
令牌只能打这个端点和下面的 `/ci/registry`。

构建**成功和失败都打这个端点**，用 `status` 区分。失败只做通知，不产生任何发布单。

成功：

```json
{ "status": "succeeded", "service": "order-api", "env": "qa",
  "digest": "sha256:…", "image": "registry.example.com/acme/order-api:1.2.3",
  "commit": "0a1b2c3", "pipeline": "https://gitlab.example.com/…/pipelines/1",
  "actor": "someone", "jiraTicket": "OPS-1", "reason": "修复下单超时" }
```

失败：

```json
{ "status": "failed", "service": "order-api", "env": "qa",
  "stage": "compile", "commit": "0a1b2c3",
  "pipeline": "https://gitlab.example.com/…/pipelines/1",
  "actor": "someone", "reason": "修复下单超时",
  "error": "portal/order.go:42: undefined: total" }
```

- 必填：`service`、`env`。`status` 省略等于 `succeeded`——**改这个接口之前写的流水线不用动**。
- `status: "succeeded"` 时 `digest` 必填，也接受 `repo@sha256:…`，服务端截出摘要。
  `status: "failed"` 时 `digest`、`image` 都不用给。
- `stage` 是出问题的那个 job（`compile` / `package` / `notify`），小写，可选但失败时建议带上：
  它能说清坏在哪一步，比「pipeline failed」有用。
- `error` 是失败那步的末尾日志，≤ 4000 字符，进通知卡片时再截到 800。
- `warning`（≤ 1000）是**构建成功但没能交接**：拿不到令牌、拿不到 digest。镜像推上去了、
  流水线是绿的，不报就没人知道。它仍算 `succeeded`，正常走 CD，同时单独发一条通知。
- `Idempotency-Key` 头可选。成功默认取 `digest`；**失败没有 digest，必须自己带**，
  建议 `<pipeline-id>-<job-name>`。同一个键只处理一次，重跑流水线是安全的。
  键的作用范围是**服务 + 环境**：同一个镜像（同一个 digest）先报 dev、再报 qa，是两次不同的上报，各自处理。返回体里的 `key` 是加了前缀的形式 `<service>/<env>/<键>`。
  例外：源码没变时重新构建会得到同一个 digest。原来那条如果是 `failed` 或 `expired`（当时 Tide 没能发出去，
  比如 Stage 还没建好、Warehouse 订阅错了地址），这次通知让它**从头再来一次**，`accepted=true`；其他状态不动，只在
  原来那条没带 `commits` 时补上。
- → `{ …intake, "accepted": bool }`。`accepted=false` 表示这是一次重复通知，返回的是原来那条。
- 成功时立刻返回，**不等制品**：Kargo 的 Warehouse 还没扫到时 intake 停在 `waiting`，
  后台每 20 秒重试，30 分钟没等到标记 `expired`。收到通知时 Tide 会让对应 Warehouse
  立刻去看一次；这一次要是没成（Kargo 忙、超时、令牌权限不够），等待期间还会**退避重试**
  （约 1、3、9、27 分钟各一次）。生成的 Warehouse `interval` 是 15 分钟，**必须短于这 30 分钟**，
  否则「漏掉通知时的兜底」永远轮不到：轮询间隔长于等待时间时，镜像明明在仓库里，intake 照样超时。之后按环境的 `ci`：`approve` 建单等人确认，
  `auto` 直接发布（该环境若配了审批规则仍走审批）。
- 失败时 intake 直接落在终态 `build_failed`，不进后台队列。**失败不校验服务有没有部署、
  环境是不是直连**——那些检查问的都是「这个镜像能不能发到这里」，而失败根本没有镜像；
  因为部署侧还没配好就把构建失败吞掉，等于让它无声无息。
- 错误：1002（没带令牌）、2030（令牌无效或已撤销）、1004（环境不存在）、3020（环境未开启 CI 发布，**失败不适用**）、4006（服务未部署到该环境，**失败不适用**）、1007。
  失败只要环境名存在就收：3020 回答的是「这个环境接不接 CI 发的版」，而失败根本没在申请发版。
  否则恰好是那些没开自动发布的环境，构建坏了反而最安静。

### `POST /api/v1/ci/registry`

镜像仓库的推送事件（Harbor 默认格式的 webhook），让开了仓库发现的环境**不等每分钟一轮**。
事件只说「仓库里到了什么」，不说发到哪个服务、要不要发，所以它**不直接建单**：Tide 让 Kargo 立刻去看，
Kargo 收了（按它自己 Warehouse 的规则）再由仓库发现照常判断、建单。之后与 `/ci/releases` 一样按环境的 `ci` 处理。

- 认证同样是 `Authorization: Bearer <令牌>`（Harbor 的 webhook 填在认证头里），但令牌**只对以它做仓库发现的环境生效**
  （环境的 `discover` 等于这个令牌，且 `ci` 不是 `off`）；没有这样的环境回 1003，任何事件类型都一样（推送事件格式不合格时先回 1007），配错了在仓库那边就能看到。
  每次读之前都重新检查：处理中途吊销令牌或关掉发现，立即停止。
- **令牌存放在镜像仓库的 webhook 配置里**：能看到这份配置（仓库的项目管理员、仓库的数据库或备份）的人，也能拿它调 `/ci/releases`，
  指定任意镜像发到任何开了 CI 的环境。为仓库**单独建一个令牌**，不给流水线用；webhook 地址用 HTTPS。
- 只处理 `type` 为 `PUSH_ARTIFACT` 的事件；其他类型回 `{ "queued": 0 }`，日志记一行（`ci registry: event ignored`），免得仓库重试。
- 读 `event_data.resources[]` 的 `digest`、`tag`、`resource_url`：1–10 个，`digest` 须为 `sha256:` 加 64 位十六进制，
  `tag` 按 OCI 规则，`resource_url` 须是镜像地址加 `:tag`；不合格回 1007。没有 tag 的（按 digest 推送）跳过。请求体 ≤ 64 KiB，
  重复的键拒收；其余字段不看。
- 校验通过即回 `{ "queued": n }`，之后在后台处理：每个副本同时处理的事件至多 16 个，超出回 429（没赶上的由仓库发现兜底）；每个事件限时 2 分钟。
- 后台对每个这样的环境，找**在跑的镜像属于同一仓库**（只比路径，不比仓库主机名）且有 Kargo Stage 的服务（从没跑过这个仓库镜像的新服务
  留给每分钟一轮），让它们的 Warehouse 立刻去看一次，然后在约 5、15、30、60、90 秒后读这些服务的 Freight，判断规则与仓库发现完全相同
  （见环境的 `discover`：每个服务只报最新一个、不是在跑的、不比它构建得早；Stage 不直接从 Warehouse 取镜像的不报）。
  某个服务的发现标记一动（新 Freight 已判断过）就不再读它；读完还没动的，交给仓库发现。
  发现还没看过的服务（没有标记：刚开启、刚部署进来）整个交给每分钟一轮，不让 Kargo 先去看——第一次看只记下当时最新的 Freight，抢在前面会把刚推的镜像算成「开启时已有的」。
  事件里的主机名、tag、digest 都不参与判断和对外请求：收不收哪个 tag 由 Kargo 决定，镜像按 Freight 里的仓库地址读。
- 同一构建的几个 tag 各来一个事件、以及每分钟一轮，可能在不同副本上同时看同一个服务：判断时按「环境/服务」加数据库咨询锁，同一时刻只有一处在判断，后来的跳过、下次再读；每个副本同时最多持 4 把。
- 由此建的单与仓库发现建的相同，审计 `ci.intake` 的 `source` 为 `registry`。
- 结果不在响应里（已经回了），看通知列表和日志（`ci registry:`）。

### `GET /api/v1/ci/intakes?status=&service=&env=&page=&page_size=`
收到的通知与结果（`releases.view`）。`service` 匹配服务名的任意一部分（不区分大小写，按字面匹配），`env` 精确匹配，可与 `status` 组合。`status` ∈ `waiting` / `released` / `failed` / `expired` / `build_failed` / `rejected` / `ready`。`ready` 只出现在 `ci=notify` 的环境：Kargo 已发现这个 digest 的版本，可以在 Tide 里选，没有建发布单。
`failed` 是 Tide 拿到镜像却没能发出去，`build_failed` 是根本没构建出东西，两者不同。
`rejected` 是上报在入库前就被拒了（环境不存在、环境没开 CI、服务未部署到该环境、该环境不直接收镜像）：
仍然留一条记录写明原因，并发「构建成功但没发出去」通知，因为流水线这边吞掉了非 2xx，没有这条记录就哪里都看不到。
拒收的错误响应 `data` 里带 `intakeId`。拒收记录不占用 digest 这个幂等键，原因修好后重跑会按新上报处理。

### `GET /api/v1/ci/tokens` · `POST /api/v1/ci/tokens` · `DELETE /api/v1/ci/tokens/:token`
令牌管理（`ci.manage` 或 `settings.manage`）。POST `{ name }` → `{ token, secret }`，**`secret` 只在这里出现一次**，
库里只存哈希。DELETE 是撤销（不删行），撤销后立刻 2030。

### `GET /api/v1/ci/snippet?env=`
生成可直接粘贴的流水线步骤（`ci.manage` 或 `settings.manage`）→ `{ env, mode, url, variable, snippet }`。
片段里**不含令牌**，令牌由 GitLab 变量提供。字段值（提交标题、服务名等）先经片段里的 shell 函数转义再拼进 JSON，
只用 POSIX `tr` / `sed`，不依赖 jq。

## 审计

### `GET /api/v1/audit?jira=&service=&env=&actor=&action=&since=&until=&page=&page_size=`

`service` 匹配三种形状：条目记录自身的 `detail.service`、批量单的 `detail.items[].service`，
以及每条发布单级记录都会写的 `detail.services`。**2026-09-21 之前的 submit / confirm / cancel /
approve / reject 记录没有 `services` 字段**，按服务检索查不到它们，按发布单号（`target`）可以。

自动放行的动作是 `release.confirm.auto`，和人工的 `release.confirm` 分开；该日期之前的自动记录
仍是 `release.confirm`，靠 `detail.auto = true` 区分。
`since`/`until` 为 RFC3339 且 `since ≤ until`；文本条件 ≤ 100 字。
→ `{ items: AuditEntry[], total, page, page_size }`

## 洞察

### `GET /api/v1/insights?from=&to=&env=&tz=`

发布过程本身的统计（`audit.view`，可见范围与审计页一致：只统计授权范围内的服务）。
`from`/`to` 为 RFC3339；省略 `to` 取当前，省略 `from` 取 90 天前，跨度最长 366 天（超出 1007）。
`tz` 是 IANA 时区名，用于按星期 / 小时分组和「同一天」的边界，默认 UTC；无法识别返回 1007。

```
{ range: { from, to },
  totals: { releases, succeeded, failed, cancelled, rejected, inFlight },
  process: {
    confirmDwell: [{ label, upper, count }],   // 确认页停留时长分布，只统计 source=ui
    confirmSeconds,                            // 当前配置的读秒，供客户端做对照
    anomalies: { withAnomaly, wentAhead, byCode: [{ code, count }] },
    approvals: { requested, approved, rejected, expired, medianSeconds, p90Seconds, selfConfirmed },
    sources: [{ source: "ui" | "ci", total, succeeded, failed }] },
  activity: {
    services: [{ service, project?, total, succeeded, failed }],   // 按条目计数，top N
    environments: [{ env, total, succeeded, failed }],
    kinds: [{ kind, total, succeeded, failed }],
    weekly: [{ weekday, hour, count }],                            // weekday 0 = 周日
    people?: [{ sub, name, token, created, confirmed, approved, rejected, failed }] },
  risk: {
    coverage: { catalog, released, untouched: string[] },
    rollbacks, repeats: [{ service, env, day, count }],
    jiraReuse: [{ jira, count }], freezeBlocked, afterHours } }
```

`activity.people` **只在调用者能看到全部环境时返回**：部分可见范围下的工作量数字会被
当成人与人之间的比较，而那个比较不成立。`token` 标记机器主体（CI 令牌，sub 为 `ci:<id>`）。

`risk.coverage` 需要服务目录，也就是需要上游可用。上游没配或连不上时**只有这一节为空**
（`catalog = released = 0`），其余照常返回 —— 发布历史不依赖上游。

设计取舍见 `docs/designs/insights.md`。

## 用户（users.manage；GET 列表与详情也允许 roles.manage，用于选择授权主体）

`UserRow = { id, sub, method, username?, name, email?, groups: string[], localGroups: string[], roles: { id, name }[], disabled, lastLoginAt?, createdAt }`
（`roles` 为直接绑定到该用户的角色）

### `GET /api/v1/users?q=&method=local|oidc&status=enabled|disabled&page=&page_size=`
`q` 匹配用户名 / 姓名 / 邮箱 / sub（≤ 100）。→ `{ items: UserRow[], total, page, page_size }`

### `POST /api/v1/users`
创建本地账号 `{ username, name, password, confirmPassword }` → `UserRow`。错误：1007、2010。

### `GET /api/v1/users/:id`
→ `{ user: UserRow, bindings: EffectiveBinding[], sessionCount }`。错误：2011。

### `PUT /api/v1/users/:id`
`{ name }` → `UserRow`。仅本地账号，SSO 返回 2017。

### `PUT /api/v1/users/:id/password`
`{ newPassword, confirmPassword }` → `null`。仅本地账号（2014）；不能用于自己（2012）。

### `PUT /api/v1/users/:id/disabled`
`{ disabled: bool }` → `null`。停用会结束其所有会话。错误：2011、2012、2013。

### `DELETE /api/v1/users/:id/sessions`
强制下线该用户所有会话 → `null`。

## 组（users.manage；GET 也允许 roles.manage）

组名规则：`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`。`group:<name>` 授权同时匹配同名 IdP 组。

### `GET /api/v1/groups`
→ `{ items: { name, description, memberCount, localCount, ssoCount, createdAt }[] }`

`memberCount` 是授权实际命中的人数：本地成员与 IdP 下发了同名组的用户的并集，两边都有的只算一次。
`localCount`、`ssoCount` 分别计数，二者之和可以大于 `memberCount`。

### `POST /api/v1/groups` · `PUT /api/v1/groups/:name` · `DELETE /api/v1/groups/:name`
POST `{ name, description }`，PUT `{ description }`（≤ 200）。删除组会删除成员关系，**不删除**指向该组名的授权（可能仍匹配 IdP 组）。错误：1007、2025、2026。

### `GET /api/v1/groups/:name/members`
→ `{ items: UserRow[] }`

包括本地成员和 IdP 下发了同名组的用户。IdP 组取自用户上次 SSO 登录时的令牌，之后在身份提供方的变更要等再次登录才反映。

### `POST /api/v1/groups/:name/members`
`{ userIds: number[] }`（1–100）→ `null`。已是成员的忽略。

### `DELETE /api/v1/groups/:name/members/:id`
→ `null`。只移除本地成员关系；只通过 IdP 组在组内的用户返回 2011，要收回请在身份提供方撤销。

## 角色与授权（roles.manage）

`Role = { id, name, description, builtin, permissions: Permission[] | ["*"], bindingCount }`
`RoleBinding = { id, roleId, roleName, subject, subjectName, envs: string[], projects: string[], types: string[], createdAt, createdBy }`
- 角色 id：`^[a-z][a-z0-9-]{1,31}$`；内置 `admin`（permissions 为 `["*"]`）、`operator`、`viewer`。
- `subject`：`*` | `user:<sub>` | `group:<name>`
- `envs`：非空，元素为 `*` | `tier:<Tier>` | 环境名；包含 `*` 时只能有这一个。
- `projects`、`types`：可为空（不限），元素 ≤ 64 字符、不含空白、不重复，含 `*` 时只能有这一个；`types` 对应服务目录 `batchDimension` 维度的取值。管理员角色不能限定项目或类型。
- 同一角色 + 主体可以有多条范围不同的授权；范围完全相同才算重复（2023）。

### `GET /api/v1/rbac/permissions`
→ `{ items: { key, name, description, scope: "global" | "env", routes: { method, path }[] }[], tiers: { key, name }[] }`

### `GET /api/v1/roles` · `POST /api/v1/roles` · `PUT /api/v1/roles/:id` · `DELETE /api/v1/roles/:id`
POST `{ id, name, description, permissions }`；PUT `{ name, description, permissions }`；`permissions` 至少 1 项、只能是已知权限点。删除角色同时删除其授权（不能删到没有可用管理员，但 admin 本就不能删）。错误：1007、2020、2021、2022。

### `GET /api/v1/role-bindings?role=&subject=`
→ `{ items: RoleBinding[] }`

### `POST /api/v1/role-bindings`
`{ roleId, subject, envs, projects?, types? }` → `RoleBinding`。`user:` 主体必须是已存在的用户。错误：1007、2020、2023。

### `PUT /api/v1/role-bindings/:id`
`{ envs, projects?, types? }` → `RoleBinding`。错误：1007、2024、2013。

### `DELETE /api/v1/role-bindings/:id`
→ `null`。不能删除自己的 admin 直接授权（2012），不能删掉最后一个可用管理员（2013）。

## 设置

| section | 权限 | 内容 |
|---|---|---|
| `upstreams` | environments.manage | `{ items: Upstream[] }` |
| `pipeline` | environments.manage | `{ provider, baseUrl, project, branch, pathPrefix?, token, bareDomain?, imageStrategy?, tagPattern? }`，生成的 Kargo 配置提交到这里。`provider` 为 `gitlab`（默认）或 `gitea`；`project` 必须是 `owner/repo`；`imageStrategy` 默认 `Lexical`、`tagPattern` 默认 `^[0-9]`（Kargo 自己的默认是 SemVer，对非语义化版本的 tag 发现不到任何镜像）。多个上游时：顶层这份服务于 `name` 指定的上游（为空即第一个上游），其余上游各一份放在 `others: [{ name, ...同上字段 }]`。同一仓库同一分支下，各份的 `pathPrefix` 不能相同或互相包含（空即仓库根目录，包含一切），否则保存时 1007 |
| `environments` | environments.manage | `{ items: Environment[] }`，顺序即显示顺序（制品来源由 Kargo Stage 决定） |
| `catalog` | environments.manage | `{ serviceLabel, envLabel, domainLabel, projectLabel, dimensions: Dimension[], batchDimension }` |
| `notify` | notifications.manage | `{ channels: Channel[], rules: NotifyRule[] }` |
| `oidc` | settings.manage | OIDC：`{ issuer, clientId, clientSecret🔒, groupsClaim, larkIdClaim?, teamsIdClaim?, scopes?: string[], redirectUrl }`。`scopes` 为空用 `openid profile email groups`，不含 `openid` 时自动补上；最多 20 个，每个不含空格、引号、反斜杠，最长 64 字符 |
| `security` | settings.manage | 登录与安全 |
| `release` | settings.manage | 发布策略 |
| `system` | settings.manage | 通用 |

- `Upstream = { name, kargoUrl, kargoToken🔒, argocdUrl, argocdToken🔒, registryUrl, registryUser, registryToken🔒, insecureTls, grafanaUrl? }`：Argo CD 必填；Kargo 地址和 token 要么都填，要么都留空。都留空的是**只读上游**：服务、健康状态、资源和 Pod 照常从 Argo CD 读，但发版、回滚、同步、重启、扩缩容、蓝绿、CI 上报、仓库发现和 `/ci/registry` 都不作用于它上面的服务（建单返回 4007）。清空 Kargo 地址保存时，已存的 Kargo token 和到期日一并丢弃；只填 token 不填地址报 `items.N.kargoUrl`。
- `Environment = { name, displayName, tier: Tier, description, upstream, promotesFrom, ci, discover? }`：`name` 规则 `^[a-z][a-z0-9-]{0,31}$`；`displayName` ≤ 32；`description` ≤ 200；`upstream` 可为空（未接入），非空时必须存在；`promotesFrom` 可为空，非空时必须是排在它前面的环境（跨站点验证来源，见候选制品 `gate`）；`ci` ∈ `off`（默认，拒绝 CI 调用）/ `notify`（只让 Kargo 立即去发现新镜像，找到后上报记为 `ready`，不建单；发布策略的 Jira、原因、封版不适用）/ `approve`（建单等人确认）/ `auto`（直接发布，该环境若配了审批规则仍走审批）；`discover` 为 CI 令牌 ID，非空即开启仓库发现：流水线通知不到 Tide 时，Tide 每分钟自己读一次该环境各服务（只限直接从 Warehouse 取镜像的 Stage）的 Freight，每个服务每轮至多把一个新镜像按收到该令牌的 CI 通知处理：开启后出现的最新一个，且不是当前在跑的、也不比它构建得早（Warehouse 重建时旧镜像会以新时间重现，这样不会回滚）；「在跑的」以本轮读到的 Stage 为准，其构建时间优先取其 Freight，读不到时才用目录里同仓库、有 digest 的在跑镜像，且仅当目录看到的就是这条 Freight 时（别的仓库的镜像如 sidecar、仓库里查不到的占位镜像都不算在跑）；构建时间仍读不到（镜像仓库不可达、限流、镜像没写构建时间）时不上报，等读到再报，日志里对每个镜像告警一次（已由流水线报过的除外）。镜像须带真实构建时间：可复现构建（构建时间固定为 1970、1980 年）的镜像防回滚不起作用。发现在单独的后台循环里跑，不耽误 CI 通知的处理；每个服务读取限时 20 秒，读取超时（含镜像标签）不建单、下轮重试，某个上游超时后本轮跳过它的其余服务；每轮约 50 秒内开始的服务做完为止，没轮到的下一轮先看。同一服务、环境、digest 已有通知（含流水线以自定义幂等键发来的）就不再建；与 `/ci/registry` 触发的读同时判断同一服务时，后来的跳过、下轮再看；开启时已有的不算；关掉或吊销令牌后再开从当时重新算起。令牌须存在且未吊销，`ci` 不能为 `off`；开启、换令牌，以及已开启时改 `ci` 或 `upstream`，需要 `ci.manage` 或 `settings.manage`；吊销令牌即停止。开启后，发布的门槛是镜像仓库的推送权限而不是 CI 令牌：能往被监视仓库推镜像就能触发发布（`auto` 直接发），镜像标签里的提交人、原因、Jira 都由推镜像的人写，未经认证。审计 `ci.intake` 的 `source` 为 `discovery`（流水线为 `pipeline`，由 `/ci/registry` 触发的为 `registry`）。镜像仓库可另配推送 webhook 指向 `/ci/registry`（认证头用同一个令牌），新镜像不用等下一轮，见该端点。构建信息取自镜像标签：`org.opencontainers.image.revision`（提交）、`org.opencontainers.image.source`（仓库）、`tide.io/pipeline`、`tide.io/actor`、`tide.io/reason`、`tide.io/jira`，不合格式的值丢弃
- `Dimension = { key, name, label, values: { value, name }[] }`：`key` 规则 `^[a-z][a-z0-9-]{0,31}$`（不能是 `q`、`domain`），`name` ≤ 16，`label` 为合法 Kubernetes label 键且各维度不重复，最多 5 个维度、每个 50 个取值。
- `Channel = { name, kind: "lark" | "teams" | "webhook" | "telegram", url🔒, secret🔒, chatId?, threadId?, enabled }`：`name` ≤ 32 唯一。`telegram` 不填 `url`（填了拒收），固定发往 Telegram Bot API：`secret` 为机器人 Token（必填，形如 `123456:ABC-xyz`），`chatId` 为数字（群组为负数）或 `@频道名`，`threadId` 为开了话题的群里的话题 ID（可省）；其余类型不能填 `chatId`、`threadId`。渠道改了类型时，原类型保存的 `url`、`secret` 不再沿用：提交打码值会被拒绝，须重新填写。
- `NotifyRule = { name, enabled, noMention?, envs: string[], events: ("release.pending" | "release.approval_requested" | "release.awaiting_switch" | "release.started" | "release.succeeded" | "release.failed" | "release.rejected" | "release.cancelled")[], channels: string[] }`（`release.pending`：CI 建了一张待确认的单；`release.awaiting_switch`：蓝绿或金丝雀在等发起人决定）。构建类事件另有 `build.failed`、`build.warning`、`build.stranded`、`build.ready`；`build.ready` 是 `ci=notify` 的环境里新版本已就绪，默认没有规则订阅
- `Security = { sessionTtlMinutes, loginWindowMinutes, captchaAfterUserFailures, captchaAfterIpFailures, lockAfterUserFailures, lockAfterIpFailures, localLoginAdminsOnly }`
- `ApprovalPolicy = { name, envs: string[], projects: string[], types: string[], approvers: string[], mode: "any" | "all" | "count", minApprovals, timeoutMinutes }`（`all` 只能指定 `user:`；`timeoutMinutes` 10–1440；`projects`、`types` 规则同授权范围，空表示不限）
  匹配发布单时取**最具体**的一条：限定了项目的优先于只限定类型的，两者都限定的最优先；同样具体时取靠前的一条。批量单同项目同类型，按第一个条目判断。
- `ReleasePolicy = { confirmReadSeconds, confirmTtlMinutes, executeTimeoutMinutes, switchTimeoutMinutes, minSoakMinutes, multiVersionJump, approvals: ApprovalPolicy[], soakEnforced: string[], versionJumpEnforced: string[], configDriftEnforced: string[], jiraBaseUrl, jiraRequired: string[], reasonRequired: string[], jiraProjects: string[], freezes: Freeze[] }`（`jiraRequired`、`reasonRequired` 为环境选择器，空数组表示都不必填；`soakEnforced`、`versionJumpEnforced` 为环境选择器，选中的环境里对应阈值不满足时建单返回 3010，其余环境只在确认清单里提醒，默认都为空；`configDriftEnforced` 同为环境选择器，见发布单 `withConfig`；`switchTimeoutMinutes` 为 60–10080，不传按 1440）
- `Freeze = { name, envs: string[], startsAt, endsAt, reason }`
- `System = { siteName, baseUrl, announcement: { enabled, level: "info" | "warning", text } }`

取值范围见 `docs/designs/admin-console.md` §7–9。🔒 字段返回打码 `••••••`，提交打码值或空串表示「不修改」。

已保存的 🔒 值只对保存时的去向有效：Kargo、Argo CD、镜像仓库的 token 对应各自的地址，流水线仓库和清单仓库的 `token` 对应 `baseUrl`，`clientSecret` 对应 `issuer`，渠道的 `secret` 对应它的 `url`。去向改了（按文本比较，只忽略首尾空白，多一个斜杠也算改），或上游的 `insecureTls` 由关改开，就要重新填写：提交打码值返回 1007，指向该字段；提交空串按没有填处理，必填的同样返回 1007。名称对不上已保存的条目时，打码值同样被拒。去向清空时，对应的值一并丢弃。测试接口和保存用同一规则，保存时在写入的事务里再判断一次。

### `GET /api/v1/settings`
→ 当前用户有权限的分区：`{ upstreams?, environments?, notify?, oidc?, security?, release?, system? }`。未保存过的分区返回默认值（`oidc`、`upstreams` 未配置时为 `null`）。

### `PUT /api/v1/settings/:section`
body 为对应结构。
- `upstreams` 保存前逐个实际调用上游验证，失败返回 4004 且不保存；被环境引用的上游不能删除（1007）。有执行中的条目在用的上游，不能删除、改名或清空 Kargo 地址（1007，字段错误的 `msg` 里有这些发布单的编号）；等它们结束，或放行、中止停在等人决定的，再保存。
错误：1003、1007（字段路径如 `items.0.kargoUrl`）、4004、5001。

### `POST /api/v1/settings/upstreams/test`
body 同 `upstreams` → `{ results: CheckResult[] }`。不保存；每次测试记一条审计 `settings.upstreams.test`，内容是上游名称和是否通过。错误：1007。

### `GET /api/v1/settings/catalog/labels`
（environments.manage）已接入环境的 Application 上出现过的 label → `{ items: { key, count, values: { value, count }[] }[] }`，按出现次数排序，每个键最多 30 个取值。错误：4001。

### `POST /api/v1/settings/notify/test`
`{ channel: Channel }`（打码值取已保存的同名渠道，规则同保存）→ `null`。错误：1007、5002。
