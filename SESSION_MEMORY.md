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
