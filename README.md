# Qinglong AI Services

青龙面板的常驻 AI 服务：一套二进制、一份配置，既能装成 **KernelSU 模块**跑在手机上，
也能**一键部署到云服务器**。对外提供 OpenAI 兼容的 Agent 接口、7×24 的 MCP 端点，
以及一个不用装 App 就能改配置的 Web 管理页。

- 语言：Go（纯标准库 + 内嵌 WebUI，编译出静态二进制，无运行时依赖）
- 接口：`POST /v1/agent/message`、`POST /v1/agent/confirm`、`POST /mcp`（MCP Streamable HTTP）
- 模型：任意 OpenAI 兼容端点（也支持 Anthropic / OpenAI Responses 协议）
- 青龙：只走官方 OpenAPI `/open/*`，不调 CLI、不拼 shell
- 安全：写操作强制人工确认、令牌鉴权、配置 0600、JSONL 审计

## 两种部署形态

| | KernelSU 模块 | 云服务器 / Docker |
|---|---|---|
| 安装 | 刷模块 zip，管理器里点「执行」 | `deploy/install.sh` 一键装，或 `docker compose up -d` |
| 守护 | watchdog 循环（5s 探活） | systemd `Restart=always` / 容器 `restart: unless-stopped` |
| 管理页 | 管理器自带 WebUI | 进程自带，浏览器开 `:18791` |
| 页面怎么改配置 | `ksu.exec()` 跑 root 命令 | `/api/*` + `Authorization: Bearer` |
| 适用 | 手机本地、跟青龙面板同机 | 公网 7×24、给多台设备/多个客户端共用 |

两种形态共用同一份 `webroot/index.html`：页面启动时自己判断有没有 `ksu.exec()`，
有就走 shell，没有就走 HTTP API。

## 快速开始（服务器）

```bash
# 一条命令装好：二进制 + 配置 + systemd 服务
curl -fsSL https://raw.githubusercontent.com/zhengsh2822/qinglong-ai-services/main/deploy/install.sh \
  | sudo bash -s -- --token 你的访问令牌
```

装完会打印管理页地址、令牌和 MCP 端点。管理页默认只听 `127.0.0.1:18791`：

> 脚本默认从 GitHub Release 下载二进制。仓库还没发版时会自动改用源码编译（需要 go）；
> 两者都没有就按提示换 Docker 或手动放二进制。发版只需打 tag：
> `git tag v0.1.4 && git push origin v0.1.4`（CI 会产出 `agentcore-linux-amd64/arm64`）。

```bash
# 本机浏览器访问（推荐，配 SSH 隧道）
ssh -L 18791:127.0.0.1:18791 root@你的服务器
# 然后打开 http://127.0.0.1:18791
```

要直接对外就在安装时加 `--webui-bind 0.0.0.0`（必须同时有令牌），或者用 Nginx / Caddy
反代并配 `--public-url https://ai.example.com`。

常用参数：

| 参数 | 默认 | 说明 |
|---|---|---|
| `--port` | 18790 | API / MCP 端口 |
| `--bind` | 0.0.0.0 | API / MCP 监听地址 |
| `--webui-port` | 18791 | 管理页端口 |
| `--webui-bind` | 127.0.0.1 | 管理页监听地址 |
| `--token` | 自动生成 | 访问令牌（写入 `authToken`） |
| `--public-url` | 空 | 对外地址，反代时填，用来拼 MCP 端点 |
| `--prefix` | `/opt/qinglong-ai-services` | 安装目录 |
| `--version` | latest | 指定 Release 版本 |
| `--from-source` | 关 | 用源码编译（不支持的架构时用） |
| `--no-systemd` | 关 | 只放文件，不注册服务 |

卸载：`sudo bash deploy/uninstall.sh`（加 `--purge` 连配置日志一起删）。

### Docker

```bash
docker compose up -d          # 首次启动打印访问令牌
docker compose logs -f
```

`docker-compose.yml` 默认把管理页绑到宿主机回环（`127.0.0.1:18791`），只对外暴露 18790。

## 快速开始（KernelSU）

1. `./build.sh` 产出 `apk_output/ksu_agent_core_v<version>.zip`，放进手机；
2. KernelSU 管理器 → 模块 → 从本地安装；
3. **不用重启手机**：回模块页点「执行」，服务立即启动；
4. 点「WebUI」填模型 / 青龙 / MCP，保存即重启服务进程。

开发期热更新（推二进制 + 脚本 + 页面，不重装模块、不重启手机）：

```bash
bash tools/deploy.sh
```

## 管理页

同一个页面文件，两套后端（KSU `ksu.exec` / 服务器 `/api/*`），采用多页布局不再挤在一屏：

- 导航：桌面左侧边栏、手机端顶部青绿品牌栏 + 横滑标签页 + 底部固定保存条；配色**跟随系统自动深浅切换**，文案精简。
- **概览**：运行状态、PID、绑定应用与权限范围摘要、快速入口、重启与刷新。
- **应用授权**：面板地址、`clientId`/`clientSecret`（掩码显示不回显明文、眼睛切换）、「测试连接」（KSU 走 shell curl 脱敏验证，服务器走 `POST /api/qinglong/test`）；**权限范围胶囊勾选组件**（完整权限 / 只读权限 / 自定义 scope 输入与添加，只读与完整自动去重互斥）直接读写 `allowedScopes`，替代手填文本；确认有效期 `confirmTTLSeconds`、`run_task` 免确认开关。
- **模型设置**：Base URL（服务商预设）、Key、协议、模型名（一键拉取列表）、Temperature、`maxRounds`、默认路由手册开关。
- **MCP 接入**：监听地址与访问令牌、MCP 开关/路径/独立令牌、端点复制、19 种客户端配置片段生成与复制。
- **QQ 机器人**：开关、AppID、AppSecret 与文本编号确认说明。
- **日志审计**：运行日志查看与脱敏审计 JSONL **表格化展示**（时间、渠道、工具/路径、决策标签）并支持关键词筛选。

保存配置后进程会主动退出，由守护方拉起（systemd / watchdog / 容器），
配置里页面不认识的字段（`skill`、`dns`、扩展项）会原样保留，不会被覆盖掉。

## 配置

默认 `/opt/qinglong-ai-services/config.json`（服务器）或 `/data/adb/agentcore/config.json`（KSU），权限 0600：

```json
{
  "listen": "0.0.0.0:18790",
  "authToken": "访问令牌",
  "llm": {
    "baseUrl": "https://your-api-host/v1",
    "apiKey": "your-api-key",
    "model": "your-model-name"
  },
  "qinglong": {
    "baseUrl": "http://127.0.0.1:5700",
    "token": "",
    "clientId": "",
    "clientSecret": "",
    "allowedScopes": [],
    "confirmTTLSeconds": 300,
    "autoApproveChannels": [],
    "autoApproveTools": [],
    "allowHighRiskAutoApprove": false
  },
  "qqbot": { "enabled": false, "appId": "", "appSecret": "" },
  "mcp": { "enabled": true, "path": "/mcp", "token": "" },
  "webui": {
    "enabled": true,
    "listen": "127.0.0.1:18791",
    "token": "",
    "publicUrl": ""
  },
  "maxRounds": 4,
  "auditRetentionDays": 10
}
```

| 字段 | 说明 |
|---|---|
| `listen` | API / MCP 监听地址；对外必须同时配 `authToken` |
| `authToken` | 全局访问令牌；为空时只接受本机回环 |
| `llm.protocol` | `openai_chat`（默认）/ `anthropic` / `openai_responses` |
| `llm.temperature` | 省略或 `null` 时不传（部分思考模型不接受自定义值） |
| `qinglong.clientId` / `clientSecret` | **青龙 OpenAPI 应用凭据（绑定后业务工具走 `/open/*` 应用 token）**；落盘 `config.json` 权限 `0600` |
| `qinglong.baseUrl` / `panelBaseUrl` | 面板根地址（自动去尾部 `/`），两者等价，`panelBaseUrl` 优先 |
| `qinglong.allowedScopes` | 本地允许 scopes 上限（可选，默认空 = 跟随应用自身 scopes）；如 `["envs","crons","dashboard"]` 或 `"envs:read"`（只读），**只能收窄不能放宽** |
| `qinglong.confirmTTLSeconds` | 待确认操作有效期（秒），默认 `300`（5 分钟），范围 30~3600 |
| `qinglong.autoApproveChannels` / `autoApproveTools` | 免确认渠道/工具白名单，**默认全空（最严）**。即便开启，`envs`/`configs`/`system` 写操作仍需确认，除非再开 `allowHighRiskAutoApprove`（**高危，不建议开启**，见下方安全说明） |
| `qinglong.token` | 兼容保留的静态 token：**仅用于未绑定应用凭据时的只读 GET 查询**；任何写工具都不会使用它 |
| `auditRetentionDays` | 审计日志按天滚动保留天数，默认 `10`（建议 7~14） |
| `mcp.enabled` / `path` / `token` | MCP 端点开关、路径（自动归一化）、独立令牌 |
| `webui.enabled` | 是否由进程自带管理页；KSU 模块用管理器页面，保持 `false` |
| `webui.listen` | 管理页监听地址，默认 `127.0.0.1:18791` |
| `webui.token` | 管理页独立令牌；空则沿用 `authToken` |
| `webui.publicUrl` | 对外地址，反代时必填，用于拼 MCP 端点 |

## MCP 接入

Core 常驻，App 退出后 MCP 端点仍可用 —— Cursor / Claude Code / Cherry Studio 的长期接入走这里。

管理页选中客户端后直接复制片段，例如：

```json
{
  "mcpServers": {
    "qinglong_core": {
      "type": "http",
      "url": "https://ai.example.com/mcp",
      "headers": { "Authorization": "Bearer 你的令牌" }
    }
  }
}
```

客户端**必须**带 `Authorization: Bearer <令牌>`：
配了 `mcp.token` 就只认它，否则认 `authToken`；都没配时只允许本机访问
（跨设备连会拿到 401/403，容易被误判成"连不上"）。

协议行为：`POST /mcp` 无状态 JSON-RPC；`initialize` 回显客户端 `protocolVersion`；
通知返回 202；`GET` 返回 405 让客户端降级；`DELETE` 200 结束会话；CORS 放开。

## 绑定 OpenAPI 应用（重要：Core 权限模型）

**权限边界一句话说清**：App 内「AI 设置 → 应用授权 scopes」**只作用于 App 内置档与 App 本地 MCP**，不会发送给远程 Core。
Core 的权限由 **Core 自己绑定的青龙 OpenAPI 应用 scopes** 硬控制，再叠加 Core 本地的「写操作 100% 人工确认」与路由/参数预检。

- Core **只走 `/open/*` + OpenAPI 应用 token**，绝不使用管理员密码登录会话或静态 token 绕过 scope 写面板。
- 老配置升级后若没有 `clientId`/`clientSecret`：Core 正常启动不崩溃；**写工具一律拒绝执行**并提示先绑定应用，绝不静默回退到管理员/静态 token 写库。只读查询若显式配了兼容 `qinglong.token` 仍可保留使用。
- `clientSecret` 落盘文件权限为 `0600`；所有只读配置查询接口与 WebUI 回显一律返回脱敏掩码（`****尾4位`）与 `clientSecretConfigured` 布尔值，**绝不回显明文**。保存配置时 `clientSecret` 留空或保持掩码，服务端自动保留磁盘原值，不会被覆盖成掩码。

### 在青龙面板创建应用并授权 scopes

1. 打开青龙面板 → **系统设置 / 应用管理** → 新建应用（例如命名 `agent-core`）。
2. 按最小权限勾选 scopes：
   - 只读问答/查日志：`crons`、`dashboard`、`logs`、`scripts`、`system` 等对应读取权限；
   - 需要改环境变量：必须额外勾选 **`envs`（含写权限）**；
   - 需要改定时任务：勾选 **`crons`**；
   - 需要运行/停止任务：勾选 `crons` 对应权限。
3. 保存后复制该应用的 **`client_id` 和 `client_secret`**。

> 若应用只有 `envs` 只读权限而尝试改环境变量，面板会返回 HTTP 401 `{"code":401,"message":"暂无权限"}`。
> Core 会准确区分「scope 不足」与「token 过期」：**scope 不足绝不重登刷新、不重试**，直接向 App 返回单个 `type:"error"` 事件：
> `应用缺少 envs 写权限，请到青龙应用管理开启……`。只有真正的 token 失效（401 且不含「暂无权限」）才会单 flight 刷新 token 并重试一次。

### 三种绑定方式

1. **WebUI 管理页**：打开模块 WebUI（或服务器管理页 `:18791`）→「青龙面板 · OpenAPI 应用绑定」卡片，填面板地址、`Client ID`、`Client Secret`（以及可选 `allowedScopes`、确认有效期），点「保存并重启」。
2. **直接改配置文件**（`/data/adb/agentcore/config.json` 或安装目录下 `config.json`，权限 `0600`）：填好 `qinglong.clientId` / `qinglong.clientSecret` 后重启服务。
3. **本地管理接口**（走主端口 `18790` 的 `authToken` 鉴权；也可用于本机回环脚本化配置）：

```bash
# 查询绑定状态（不回显明文 clientSecret）
curl -s -H "Authorization: Bearer <authToken>" http://127.0.0.1:18790/v1/agent/openapi/binding

# 绑定 / 更新应用（clientSecret 留空或掩码则保留原值；保存 0600 并立即热生效，无需重启进程）
curl -s -X POST http://127.0.0.1:18790/v1/agent/openapi/binding \
  -H "Authorization: Bearer <authToken>" -H "Content-Type: application/json" \
  -d '{"panelBaseUrl":"http://127.0.0.1:5700","clientId":"你的client_id","clientSecret":"你的client_secret","allowedScopes":[]}'
```

KSU 环境也可用二进制子命令通过管道传 secret（避免出现在 `ps` 命令行里）：

```bash
echo '{"clientId":"xxx","clientSecret":"yyy"}' | /data/adb/modules/ksu_agent_core/bin/agentcore -patch-openapi -config /data/adb/agentcore/config.json
# 脱敏查看配置（KSU WebUI 内部即用此方式）：
/data/adb/modules/ksu_agent_core/bin/agentcore -print-config-safe -config /data/adb/agentcore/config.json
```

## 写确认、防篡改与回读规则

- `open_api` 参数固定为 `method/path/query/body`（`path` 不带 `/open` 前缀；`body` 必须是 JSON 对象，不能是字符串化 JSON 或数组）。
  - 批量 ID 端点（如 `DELETE envs`、`PUT envs/disable`、`PUT crons/run` 等）传对象 `{"ids":[1,2]}` 或 `{"id":1}`，Core 会按面板真实端点契约自动转换为数组格式发送。
  - 对象数组 body 端点（青龙 2.25+ 的 `POST envs`、以及 `POST dependencies`）：模型传普通 JSON 对象 `{"name":...,"value":"字符串值"}` 或批量 `{"items":[{...},{...}]}`，Core 自动转换为面板要求的对象数组 `[{...}]` 发送。
  - 面板返回参数校验失败时，Core 不仅识别 HTTP 状态与 `code`/`statusCode`（业务失败即使 HTTP 200 也判失败），还会提取 `validation` 里的具体字段错误（如 `"value" is required`）一并返回，不再只有一句笼统的 `Validation failed`。
  - 修改 `crons`（`PUT crons` 带 `id`）和 `envs`（`PUT envs` 带 `id`）时，Core 在冻结确认卡前会只读查出原任务/变量的 `command`、`name`、`value` 等必填原字段做快照合并（按资源精确只补 Joi 允许的字段，不覆盖用户要改的字段），**根治「修改定时/备注报缺少 command 或 value」**。注意青龙 2.25+ 的 `PUT envs` 只接受 `id/name/value/remarks`（**不允许 `status`**）；环境变量启停请走 `PUT envs/enable` 或 `PUT envs/disable`（body 传 `{"ids":[id]}`），若误在 `PUT envs` 传 `status` 会在预检阶段直接引导模型改用启停路由，不弹确认卡、不发请求。
- 路由白名单：根资源仅限 `crons, subscriptions, apps, envs, configs, scripts, dependencies, system, dashboard, logs, user, auth, health`。
- 黑名单（命中直接返回「该接口不允许 AI 调用」，**绝不向面板发请求**）：
  - 规范强制：`system/auth/reset`、`system/command-run`、`system/data/import`、`system/data/export`、`system/config/global-ssh-key`、`user/init`、`user/two-factor/deactivate`；
  - 同类高危同步收口：`system/command-stop`、`system/update`、`system/update-check`、`system/reload`、`update/reload`、`update/system`、`update/data`、`crons/import`（注意：它在后端虽是 GET 但会真实导入任务，属于写副作用）、`user/login`、`user/logout`、`apps/:id/reset-secret`。
- 写请求参数预检在生成确认卡**之前**完成：非法参数直接以清晰错误反馈模型纠正（不建 pending、不弹卡、不发请求）；只知道变量名不知道 `id` 或匹配到多个同名变量时，先只读列出 `candidates` 让用户指明。
- 服务端 pending 表（持久化 `pending.json`，权限 `0600`）：
  - 默认 5 分钟过期；过期返回 `message`「该确认已过期，请重新发起操作」，绝不执行；
  - 原子一次性消费：取消后再批准不执行；批准后双击/重试/网络重发只执行一次，后续返回「该操作已处理，请勿重复提交」及上次结果摘要；
  - 防参数篡改：`/confirm` 只取 `action.id` 查服务端冻结的 `toolName` 与 `arguments` 执行，完全忽略客户端回传的 `arguments`/`toolName`/`summary`；
  - 同会话同参数重复发起会复用同一个未处理 pending；服务重启时未处理 pending 保守作废并要求重新发起（持久化记录本身含执行参数，故权限 `0600`）。
- **真实性校验与回读**：只有面板 HTTP 2xx **且**业务 JSON `code == 200` 才判接口成功（HTTP 200 但 `code != 200` 会原样带出青龙 `message` 作为失败原因）；修改 `envs`/`crons` 成功后自动只读回查核对落库字段并生成中文结果（不一致时如实说明「接口返回成功，但回查发现字段未按预期变化」，绝不编造已生效）。

### 多渠道确认（App / QQ / MCP 统一闭环）

- **App（HTTP）**：`type:"needConfirmation"` 且带完整非空 `pending{id, toolName, arguments, summary}`，App 直接弹出「确认 / 取消」卡片。`/v1/agent/confirm` 同步执行完并拿到真实结果后才返回，`events` 数组**严格长度 1**（成功 `message`、失败 `error`、取消/过期/重复均为 `message` 且 `text` 非空）。
- **QQ 机器人**：文本编号确认模式。写操作会回复脱敏 `summary` 与编号，如：
  `回复「确认 K7M2」执行 /「取消 K7M2」放弃（5 分钟内有效），也可直接回复「确认」处理最近一笔。`
  确认与取消走的都是与 `/v1/agent/confirm` 完全相同的服务端冻结参数 + 幂等消费 + 权限校验 + 审计函数。
- **MCP 客户端**：`tools/call` 调用写工具默认**不会执行**，而是创建服务端冻结 pending 并返回动作 ID 与说明。MCP 专用工具 `confirm_action`（参数 `actionId`、`approved`）与 `list_pending` 供客户端完成人工确认；`confirm_action` **不会**暴露给 Core 内部 LLM 当业务工具，防止模型自己调用绕过用户。
- **渠道隔离与 sessionId**：App、QQ、MCP 内部 session key 分别带 `app:`、`qq:`、`mcp:` 前缀，上下文互不污染。请求体 `sessionId` 为空字符串时按新会话处理并在响应顶层返回新生成的 `sessionId`；非空时原样返回。渠道可通过请求头 `X-Agent-Channel` 或请求体可选 `channel` 标识（默认 `app`）。请求可选字段 `scopes`（字符串数组）可接收用于本地工具可见性/参数预过滤，但**只能收窄权限，绝不放宽** Core 本地 `allowedScopes` 与绑定应用自身 scopes。

## 脱敏审计日志（谁、何时、改了什么）

- 文件位置（JSON Lines，按天滚动，权限 `0600`）：
  - KSU 模块：`/data/adb/agentcore/audit-YYYY-MM-DD.jsonl`（`audit.jsonl` 为指向当天文件的软链，不支持软链的环境为当天副本）；
  - 服务器：`audit` 参数所在目录下的 `audit-YYYY-MM-DD.jsonl`（默认与 `config.json` 同目录，如 `/opt/qinglong-ai-services/`）。
- 默认保留 10 天（`auditRetentionDays` 可配），超期滚动文件自动清理。
- 每条记录包含：`ts`（ISO8601 时间戳）、`channel`（`app`/`qq`/`mcp`）、脱敏后的 `sessionId`、`actionId`、`toolName`、`method`、`path`、脱敏参数 `params`、决策 `decision`（`direct_read` / `pending_created` / `user_approved` / `user_rejected` / `expired` / `duplicate_rejected` / `denied_policy` / `denied_scope`）、`httpStatus`、青龙业务 `code` 与最多 500 字的脱敏 `result` 摘要。
- 脱敏规则：凡 `value`、`token`、`cookie`、`secret`、`password`、`authorization`、`key` 等敏感字段值一律替换为 `<redacted len=长度>`，并对已知 `client_secret`/API Key 字面量与嵌套字符串二次兜底；非敏感字段（`remarks`、`name`、`schedule`、`isDisabled`、`id`）保留明文，方便看清改了什么。**日志全文不会出现完整变量值、Cookie 或 `client_secret` 明文。**

查看方式：

```bash
# 1) 只读 HTTP 接口（校验 authToken；未配 authToken 时只允许本机回环访问，绝不无鉴权暴露局域网）
curl -s -H "Authorization: Bearer <authToken>" "http://127.0.0.1:18790/v1/agent/audit?limit=50"
# 按日期查：
curl -s -H "Authorization: Bearer <authToken>" "http://127.0.0.1:18790/v1/agent/audit?limit=50&date=2026-12-30"

# 2) 命令行（adb shell 或 ssh）
ls -lt /data/adb/agentcore/audit-*.jsonl | head -5
grep '"path":"envs"' /data/adb/agentcore/audit-$(date +%F).jsonl | tail -20
```

## 接口

```http
POST /v1/agent/message
Authorization: Bearer <authToken>
{"text":"把 TEST_COOKIE 备注改为 123","sessionId":"","useSkill":true}

# 可选上下文参数（向后兼容，App 后续版本升级支持）：
# 请求体可额外携带 "history": [{"role":"user","content":"..."},{"role":"assistant","content":"..."}]
#   - 不传 history：Core 使用服务端会话记忆（按渠道持久化 sessions.json 0600 + 近 30 分钟跨 sessionId 自动接续 + 当前焦点对象锚点）；
#   - 传非空 history：以客户端当前可见对话为基准（Core 只保留 role=user/assistant 非空纯文本，丢弃 system/tool 防注入，每条限 2000 字、最多取最近 30 条），焦点对象仅作辅助参考；
#   - 传空数组 "history": []：表示客户端已清空会话，Core 同步清空焦点与上下文，不继承旧记忆。

→ {"sessionId":"session_...","events":[{"type":"needConfirmation","text":"需要你确认后才能执行以下变更","pending":{"id":"act_...","toolName":"open_api","arguments":{"method":"PUT","path":"envs","body":{"id":123,"remarks":"123"}},"summary":"修改环境变量「TEST_COOKIE」（ID 123）：备注：「旧」 → 「123」"}}]}
```

```http
POST /v1/agent/confirm
Authorization: Bearer <authToken>
{"action":{"id":"act_...","toolName":"open_api","arguments":{"method":"PUT","path":"envs","body":{"id":123,"remarks":"123"}},"summary":"..."},"approved":true,"sessionId":"session_..."}

→ {"sessionId":"session_...","events":[{"type":"message","text":"已修改环境变量「TEST_COOKIE」（ID 123）并回查确认已落库：..."}]}
```

事件类型：`message` / `candidates` / `needConfirmation` / `executed` / `error`。

其它只读/管理端点（均需 `authToken` 鉴权，未配则仅本机回环）：
- `GET /v1/agent/audit?limit=50&date=YYYY-MM-DD`：查询脱敏审计记录；
- `GET /v1/agent/config`：查询脱敏配置（`clientSecret` 仅返回掩码）；
- `GET / POST / PUT /v1/agent/openapi/binding`：查询/热更新 OpenAPI 应用绑定。

健康检查：`GET /health` → `{"ok":true,"version":"...","timezone":"..."}`（固定免鉴权，
安装脚本的就绪检查、systemd/容器探针、反代健康检查都裸打它）。

## 反向代理 / HTTPS

令牌是明文 Bearer，跨机器访问必须走 HTTPS。服务对反代是透明的：按
`X-Forwarded-Proto` / `X-Forwarded-Host` 推导对外地址，不需要额外开关。
MCP 是单次 JSON-RPC（不开 SSE），QQ bot 是出站连接——**反代不用配 WebSocket / SSE**。

| 端口 | 内容 | 建议 |
|---|---|---|
| 18790 | `/health`、`/v1/agent/*`、`/mcp` | 暴露给客户端 |
| 18791 | 管理页 + `/api/*` | 能不上公网就不上（SSH 隧道 / 内网白名单） |

单域名按路径分流即可。安装时就把两个端口收回环，并填好对外地址：

```bash
curl -fsSL https://raw.githubusercontent.com/zhengsh2822/qinglong-ai-services/main/deploy/install.sh \
  | sudo bash -s -- \
      --token 全局令牌 \
      --bind 127.0.0.1 \
      --webui-bind 127.0.0.1 \
      --public-url https://ai.example.com
```

> 反代不在 443 标准端口时（如 `https://host:8443`），**必须**填 `--public-url`
> 或在管理页填 `webui.publicUrl`。否则按 Host 端口推导会把 MCP 端点落到 18790，客户端连错。

### Caddy

公网域名（80/443 可达时自动签 Let's Encrypt）：

```caddyfile
ai.example.com {
	handle /api/*  { reverse_proxy 127.0.0.1:18791 }
	handle /health { reverse_proxy 127.0.0.1:18790 }
	handle /v1/*   { reverse_proxy 127.0.0.1:18790 }
	handle /mcp    { reverse_proxy 127.0.0.1:18790 }
	handle         { reverse_proxy 127.0.0.1:18791 }
}
```

局域网自签（域名或 IP 都行）：

```caddyfile
{
	# 不往系统信任库装根证书，改由你分发 root.crt
	skip_install_trust
}

https://192.168.1.10 {
	tls internal

	handle /api/*  { reverse_proxy 127.0.0.1:18791 }
	handle /health { reverse_proxy 127.0.0.1:18790 }
	handle /v1/*   { reverse_proxy 127.0.0.1:18790 }
	handle /mcp    { reverse_proxy 127.0.0.1:18790 }
	handle         { reverse_proxy 127.0.0.1:18791 }
}
```

根证书位置：Linux `/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt`，
Windows `%APPDATA%\Caddy\pki\authorities\local\root.crt`。装到客户端信任库才无警告。

### Nginx

```nginx
server {
    listen 443 ssl http2;
    server_name ai.example.com;

    ssl_certificate     /etc/letsencrypt/live/ai.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/ai.example.com/privkey.pem;

    client_max_body_size 1m;
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host  $host;
    proxy_set_header X-Real-IP         $remote_addr;

    location = /health { proxy_pass http://127.0.0.1:18790; }
    location /mcp      { proxy_pass http://127.0.0.1:18790; }

    location /v1/ {
        proxy_pass http://127.0.0.1:18790;
        # 同步等模型回答，默认 60s 会被掐断
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
    }

    location /api/ { proxy_pass http://127.0.0.1:18791; }
    location /     { proxy_pass http://127.0.0.1:18791; }
}

server {
    listen 80;
    server_name ai.example.com;
    return 301 https://$host$request_uri;
}
```

局域网没域名用自签，客户端导入 `ai.crt`：

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
  -keyout ai.key -out ai.crt -subj "/CN=ai.lan" \
  -addext "subjectAltName=DNS:ai.lan,IP:192.168.1.10"
```

### 加固与自检

- 三个令牌分开：`authToken`（API）、`mcp.token`（给 Cursor / Claude Code）、`webui.token`（管理页）。
- 管理页不想公开：`location /` 加 `allow 192.168.0.0/16; deny all;`，或只走 SSH 隧道。
- 防刷模型额度：给 `/v1/agent/message` 加 `limit_req`。

```bash
curl -fsS https://ai.example.com/health                                      # 200
curl -s -o /dev/null -w '%{http_code}\n' https://ai.example.com/api/status    # 401
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer 全局令牌" \
     https://ai.example.com/api/status                                        # 200
curl -s -X POST https://ai.example.com/mcp \
  -H "Authorization: Bearer MCP令牌" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}'
```

客户端填的 MCP 地址就是 `https://ai.example.com/mcp` +
`Authorization: Bearer <mcp.token>`。

## 安全

- 默认只监听回环；对外必须设 `authToken`，否则非本机请求直接 403。
- `/health` 固定免鉴权（只回 ok/版本/时区），其余接口和 `/mcp` 都要令牌。
- 管理页 `/api/*` 需要 `authToken` 或 `webui.token`；页面本身是静态 HTML，不含密钥；`/api/config` 与主端口配置接口均不回显明文 `clientSecret`。
- `open_api` 写操作（非 GET）与 `run_task` / `stop_task` 默认 100% 人工确认；QQ 与 MCP 同样默认强制确认。
- **免确认高危警告**：`autoApproveChannels` / `autoApproveTools` 默认全空；即使显式配置，`envs`、`configs`、`system` 的写操作仍强制确认，除非再开 `allowHighRiskAutoApprove: true`。一旦打开该二次开关，绑定应用若拥有 `envs` 写权限，对应渠道/工具将可**无需人工确认直接修改环境变量值、面板配置或系统参数**，风险极高，仅在完全隔离的可信自动化环境才考虑开启，并务必用 `allowedScopes` 进一步收窄。
- 工具结果与审计日志经统一脱敏规则处理（`value` / `token` / `cookie` 等字段打码为 `<redacted len=N>`）后才交给模型或落盘。
- 审计：按天滚动 `audit-YYYY-MM-DD.jsonl`（默认保留 10 天，0600），可通过 `GET /v1/agent/audit?limit=50` 鉴权查询。
- 管理页只经 HTTP、别直接暴露到公网裸端口；要么 SSH 隧道，要么反代加 HTTPS（见「反向代理 / HTTPS」）。

## 构建与开发

```bash
./build.sh
# KSU 模块 : ../apk_output/ksu_agent_core_v<version>.zip
# 服务器版 : dist/agentcore-linux-amd64
# 服务器版 : dist/agentcore-linux-arm64
```

构建会先把 `webroot/index.html` 同步到 `src/internal/webui/`（内嵌进二进制），
所以改了页面记得跑一次 `build.sh`；服务器上也可以只替换 `<prefix>/webroot/index.html`
让管理页立即更新，不必重编。

测试：

```bash
cd src && go test ./...
```

## 目录

```
.
├── module.prop              # KSU 模块元数据（id 保持 ksu_agent_core，升级用）
├── customize.sh             # KSU 安装：权限 + 数据目录
├── run.sh / service.sh      # KSU 启动与 watchdog 守护
├── boot-completed.sh        # 开机完成再确认
├── uninstall.sh             # KSU 卸载：只停进程，保留配置审计
├── default-config.json      # KSU 首次启动的配置模板
├── src/                     # Go 源码（main / agent / mcp / webui / qinglong / qqbot）
├── webroot/index.html       # 唯一的管理页源文件（KSU 与服务器共用）
├── deploy/
│   ├── install.sh           # 服务器一键安装
│   ├── uninstall.sh         # 服务器卸载
│   └── docker-entrypoint.sh # 容器入口（首启生成配置）
├── tools/deploy.sh          # KSU 热更新（推二进制 + 页面并重启）
├── Dockerfile
├── docker-compose.yml
└── build.sh
```

## 与 App 对接

App →「我的 → 高级功能 → AI 助手 → 设置」：

- 后端档位：**远程服务**
- 服务地址：`http://127.0.0.1:18790`（同机走回环）或服务器地址
- 访问令牌：与 `authToken` 一致

App 按同一套事件协议渲染消息、候选与确认卡片，写操作必须确认后才执行。
