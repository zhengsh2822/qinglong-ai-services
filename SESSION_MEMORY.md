# SESSION_MEMORY

## 2026-12-14 模块服务停止 + WebUI「保存并重启」失效

### 用户诉求
「模块怎么运行不了了，点击保存并重启按钮也无效」

### 现象与证据
- 设备 `<已脱敏>`：`pidof agentcore` 为空，`/data/adb/agentcore/stdout.log` 最后一条停在 18:14:37。
- `watchdog.log` 最后一行也停在 18:14（mtime），`watchdog.pid` 记录 7629 已死。
- 23:08 用户点「保存并重启」：config.json 确实被改写（mtime 23:08），说明 WebUI/ksu.exec 正常，
  但 kill 之后没有任何进程被拉起 → 页面显示未运行。

### 根因
1. service.sh 起的守护循环（setsid sh -c while…）被系统回收了，之后没人重建。
   而 `pidof agentcore` 一直为真，所以 watchdog 死掉这件事没有任何人发现。
2. WebUI 的 KSU 保存/重启分支只做 `kill $(pidof agentcore)` + `sleep 1`，完全依赖 watchdog 轮询；
   watchdog 不在 → 按钮等于只杀不启，表现为「无效」。
3. 页面保存后只 `setTimeout(refresh, 1500)` 刷一次，看到「未运行」也没有重试与明确提示。

### 修改文件
- `service.sh`：可重入；pidfile 由守护循环自身 `echo $$` 写入（不再用 `$!` 记录 setsid 的 pid）；
  守护循环缺失就补起；随后**立即** `setsid run.sh` 拉起服务，不等 5 秒轮询。
- `action.sh`：kill 后轮询等旧进程真正退出（必要时 kill -9），再调 service.sh，最多等 10 秒。
- `webroot/index.html`（同步 `src/internal/webui/index.html`）：
  - 新增 `MODULE_DIR = /data/adb/modules/ksu_agent_core` 与 `ksuRestart()`，
    重启改为执行模块自带 `action.sh`（回退：kill + service.sh）。
  - `ksuBackend.saveConfig()` / `restart()` 统一走 `ksuRestart()`。
  - `save()` 改为轮询探活（KSU 10×1.2s / 服务器 6×0.8s），区分「已重启 / 未启动」并提示看日志或执行模块 Action。

### 验证（真机）
- 场景 A：kill -9 守护循环 + agentcore → `sh action.sh` → 服务起来（pid 9012），watchdog 重建（8999），pidfile=8999。
- 场景 B：服务在跑时再执行 action.sh → 旧 9012 换新 9089，守护循环仍单实例。
- 端口 18790 正常监听，qqbot 已连接；`go vet` / `go test ./...` 通过。
- 页面内联 JS 用 node 做语法检查通过。

### 构建与部署
- `bin/agentcore`（android/arm64）、`dist/agentcore-linux-amd64`、`dist/agentcore-linux-arm64`。
- 模块包：`apk_output/ksu_agent_core_v0.1.5.zip`，走 `ksud module install` 安装才算真正落盘；
  直接覆盖 `/data/adb/modules/<id>` 只用于当次调试，重启会被 KernelSU 回滚（见 tools/deploy.sh 注释）。

### 经验
- KSU 模块的常驻服务不能只靠一次性 shell watchdog：任何一次「重启」入口都必须自带
  「重建守护 + 立即拉起」，否则用户点按钮就是只杀不启。
- pidfile 必须记录守护循环自身 pid（循环第一行写 `$$`），否则 setsid 分叉后存活判断失真。

## 2026-12-14 推送 GitHub 备份（凭据踩坑）

- SSH 方式 `git@github.com` 报 `Permission denied (publickey)`：`~/.ssh/id_ed25519` 不被该账号接受，
  本机 PATH 里甚至没有 ssh（git 用的是 Git for Windows 自带 ssh）。
- 本机已登录 GitHub CLI：`gh auth status` → zhengsh2822，keyring 存储，scopes 含 repo。
- 处理：`gh auth setup-git` 写入 credential helper，remote 改为 https 后 push 成功；
  现 remote = `https://github.com/zhengsh2822/qinglong-ai-services.git`。
- 本次推送提交：`71fe47c feat(0.1.5): 模型列表接口 + 服务自恢复（post-fs-data 保底 / watchdog 僵尸检测 / WebUI 保存重启轮询）`。

## 2026-12-15 更新 GitHub Releases（v0.1.5）

### 前置修复
- 主线最近两次 ci 失败，原因是 `gofmt -l` 列出 `models.go` / `models_test.go`（CI 有格式门禁）。
- `gofmt -w` 修正后提交 `8b46f94`，go vet / go test 通过，ci 转绿。

### 发布流程（沿用项目既有 CI，不手工传附件）
- `release.yml` 由 tag `v*` 触发：测 → `bash build.sh`（QAS_OUT_DIR=workspace）→ softprops 发布。
- 执行：`git tag -a v0.1.5 -m "..."` + `git push origin v0.1.5` → run 49329702103 成功。
- Release v0.1.5（Latest）附件：
  - `ksu_agent_core_v0.1.5.zip`（2,858,219）
  - `agentcore-linux-amd64`（7,098,520）
  - `agentcore-linux-arm64`（6,815,896）

### 设备侧
- 手机重启后 agentcore 自启正常（pid 1405），但 **KernelSU 的 su 已不可用**：
  `/system/bin/su` 不存在、`/data/adb/ksu/bin/su` 对 shell 无权限、`adb root` 报 production builds。
- 因此本次无法把 release zip 装进设备（不能 ksud install），按规则跳过，未做任何删除动作。
- 待用户在管理器侧确认 root 状态后，再 `ksud module install` 该 zip 固化。



## 2026-12-14 Go vs Rust 选型评估（结论：保持 Go，不迁移）

### 用户诉求
「全面检查这个模块看是否适合用 Rust」

### 评估依据
- 代码规模 3913 行 Go（生产约 3400 + 测试 499），仅 1 个第三方依赖 gorilla/websocket。
- 角色：LLM 三协议网关（OpenAI Chat / Responses / Anthropic）+ 青龙 OpenAPI 工具层
  + 人工确认状态机 + MCP Streamable HTTP 端点 + QQ 官方 WebSocket 机器人 + 内嵌管理页。
- 负载为纯 I/O 等待，无 CPU 密集路径；主体是动态 JSON 透传（map[string]any + 类型断言，
  兼容 data / data.data / 裸数组等多种返回形态）。
- 一份代码出三种产物：KSU android/arm64、linux amd64、linux arm64（Docker / systemd 复用）。

### 决策
**保持 Go，不做 Rust 迁移。** 理由：
1. Rust 的优势（零 GC、低内存、高频数据处理）在这个 I/O 等待型网关上没有发挥空间。
2. 动态 JSON 透传用 any 远比 serde_json::Value 简洁，Rust 版预计代码量膨胀 30~50%。
3. 依赖面从 1 个第三方库膨胀到 8~10 个 crate；三目标交叉编译与 CI 需重写。
4. 行为兼容细节密集（MCP 通知回 202 / GET 405 降级 / 版本回显、配置两层深合并 + 原子写、
   tailFile 只读尾部 64KB、敏感字段脱敏正则、日志尾部截断、QQ @ 清洗、纯文本化），
   这些是实战踩出来的，重写风险高于收益。
5. 收益量化不划算：二进制 6.8MB → 约 3~4.5MB，RSS 12~25MB → 约 5~8MB，空闲 CPU 无差异。

### 迁移会作废的既有成本（已在 Go 侧踩平）
- dns.go 自定义 Resolver（公共 DNS + 默认网关）绕开 Android 无 /etc/resolv.conf。
- time/tzdata 内嵌时区；CGO_ENABLED=0 + -trimpath + -ldflags "-s -w"。
- service.sh 可重入 watchdog（不依赖 initrc，规避 ksu:s0 下 init exec 127）。

### 未来重新评估的触发条件
- 真机证实内存/电耗为硬痛点，或进程被 LMK 频繁回收。
- 模块体积出现硬性上限（如要求 1MB 以内）。
- 新增高频数据面组件（流量转发、代理、抓包、秒级调度）。
- 若届时启动试点：优先移植 qqbot.go（354 行纯 WS）与 mcp.go（209 行单次 JSON-RPC），
  复用 webroot/index.html（51KB 纯前端），qinglong.go / webui.go 最后做，Go 版保留回退。

## 2026-12-14 开机自启加固（真机两次重启验证通过）

### 用户诉求
「刚刚遇到无法运行问题，感觉不稳定」——实际现象是 18:16 手机重启后服务 5 小时没起来，
23:10 才手动恢复。

### 排查证据（设备 ee054345）
- uptime 与日志时间线对齐：18:14:37 最后一条日志，23:10:23 才重新启动，中间手机重启过。
- 运行期健康：RSS 13.4MB、无 panic、QQ 网关每小时正常重连（op=7，退避 5~6 秒恢复）。
- 进程 oom_score_adj 实测 −950（KSU 的 su 环境默认值）。

### 根因（三条叠加）
1. **手动 cp 到 /data/adb/modules/<id> 的改动跨重启不保留**。KSU 开机时按「安装时登记的
   模块内容」回滚目录：实测重启后 service.sh 变回旧版（2098 字节）、新增的 post-fs-data.sh
   直接消失。凡需跨重启生效的改动必须 `ksud module install`。
2. **service.sh 等待 sys.boot_completed 最多 120 秒**。KSU 在 late_start 执行时该属性通常
   还是 0，脚本一旦在 sleep 中被中断，watchdog 就永远起不来，且开机阶段无任何日志可查。
3. **kill -0 对僵尸进程也返回成功**。kill 掉 watchdog 后、init 回收前有窗口期，脚本会误判
   「守护还活着」而跳过重建（实测踩到：pidfile 指向已死的 8999，无人拉起）。

### 修改文件
- `service.sh`：去掉 boot_completed 等待；每次执行向 `/data/adb/agentcore/boot.log` 追加
  一行诊断（stage/source/mode/boot/watchdog/agentcore）；watchdog 循环首行写
  `echo -1000 >/proc/$$/oom_score_adj`；存活判断增加 /proc/PID/stat 的 state != Z 检测；
  支持 `WATCHDOG_ONLY=1` 与来源标签参数。
- `post-fs-data.sh`（新增）：最早钩子，`WATCHDOG_ONLY=1` 只补守护循环，不启动服务。
- `customize.sh`：补 set_perm post-fs-data.sh。
- `action.sh` / `boot-completed.sh`：调用 service.sh 时传来源标签（action / boot-completed）。
- `pack.py`：排除 README.md、SESSION_MEMORY.md、.gitattributes、.screenshots（后者含设备
  信息，不应随模块包分发）。
- `tools/deploy.sh`：头部加警告——热更新只用于开发期，重启会被回滚。

### 验证（两次重启，最终版 0.1.5）
- boot.log：`early-boot stage=enter source=post-fs-data mode=watchdog-only` →
  `agentcore=1405`，证明 post-fs-data 钩子被 KSU 执行、watchdog 重建、服务被拉起。
- watchdog 与 agentcore 的 oom_score_adj 均为 **−1000**；模块目录为最终版（service.sh
  3839 字节 + post-fs-data.sh），无 update 残留标记。
- 服务在 1971 早期启动时 DNS 不可用（network unreachable），靠自身退避重连于 23:54:07
  自动连上 QQ——验证「不等待 boot_completed」是安全的。

### 经验
- KSU 模块的持久化只有一条路：打包 zip + `ksud module install` + 重启；直接改目录等于改
  临时快照。
- 开机钩子三层（post-fs-data / service.sh / boot-completed）都要幂等，且每层都留日志，
  否则链路断在哪一步只能靠猜。
- oom_score_adj 拉满 −1000 比依赖系统默认值更能保住守护进程。

## 2026-12-30 权限收口 + OpenAPI 绑定 + 写确认闭环 + 协议兼容（v0.2.0 / versionCode 7）

### 背景与任务
- 用户本地项目文件误删，重新 `git clone https://github.com/zhengsh2822/qinglong-ai-services.git` 到 `F:/ceshi/qinglong-ai-services`（HEAD `0ae01e0`，v0.1.5）。
- 依据桌面《青龙 AI 助手常驻远程服务.txt》对 KSU Agent Core 做权限收口、OpenAPI 绑定、写操作确认闭环与协议兼容修复；要求现有 App（Flutter `RemoteAgentBackend`）零改动兼容，只改 Core。
- 参照 App 端真实源码：`F:/ceshi/qinglong_app_glass/lib/agent/agent_backend_remote.dart`、`agent_protocol.dart`（`confirm` 只读 `events.first`，空 `sessionId` 会采用响应顶层返回值）。

### 主要改动文件
- 配置：`src/config.go`（QingLongConfig 增加 `allowedScopes`、`confirmTTLSeconds`、`autoApproveChannels/Tools`、`allowHighRiskAutoApprove`、`panelBaseUrl`；`auditRetentionDays` 默认 10；`configMapForRead` 返回 `clientSecret` 掩码 `****尾4位` + `clientSecretConfigured`，`preserveSecretFields` 防掩码覆盖原 secret；配置落盘 0600）。
- OpenAPI 客户端：`src/qinglong.go`（`doOpen` 硬限 `/open/*`；`exchangeToken` GET `/open/auth/token` 取 `data.token`；`appToken` single-flight 刷新，仅 401 且非「暂无权限」重刷并重试一次；401 含「暂无权限」判 ScopeDenied 不重登不重试；HTTP 2xx + 业务 `code`/`statusCode`==200 双重校验；`extractValidationMessages` 提取 Joi `validation` 具体报错；`networkErrSafe` 剥离含 client_secret 的 URL query；`mergeForUpdate` 按资源精确白名单补齐原字段；`encodeArrayBodyEndpoint` 支持青龙 2.25+ `POST envs`/`POST dependencies` 对象数组编码；ids 端点按路由元数据转数组 body）。
- 预检与摘要：`src/openapi_policy.go`（13 个根资源白名单、黑名单 7 强制项 + 同类高危项含 `crons/import`/`system/command-stop`/`update/*` 等、cron 5/6 段校验、DELETE 明确 id、PUT envs 禁 status 引导用 `envs/enable|disable`、scopes 本地收窄检查）、`src/summary.go`（脱敏中文摘要 + `_patch` 原始变更字段标记 + 确认后只读回读核对模板 `verifyFrozenWrite`，不编造已生效）。
- 状态机与主流程：`src/pending.go`（`pending.json` 0600 持久化、启动未处理项作废 void、5 分钟过期、原子 `processing` 防并发双击、终态幂等回放上次结果、短码 Code 支持）、`src/agent.go`（统一 `precheckToolCall`、`ConfirmInChannel` 供 HTTP/QQ/MCP 共用；写确认返回单个 `needConfirmation` 事件且补齐未执行 tool_calls 的 role=tool 闭合消息防 API 400；空 sessionId 生成 `session_<rand>` 非空返回；内部 key 按 `app:`/`qq:`/`mcp:` 隔离；channel 取 body.channel 或 `X-Agent-Channel` 默认 app）。
- 多渠道与审计：`src/mcp.go`（写工具默认不执行返回确认提示，新增 MCP 专用 `confirm_action`/`list_pending` 工具，不进 LLM toolDefs 防模型自调绕过）、`src/qqbot.go`（支持「确认 <编号>」「取消 <编号>」与直接确认，删除本地 q.pending 重复状态，统一走 `ConfirmInChannel`）、`src/redact.go`（统一 `redactValue` `<redacted len=N>` + `redactText` + 占位符保护防二次覆盖）、`src/audit.go`（按天滚动 `audit-YYYY-MM-DD.jsonl` 0600、保留 10 天清理、`audit.jsonl` 软链或回退副本、`readAuditRecords`）。
- HTTP 入口与页面：`src/main.go`（`/v1/agent/confirm` 只取 `action.id` 忽略回传参数、同步执行且 `events` 严格长度 1；新增 `GET /v1/agent/audit`、`GET /v1/agent/config`、`GET/PUT/POST /v1/agent/openapi/binding` 热绑定免重启；子命令 `-print-config-safe` 与 `-patch-openapi` stdin 传 secret）、`src/webui.go`（`/api/config` GET 脱敏、PUT 掩码保留原值）、`webroot/index.html` 与内嵌副本（青龙卡片升级 allowedScopes/确认 TTL，沿用现有 CSS 变量无新配色；KSU 读配置优先调二进制 `-print-config-safe`；审计读取优先当天滚动文件）。
- 打包与文档：`module.prop` 升 0.2.0(7)、`default-config.json`、`README.md`、`src/skill.go`（修正 `crons/run` 等为 PUT）、`pack.py`/`build.sh`/`.gitignore` 排除 `.workbuddy`。

### 构建与真机部署（沿用项目既有方案）
- 门禁：`gofmt -l .` 为空、`go vet ./...`、`go test ./...` 全绿（9 项验收单测 + 渠道隔离/token single-flight/MCP/QQ/未绑定硬拒与热绑定/2.25 数组与 validation 测试）。
- 构建：`bash build.sh`（注意不要在调用 build.sh 前 `export MSYS_NO_PATHCONV=1`，否则 Windows python 会把 `/f/...` 拼成 `F:\f\...`；只有 adb 命令需要单独 `export MSYS_NO_PATHCONV=1` 且本地路径写 `F:/...`）。
- 产物：`F:/ceshi/apk_output/ksu_agent_core_v0.2.0.zip`（已复制到桌面同名文件）与 `dist/agentcore-linux-{amd64,arm64}`。
- 真机（设备 `ee054345`，adb 为 root / ksu 上下文）：
  1. `/data/adb/ksu/bin/ksud module install <zip>` 成功（进入 `modules_update`）；
  2. 将 `modules_update/ksu_agent_core` 的 `bin/agentcore`/`webroot`/`module.prop` 同步到当前 `/data/adb/modules/ksu_agent_core`（不重启手机立即生效，重启后合并也不回滚）；
  3. `sh action.sh` 拉起新进程，`/health` 返回 `version=0.2.0`，QQ 机器人自动重连正常。
  - 原配置已含 `clientId/clientSecret` 且绑定应用有 `envs` 写权限，升级未改动用户 config.json 内容与权限（0600）。

### 青龙 2.25.0 真机实测关键事实（重要经验）
- `POST /open/envs` body 必须是**对象数组** `[{"name":...,"value":"..."}]`（传对象或 value 数组都会报 `"value" must be an array`）；Core 现已自动把模型传的对象编码成对象数组。
- `PUT /open/envs` 只接受 `id/name/value/remarks`，**传 `status` 会报 `"status" is not allowed`**；启停必须走 `PUT envs/enable`、`PUT envs/disable`（数组 ids）。`mergeForUpdate` 只从原对象补 name/value/remarks（crons 补 name/command/schedule/isDisabled）。
- Joi 失败返回 HTTP 400 + `{"statusCode":400,"message":"Validation failed","validation":{"body":{"message":"\"xxx\" is required"}}}`（无 `code` 字段，具体字段在 `validation.*.message`）。
- 应用 token 是 36 位 UUID 串（非 JWT），无法离线解 JWT 看 scopes；探测写权限可用对不存在 id 发 PUT 看返回「not found」（有写权限）还是 401「暂无权限」（无写权限），零副作用。
- 青龙 `GET /open/envs?searchValue=` 分词行为会把 `_CORE_` 分词匹配到 `core-extract`，核查残留时要按精确 `name` 过滤，不能只看 searchValue 非空。

### 真机端到端实测结果（真实 LLM + 真实 2.25.0 面板，测试后已清理临时变量零残留）
- 只读查询：无 needConfirmation，直接 message。
- 改备注：确认前返回 `needConfirmation` 且 `pending{id,toolName,arguments,summary}` 齐全（summary 例：`修改环境变量「_CORE_VF_A」（ID 720）：备注：「init_a」 → 「123」`），面板确认前完全未变。
- 取消后再批准：均 1 个 `message` 事件，变量未变。
- 篡改（把 arguments 改成改另一个 id 的 value）：仍只执行冻结的备注修改并回读落库，另一变量完全未受影响。
- 重复 confirm：返回 1 个 `message`「该操作已处理，请勿重复提交」不重复执行；过期返回 1 个 `message`「该确认已过期…」。
- 审计：`/v1/agent/audit` 无 token 401、带 token 200；审计接口与磁盘文件全文均无测试 Cookie 值与 client_secret；`config.json`/`pending.json`/`audit-日期.jsonl` 权限实测 `600`；`clientSecret` 查询返回 `****尾4位`。

## 2026-12-30 WebUI 多页布局 + 截图同款权限勾选 Demo（待用户审核，未迁入模块）

### 需求与约束
- 用户要求重构 WebUI 布局，不要全挤一个长页面；权限配置参考青龙客户端「编辑应用」授权 UI（青绿勾选胶囊 + 只读胶囊 + 自定义权限输入与「添加」按钮），不要全手填。
- **明确要求先出网页 demo 审核，满意后再迁移到 KSU 模块**。本轮未改 `webroot/index.html` 与任何模块代码、未构建模块包、未动真机。

### Demo 位置与设计（仓库外独立单文件）
- 文件：`F:/ceshi/qinglong-ai-services-demo/index.html`（单文件零外部依赖，KSU WebView 兼容）。
- 布局：响应式多页 SPA（hash/page 切换，切页不丢表单状态）。桌面 ≥901px 左侧固定导航 + 右侧内容；窄屏手机端青色品牌顶栏 + 横向滚动胶囊 Tab + 底部固定保存条（`viewport-fit=cover`、safe-area 变量保留）。共 6 页：概览、应用授权、模型设置、接入与 MCP、机器人与渠道、日志与审计（审计做成可筛选表格）。
- ScopePicker 权限组件：完整权限（crons/envs/configs/scripts/logs/dependencies/subscriptions/system/dashboard/apps）+ 只读权限（对应 `:read`，勾选完整权限自动覆盖并禁用对应只读项防冲突）+ 自定义权限输入（校验 `^[A-Za-z0-9_:-]{1,64}$`、回车/按钮添加、chip 带 `×` 删除）。
  - 与 Core 配置字段对应：顶部开关「启用本地 scopes 上限过滤」对应 `allowedScopes`：关闭时 `[]`（跟随应用自身 scopes，chips 置灰），开启时写入勾选数组；底部实时 JSON 预览。
- 配色检查：默认深色沿用模块现有 `#0f1115`/`#171a21`/`#00cccc`；一键切换浅色模式（截图同款浅色青绿 `#00c8c8`、白卡、`#f3f5f7` 底）。支持 URL 参数预览：`?theme=light&limit=1&page=auth`。

### 自查验证
- Chrome 桌面无头有最小 500px 视口宽度限制，截手机图需用 CDP `Emulation.setDeviceMetricsOverride`（width 390, mobile true）才能得到真实手机渲染。
- CDP 实测 390px 下 `innerWidth=390, scrollWidth=390` 零横向溢出；胶囊点击与自定义 `update` 添加交互后 `allowedScopes` 正确更新为 `["crons","envs","dashboard","configs","update"]`。
- 修过按钮优先级坑：`html[data-theme="dark"] .btn` 会覆盖 `.btn.ghost`/`.btn.soft`，已写成 `html[data-theme="dark"] .btn.ghost` 等同级规则，保证「添加」为浅青胶囊。

### 下一步（等用户审核反馈）
- 用户确认 demo 后：将多页布局 + ScopePicker 迁移到 `webroot/index.html`（保持 KSU `ksu.exec` 与服务器 `/api/*` 两套 backend 兼容、同步 `src/internal/webui/index.html`），绑定真实 `allowedScopes` / `confirmTTLSeconds` 等字段，`go test ./...` 后 `./build.sh` 升版本打包并安装真机。

### Demo 第二轮反馈修改（03:39 同会话追加）
- 用户确认：1) 配色**跟随系统颜色**（去掉手动切换按钮），且**去掉啰嗦说明只保留功能文案**；2) 权限胶囊**只限制 Core 本地范围**（写入 `allowedScopes`，不改面板应用自身 scopes）。
- 已更新 `F:/ceshi/qinglong-ai-services-demo/index.html`：去掉手动主题切换按钮、所有 `desc` 长段与宣传 tag、`演示` 字样；改用 `@media (prefers-color-scheme: dark)` + `<meta name="color-scheme" content="dark light">`，JS 监听 `matchMedia` 更新 `theme-color` meta；权限区精简为「完整权限 / 只读权限 / 自定义权限」+ 一句提示「仅收窄 Core 本地权限，不修改面板应用权限。」，`allowedScopes` JSON 收进 `<details>` 折叠。
- CDP `Emulation.setEmulatedMedia` 模拟系统 light/dark 验证背景色自动切换为 `rgb(243,245,247)` / `rgb(15,17,21)`，390px 与 1280px 下 `scrollWidth===innerWidth` 零溢出。仍在等用户审核通过后再迁入模块。

## 2026-12-30 WebUI 多页布局正式迁移与 v0.2.1 发布到真机

### 迁移落地（用户审核通过 demo 后）
- 正式迁移到 `webroot/index.html` 并同步 `src/internal/webui/index.html`（构建时也会由 build.sh 同步）。
- 布局：静态 6 个 `<section class="page-sec">` 显隐切换（不销毁 DOM，原有事件绑定与输入值切页天然不丢）。桌面 ≥901px 左侧导航；窄屏顶部青绿品牌栏 + 横滑胶囊 Tab + 底部固定保存条（还原 / 保存并重启 + dirty「有未保存更改」提示）。6 页：概览、应用授权、模型设置、MCP 接入、QQ 机器人、日志审计。
- 配色：**跟随系统**（`prefers-color-scheme` + `meta color-scheme="dark light"`，JS 只同步 `meta theme-color`），去掉手动切换按钮与长段说明；全部组件用 CSS 变量，脚本/内联无旧色值残留。
- ScopePicker：直接读写 `qinglong.allowedScopes`（完整权限 / 只读权限 `:read` 与完整自动互斥禁用 / 自定义 key 添加与 `×` 删除；开关关闭写 `[]` 跟随应用），支持 `qlAutoRunTask`（映射 `autoApproveTools` 含 `run_task`）、`skillEnabled`（`skill.enabled`）、`qlAppName`（本地备注 `qinglong.appName`）。
- 测试连接：后端新增 `POST /api/qinglong/test`（`webui.go`，`s.auth` 鉴权，掩码/空 secret 回落磁盘原值，复用 `exchangeToken`，不回显 token/secret）；KSU 模式页面用 shell `curl` 面板 `/open/auth/token` 并 sed 脱敏返回。
- 审计页：JSONL 解析成表格（时间/渠道/工具路径/decision 中文标签）+ 关键词筛选 + 显示原文切换。
- 保留原有：`makePicker`（5 处自绘下拉）、19 种 `MCP_CLIENTS` 片段、模型列表拉取（`-list-models`）、登录令牌卡 `localStorage qas.token`、`RAW_CONFIG` 未知字段保留、保存后轮询探活与 `action.sh` 重启。

### 踩坑与自查（重要经验）
- CSS `input[type=text]` **不会匹配省略 `type` 属性的 `<input>`**（属性选择器不匹配缺省属性），曾导致输入框退回默认灰色窄框；统一改成 `input:not([type=checkbox]), select` 修复，并用 `getBoundingClientRect` 断言 ratio=1。
- Chrome 桌面无头最小视口宽 500px；手机验证必须 CDP `Emulation.setDeviceMetricsOverride`（width 390, mobile true）+ `Emulation.setEmulatedMedia`（`prefers-color-scheme`）。
- toast 改为顶部弹出，避免短暂遮挡底部内容。

### 验证与部署（v0.2.1 / versionCode 8）
- `gofmt`/`go vet`/`go test ./...` 全绿（含新增 `TestWebUIQingLongTest`）；CDP 注入 mock `ksu.exec` 跑正式 `webroot/index.html` 共 20+ 项断言全 PASS（含权限映射/自定义添加/collect 保留掩码与未知字段/跨页不丢值/系统深浅切换/测试连接/审计表格/保存调 action.sh），0 未捕获异常，JS 引用 86 个静态 ID 全部存在。
- `./build.sh` 产出 `ksu_agent_core_v0.2.1.zip`（已复制桌面）与 `dist/agentcore-linux-*`。
- 真机 `ee054345`：`ksud module install` + 同步 `modules_update` 到运行目录 + `action.sh` 成功；`/health` 为 `version=0.2.1`（PID 13819），模块 `webroot/index.html` 与本地 SHA256 一致（`5090d4c0...`），`config.json` 0600 未改动，QQ 自动重连正常。未 git push。

### git push 记录（04:06 用户要求推送本地代码）
- 推送前 CI 门禁（`go mod verify` / `gofmt -l` / `go vet` / `go test`）全绿；设置仓库级 `user.name=zhengsh2822`、`user.email=zhengsh2822@users.noreply.github.com` 并执行 `gh auth setup-git`。
- 提交 `d28ae67 feat(0.2.1): OpenAPI 应用绑定收口、写确认防篡改闭环与多页 WebUI 重构`（25 文件），推送 `0ae01e0..d28ae67 main -> main` 成功，远端 main 已更新。
- GitHub Actions CI run `52603402796` 已完成，`conclusion=success`（25s）。未打 tag、未触发 Release。注：`gh run list --commit <short_sha>` 有索引延迟可能查不到，直接 `gh run list --limit 5` 可立即看到。
