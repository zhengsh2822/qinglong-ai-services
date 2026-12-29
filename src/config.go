package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LLMConfig 对应 App 里的「AI 设置 → 模型」，任意 OpenAI 兼容端点。
// Temperature 为 nil 时不传该字段（小米 MiMo 思考模式不支持自定义值）。
type LLMConfig struct {
	BaseURL     string   `json:"baseUrl"`
	APIKey      string   `json:"apiKey"`
	Model       string   `json:"model"`
	Temperature *float64 `json:"temperature,omitempty"`
	// Protocol 模型 API 协议三选一：openai_chat（默认）/ anthropic / openai_responses
	Protocol string `json:"protocol,omitempty"`
}

// QingLongConfig 青龙面板 OpenAPI 应用绑定。
//
// 业务工具统一走 /open/* + OpenAPI 应用 token（clientId/clientSecret 换取），
// 绝不使用管理员密码会话或静态 token 执行写操作。
// token 字段仅为旧配置兼容保留：只允许在未绑定应用凭据时作为「只读查询」的兼容 token，
// 任何写工具都不会使用它。
type QingLongConfig struct {
	BaseURL      string `json:"baseUrl"`
	Token        string `json:"token"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`

	// PanelBaseURL 可选：面板根地址别名（规范化去尾部 /），为空时回落 baseUrl。
	PanelBaseURL string `json:"panelBaseUrl,omitempty"`
	// AllowedScopes 本地允许 scopes 上限（可选，空 = 走应用自身 scopes）。
	// 元素形如 "envs"、"crons"、"envs:read"；只能收窄，不能放宽应用自身权限。
	AllowedScopes []string `json:"allowedScopes,omitempty"`
	// ConfirmTTLSeconds 写操作待确认有效期（秒），默认 300（5 分钟），范围 30~3600。
	ConfirmTTLSeconds int `json:"confirmTTLSeconds,omitempty"`
	// AutoApproveChannels 免确认渠道（默认空 = 所有渠道都要确认，最严）。
	AutoApproveChannels []string `json:"autoApproveChannels,omitempty"`
	// AutoApproveTools 免确认工具白名单（例如仅放行 run_task）；envs/configs/system 写仍强制确认。
	AutoApproveTools []string `json:"autoApproveTools,omitempty"`
	// AllowHighRiskAutoApprove 二次强制开关：即便开了免确认，也允许 envs/configs/system 写免确认。
	// 默认 false，风险极高，文档有明确警告。
	AllowHighRiskAutoApprove bool `json:"allowHighRiskAutoApprove,omitempty"`
}

// EffectiveBaseURL 面板根地址（规范化去掉尾部 /）。
func (q QingLongConfig) EffectiveBaseURL() string {
	u := strings.TrimSpace(q.PanelBaseURL)
	if u == "" {
		u = strings.TrimSpace(q.BaseURL)
	}
	u = strings.TrimRight(u, "/")
	if u == "" {
		return "http://127.0.0.1:5700"
	}
	return u
}

func (q QingLongConfig) HasAppCredential() bool {
	return strings.TrimSpace(q.ClientID) != "" && strings.TrimSpace(q.ClientSecret) != ""
}

func (q QingLongConfig) ConfirmTTL() time.Duration {
	sec := q.ConfirmTTLSeconds
	if sec <= 0 {
		sec = 300
	}
	if sec < 30 {
		sec = 30
	}
	if sec > 3600 {
		sec = 3600
	}
	return time.Duration(sec) * time.Second
}

// AutoApproveAllowed 判定某渠道某工具是否允许免确认（默认全拒绝）。
func (q QingLongConfig) AutoApproveAllowed(channel, tool, cleanPath, method string) bool {
	if method != httpMethodGet {
		if !containsStr(q.AutoApproveTools, tool) && !containsStr(q.AutoApproveChannels, channel) {
			return false
		}
		// 高危资源 envs/configs/system 写操作默认仍需确认，除非二次明确强制放开
		root := cleanPath
		if i := strings.IndexByte(root, '/'); i >= 0 {
			root = root[:i]
		}
		if (root == "envs" || root == "configs" || root == "system") && !q.AllowHighRiskAutoApprove {
			return false
		}
		return true
	}
	return true
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), want) {
			return true
		}
	}
	return false
}

func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 4 {
		return "****"
	}
	return "****" + s[len(s)-4:]
}

func isMaskedSecret(s string) bool {
	return s == "" || strings.HasPrefix(s, "****")
}

// QQBotConfig 对应 QQ 开放平台的机器人（WebSocket 模式，无需公网 IP）。
type QQBotConfig struct {
	Enabled   bool   `json:"enabled"`
	AppID     string `json:"appId"`
	AppSecret string `json:"appSecret"`
	// Intents 默认 1<<25（GROUP_AND_C2C_EVENT，群 @ 与私聊消息）
	Intents int `json:"intents,omitempty"`
}

// SkillConfig 官方 Skill 路由手册（@whyour/qinglong-cli 的 skills/qinglong-cli）。
// 能力放服务端：Core 以 root 运行，读得到 proot 容器内的 openapi.md；
// 开关放客户端：enabled 可由请求覆盖，nil 表示默认启用。
type SkillConfig struct {
	Enabled *bool  `json:"enabled,omitempty"`
	Path    string `json:"path,omitempty"`
}

func (s SkillConfig) IsEnabled() bool {
	if s.Enabled == nil {
		return true
	}
	return *s.Enabled
}

// MCPConfig 把青龙工具按 MCP 协议暴露给外部客户端（Cursor / Claude Code / Cherry Studio）。
//
// Core 常驻运行，App 退出后仍可 7×24 提供服务 —— 这是 MCP 的推荐接入位置；
// App 内的是临时端点，进程结束即消失。
type MCPConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
	// Path 端点路径，默认 /mcp
	Path string `json:"path,omitempty"`
	// Token 独立访问令牌；空则沿用全局 authToken
	Token string `json:"token,omitempty"`
}

func (m MCPConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// NormalizePath 归一化端点路径：保证以 / 开头、去掉尾部斜杠。
// ServeMux 按精确路径注册，用户填 "mcp" 或 "/mcp/" 都要能正确落到 /mcp。
func (m MCPConfig) NormalizePath() string {
	p := strings.TrimSpace(m.Path)
	if p == "" {
		return "/mcp"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}

// WebUIConfig 管理页面。
//
// KSU 模块里页面由管理器注入 ksu.exec()，直接跑 root 命令，不需要进程自己起服务；
// 云服务器上没有 ksu.exec，改为进程内置一个静态页 + 管理 API（/api/*），
// 所以这个开关默认关闭，只在服务器安装时打开。
type WebUIConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
	// Listen 管理页监听地址，默认 127.0.0.1:18791；要让公网/反代访问才改 0.0.0.0
	Listen string `json:"listen,omitempty"`
	// Token 管理页独立令牌；空则沿用全局 authToken
	Token string `json:"token,omitempty"`
	// PublicURL 对外访问地址（如 https://ai.example.com）。
	// 走反向代理时必填：否则 MCP 端点只能按请求 Host 猜，端口容易猜错。
	PublicURL string `json:"publicUrl,omitempty"`
}

func (w WebUIConfig) IsEnabled() bool {
	if w.Enabled == nil {
		return false
	}
	return *w.Enabled
}

func (w WebUIConfig) NormalizeListen() string {
	l := strings.TrimSpace(w.Listen)
	if l == "" {
		return webuiDefaultListen
	}
	return l
}

// TokenOr 管理页令牌：优先独立令牌，为空沿用全局访问令牌。
func (w WebUIConfig) TokenOr(global string) string {
	if t := strings.TrimSpace(w.Token); t != "" {
		return t
	}
	return global
}

type Config struct {
	Listen    string         `json:"listen"`
	AuthToken string         `json:"authToken"`
	LLM       LLMConfig      `json:"llm"`
	QingLong  QingLongConfig `json:"qinglong"`
	QQBot     QQBotConfig    `json:"qqbot"`
	Skill     SkillConfig    `json:"skill"`
	MCP       MCPConfig      `json:"mcp"`
	WebUI     WebUIConfig    `json:"webui,omitempty"`
	MaxRounds int            `json:"maxRounds"`
	// AuditRetentionDays 审计日志按天滚动保留天数，默认 10（建议 7~14）。
	AuditRetentionDays int `json:"auditRetentionDays,omitempty"`
	// DNS 可选：留空时自动使用公共 DNS + 默认网关（Android 没有 resolv.conf）
	DNS string `json:"dns,omitempty"`
}

const httpMethodGet = "GET"

func (c *Config) AuditRetention() int {
	if c.AuditRetentionDays <= 0 {
		return 10
	}
	if c.AuditRetentionDays > 90 {
		return 90
	}
	return c.AuditRetentionDays
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	applyConfigDefaults(&cfg)
	// clientSecret 等凭据落盘文件权限必须为 0600
	_ = os.Chmod(path, 0o600)
	return &cfg, nil
}

func applyConfigDefaults(cfg *Config) {
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:18790"
	}
	if cfg.MaxRounds <= 0 || cfg.MaxRounds > 8 {
		cfg.MaxRounds = 4
	}
	if cfg.Skill.Path == "" {
		cfg.Skill.Path = "/data/alpine/opt/ql-cli/lib/node_modules/@whyour/qinglong-cli/skills/qinglong-cli/references/openapi.md"
	}
	if cfg.LLM.BaseURL == "" {
		cfg.LLM.BaseURL = "https://api.openai.com/v1"
	}
	if cfg.QingLong.BaseURL == "" {
		cfg.QingLong.BaseURL = "http://127.0.0.1:5700"
	}
	cfg.QingLong.BaseURL = cfg.QingLong.EffectiveBaseURL()
	cfg.QingLong.PanelBaseURL = ""
	if cfg.AuditRetentionDays <= 0 {
		cfg.AuditRetentionDays = 10
	}
}

func saveConfigAtomic(path string, raw map[string]any) error {
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(out, '\n'), 0o600)
}

// configMapForRead 返回脱敏后的配置副本：绝不回显明文 clientSecret。
func configMapForRead(raw map[string]any) map[string]any {
	cp := deepCopyMap(raw)
	ql, ok := cp["qinglong"].(map[string]any)
	if !ok {
		ql = map[string]any{}
		cp["qinglong"] = ql
	}
	sec, _ := ql["clientSecret"].(string)
	ql["clientSecret"] = maskSecret(sec)
	ql["clientSecretConfigured"] = sec != ""
	return cp
}

// preserveSecretFields 把 patch 中未修改（空或掩码）的密钥字段还原为磁盘原值，
// 防止 WebUI/管理接口保存掩码时把真实 clientSecret 覆盖掉。
func preserveSecretFields(base, merged map[string]any) {
	bql, _ := base["qinglong"].(map[string]any)
	mql, _ := merged["qinglong"].(map[string]any)
	if mql != nil {
		delete(mql, "clientSecretConfigured")
		if bql != nil {
			oldSec, _ := bql["clientSecret"].(string)
			newSec, _ := mql["clientSecret"].(string)
			if isMaskedSecret(newSec) {
				mql["clientSecret"] = oldSec
			}
			// panelBaseUrl 与 baseUrl 同步，保持两种配置写法都生效
			if pb, ok := mql["panelBaseUrl"].(string); ok && strings.TrimSpace(pb) != "" {
				mql["baseUrl"] = strings.TrimRight(strings.TrimSpace(pb), "/")
				delete(mql, "panelBaseUrl")
			}
		}
	}
}

func configDataDir(cfgPath, auditPath string) string {
	d := filepath.Dir(auditPath)
	if d != "" && d != "." {
		return d
	}
	return filepath.Dir(cfgPath)
}
