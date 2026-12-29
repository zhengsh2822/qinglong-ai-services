

## 2026-12-30 模块定版 v0.2.8（用户确认「好了」）正式推送与发布
- 用户在真机实测 0.2.8 确认通过后要求收尾：push main 并发布正式 Release v0.2.8（此前 v0.2.1 Release 已删，远端 Latest 停在 v0.1.5）。
- 本地版本 `0.2.8 (versionCode 15)`，包含自 v0.1.5 以来的全部改动：OpenAPI 应用绑定收口、写确认防篡改/幂等/回读、QQ/MCP 统一确认、脱敏滚动审计、多页 WebUI 与权限胶囊、Joi 字段精确对齐（含 isDisabled/status/extra_schedules）、上下文焦点记忆与 sessions.json 持久化、`history` 可选协议、确认卡事件回写与防重/防误清空护栏。
- App 端改造提示词已同步定稿在桌面 `青龙 AI App 端上下文与远程协议适配提示词.txt`，交由用户后续安排专属 Agent 修改 App。
