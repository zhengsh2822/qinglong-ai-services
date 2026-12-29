package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	qqAPIBase  = "https://api.sgroup.qq.com"
	qqTokenURL = "https://bots.qq.com/app/getAppAccessToken"
	// GROUP_AND_C2C_EVENT：群聊 @ 与私聊消息
	qqIntentC2C = 1 << 25
)

// QQBot 用官方 WebSocket 网关接收私聊/群 @ 消息，不需要公网 IP。
// 消息交由同一个 Agent 处理，写操作在 QQ 里回复「确认」才执行。
type QQBot struct {
	cfg   QQBotConfig
	agent *Agent
	http  *http.Client

	mu    sync.Mutex
	token string
	exp   time.Time
	seq   int64

	atRe *regexp.Regexp
}

func newQQBot(cfg QQBotConfig, agent *Agent) *QQBot {
	if cfg.Intents == 0 {
		cfg.Intents = qqIntentC2C
	}
	return &QQBot{
		cfg:   cfg,
		agent: agent,
		http:  &http.Client{Timeout: 30 * time.Second},
		atRe:  regexp.MustCompile(`<@!?\d+>`),
	}
}

// Run 保持长连接，断了按退避重连。
func (q *QQBot) Run(ctx context.Context) {
	backoff := 5 * time.Second
	for {
		started := time.Now()
		if err := q.session(ctx); err != nil && ctx.Err() == nil {
			log.Printf("qqbot: 连接中断：%v", err)
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

func (q *QQBot) session(ctx context.Context) error {
	token, err := q.accessToken()
	if err != nil {
		return err
	}
	gateway, err := q.gateway(token)
	if err != nil {
		return err
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, gateway, nil)
	if err != nil {
		return fmt.Errorf("连接网关失败：%w", err)
	}
	defer conn.Close()

	var writeMu sync.Mutex
	write := func(payload any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteJSON(payload)
	}

	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var frame struct {
			Op int             `json:"op"`
			S  int64           `json:"s"`
			T  string          `json:"t"`
			D  json.RawMessage `json:"d"`
		}
		if json.Unmarshal(payload, &frame) != nil {
			continue
		}

		switch frame.Op {
		case 10: // hello
			var hello struct {
				Interval int `json:"heartbeat_interval"`
			}
			_ = json.Unmarshal(frame.D, &hello)
			if hello.Interval <= 0 {
				hello.Interval = 30000
			}
			if err := write(map[string]any{
				"op": 2,
				"d": map[string]any{
					"token":   "QQBot " + token,
					"intents": q.cfg.Intents,
					"shard":   []int{0, 1},
				},
			}); err != nil {
				return err
			}
			go q.heartbeat(ctx, time.Duration(hello.Interval)*time.Millisecond, write)

		case 0: // dispatch
			q.mu.Lock()
			q.seq = frame.S
			q.mu.Unlock()

			switch frame.T {
			case "READY":
				log.Printf("qqbot: 已连接（appId=%s）", q.cfg.AppID)
			case "C2C_MESSAGE_CREATE":
				var d struct {
					ID      string `json:"id"`
					Content string `json:"content"`
					Author  struct {
						UserOpenID string `json:"user_openid"`
					} `json:"author"`
				}
				if json.Unmarshal(frame.D, &d) == nil && d.Author.UserOpenID != "" {
					go q.handle(ctx, token, d.ID, d.Content, "user", d.Author.UserOpenID)
				}
			case "GROUP_AT_MESSAGE_CREATE":
				var d struct {
					ID          string `json:"id"`
					Content     string `json:"content"`
					GroupOpenID string `json:"group_openid"`
					Author      struct {
						MemberOpenID string `json:"member_openid"`
					} `json:"author"`
				}
				if json.Unmarshal(frame.D, &d) == nil && d.GroupOpenID != "" {
					go q.handle(ctx, token, d.ID, d.Content, "group", d.GroupOpenID)
				}
			}

		case 7:
			return fmt.Errorf("服务端要求重连")
		case 9:
			return fmt.Errorf("会话无效，需要重新 identify")
		}
	}
}

func (q *QQBot) heartbeat(ctx context.Context, interval time.Duration, write func(any) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			q.mu.Lock()
			seq := q.seq
			q.mu.Unlock()
			if err := write(map[string]any{"op": 1, "d": seq}); err != nil {
				return
			}
		}
	}
}

func (q *QQBot) accessToken() (string, error) {
	q.mu.Lock()
	if q.token != "" && time.Now().Before(q.exp) {
		token := q.token
		q.mu.Unlock()
		return token, nil
	}
	q.mu.Unlock()

	body, _ := json.Marshal(map[string]string{
		"appId":        q.cfg.AppID,
		"clientSecret": q.cfg.AppSecret,
	})
	resp, err := q.http.Post(qqTokenURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("获取 access_token 失败：HTTP %d %s",
			resp.StatusCode, truncate(string(data), 200))
	}
	var out struct {
		AccessToken string      `json:"access_token"`
		ExpiresIn   json.Number `json:"expires_in"`
	}
	if json.Unmarshal(data, &out) != nil || out.AccessToken == "" {
		return "", fmt.Errorf("access_token 响应异常：%s", truncate(string(data), 200))
	}
	ttl := 7000
	if v, err := strconv.Atoi(out.ExpiresIn.String()); err == nil && v > 60 {
		ttl = v - 120
	}
	q.mu.Lock()
	q.token = out.AccessToken
	q.exp = time.Now().Add(time.Duration(ttl) * time.Second)
	q.mu.Unlock()
	return out.AccessToken, nil
}

func (q *QQBot) gateway(token string) (string, error) {
	req, _ := http.NewRequest(http.MethodGet, qqAPIBase+"/gateway", nil)
	req.Header.Set("Authorization", "QQBot "+token)
	resp, err := q.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("获取网关失败：HTTP %d %s", resp.StatusCode, truncate(string(data), 200))
	}
	var out struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(data, &out) != nil || out.URL == "" {
		return "", fmt.Errorf("网关响应异常：%s", truncate(string(data), 200))
	}
	return out.URL, nil
}

// qqConfirmRe 支持：确认 / 取消（最近一笔）与 确认 <编号> / 取消 <编号>（精确指定）
var qqConfirmRe = regexp.MustCompile(`^(确认|取消)(?:\s+([A-Za-z0-9_#-]+))?$`)

func (q *QQBot) handle(ctx context.Context, token, msgID, content, kind, target string) {
	text := strings.TrimSpace(q.atRe.ReplaceAllString(content, ""))
	if text == "" {
		return
	}
	// 对外 sessionId（QQ 来源会话标识）；内部 key 由 Agent 加 qq: 前缀与其它渠道隔离
	sessionID := kind + ":" + target
	sessionKey := "qq:" + sessionID

	// 同时兼容旧版简写「确定/是」「否」无编号确认
	simpleApprove := map[string]bool{"确认": true, "确定": true, "是": true}
	simpleCancel := map[string]bool{"取消": true, "否": true}

	var approved bool
	var ref string
	handledConfirm := false
	if m := qqConfirmRe.FindStringSubmatch(text); m != nil {
		approved = m[1] == "确认"
		ref = strings.TrimPrefix(m[2], "#")
		handledConfirm = true
	} else if simpleApprove[text] {
		approved, handledConfirm = true, true
	} else if simpleCancel[text] {
		approved, handledConfirm = false, true
	}

	if handledConfirm {
		if ref == "" {
			latest := q.agent.findSessionLatestPending(sessionKey)
			if latest == nil {
				q.reply(ctx, token, msgID, kind, target, "当前会话没有待确认的操作（或已过期），请重新发起请求。")
				return
			}
			ref = latest.ID
		}
		// 与 /v1/agent/confirm 完全同一条路径：服务端冻结参数 + 幂等消费 + 权限校验 + 审计
		_, ev := q.agent.ConfirmInChannel("qq", sessionID, PendingAction{ID: ref}, approved)
		q.reply(ctx, token, msgID, kind, target, qqText([]Event{ev}))
		return
	}

	_, events := q.agent.HandleMessageWithChannel("qq", sessionID, text, nil, nil)
	q.reply(ctx, token, msgID, kind, target, qqText(events))
}

// qqText 把事件流压成一段适合 QQ 的纯文本（摘要已脱敏，绝不输出敏感值明文）。
func qqText(events []Event) string {
	parts := make([]string, 0, 3)
	for _, event := range events {
		switch event.Type {
		case eventMessage:
			if event.Text != "" {
				parts = append(parts, event.Text)
			}
		case eventNeedConfirmation:
			if event.Pending != nil {
				code, ttlText := "", ""
				if event.Data != nil {
					code = str(event.Data["code"])
					ttlText = str(event.Data["ttlText"])
				}
				if ttlText == "" {
					ttlText = "5 分钟内有效"
				}
				msg := "【待确认，尚未执行】" + event.Pending.Summary
				if code != "" {
					msg += fmt.Sprintf("\n编号 %s（动作ID %s）\n回复「确认 %s」执行 /「取消 %s」放弃（%s），也可直接回复「确认」处理最近一笔。",
						code, event.Pending.ID, code, code, ttlText)
				} else {
					msg += "\n回复「确认」执行 /「取消」放弃（" + ttlText + "）。"
				}
				parts = append(parts, msg)
			} else if event.Text != "" {
				parts = append(parts, event.Text+"\n回复「确认」执行，回复「取消」放弃。")
			}
		case eventCandidates:
			var b strings.Builder
			b.WriteString(event.Text)
			for i, c := range event.Candidates {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&b, "\n%d. %s（#%s）", i+1, c.Title, c.ID)
			}
			parts = append(parts, b.String())
		case eventError:
			parts = append(parts, "执行失败："+event.Text)
		}
	}
	out := strings.TrimSpace(strings.Join(parts, "\n"))
	if out == "" {
		out = "（已处理，但模型没有返回文本）"
	}
	runes := []rune(out)
	if len(runes) > 1500 {
		out = string(runes[:1500]) + "…"
	}
	return out
}

func (q *QQBot) reply(ctx context.Context, token, msgID, kind, target, content string) {
	path := "/v2/users/" + target + "/messages"
	if kind == "group" {
		path = "/v2/groups/" + target + "/messages"
	}
	body, _ := json.Marshal(map[string]any{
		"content":  content,
		"msg_type": 0,
		"msg_id":   msgID,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, qqAPIBase+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "QQBot "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Union-Appid", q.cfg.AppID)
	resp, err := q.http.Do(req)
	if err != nil {
		log.Printf("qqbot: 回复失败：%v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		log.Printf("qqbot: 回复失败 HTTP %d %s", resp.StatusCode, truncate(string(data), 200))
	}
}
