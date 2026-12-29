package main

import (
	"crypto/rand"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"
)

// pendingRecord 服务端冻结的待确认动作（0600 持久化）。
type pendingRecord struct {
	ID              string         `json:"id"`
	Code            string         `json:"code"` // 短编号（QQ / 文本确认用，如 K7M2）
	ToolName        string         `json:"toolName"`
	Arguments       map[string]any `json:"arguments"`     // 对外卡片参数（仅模型变更字段）
	ExecArguments   map[string]any `json:"execArguments"` // 冻结完整执行参数（防篡改，只信这里）
	Summary         string         `json:"summary"`
	SessionKey      string         `json:"sessionKey"` // 内部 key：channel:sessionId
	PublicSessionID string         `json:"publicSessionID"`
	Channel         string         `json:"channel"`
	CreatedAt       int64          `json:"createdAt"`
	ExpiresAt       int64          `json:"expiresAt"`
	Status          string         `json:"status"` // pending / processing / done / rejected / expired / void
	ResultType      string         `json:"resultType,omitempty"`
	ResultText      string         `json:"resultText,omitempty"`
	FinishedAt      int64          `json:"finishedAt,omitempty"`

	execSig string `json:"-"`
}

type pendingManager struct {
	mu    sync.Mutex
	path  string
	items map[string]*pendingRecord
	seq   int
}

func newPendingManager(path string) *pendingManager {
	pm := &pendingManager{path: path, items: map[string]*pendingRecord{}}
	pm.loadAndInvalidateOnBoot()
	return pm
}

// loadAndInvalidateOnBoot 重启后保守作废所有未完成 pending，避免重启后状态错乱。
func (pm *pendingManager) loadAndInvalidateOnBoot() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	data, err := os.ReadFile(pm.path)
	if err == nil {
		_ = json.Unmarshal(data, &pm.items)
	}
	if pm.items == nil {
		pm.items = map[string]*pendingRecord{}
	}
	changed := false
	now := time.Now().UnixMilli()
	for _, r := range pm.items {
		if r.Status == "pending" || r.Status == "processing" {
			r.Status = "void"
			r.ResultType = eventMessage
			r.ResultText = "服务重启后原确认已作废，请重新发起操作（未执行任何写操作）"
			changed = true
		}
		if r.execSig == "" && r.ToolName != "" {
			r.execSig = normalizeArgsSignature(r.ToolName, r.ExecArguments)
		}
		// 文件里太老的终态记录直接丢弃（超过 24 小时）
		if r.Status != "pending" && r.Status != "processing" && now-r.ExpiresAt > 24*3600*1000 {
			delete(pm.items, r.ID)
			changed = true
		}
	}
	if changed || err == nil {
		pm.saveLocked()
	}
}

func (pm *pendingManager) saveLocked() {
	if pm.path == "" {
		return
	}
	data, err := json.Marshal(pm.items)
	if err != nil {
		return
	}
	_ = writeFileAtomic(pm.path, data, 0o600)
	_ = os.Chmod(pm.path, 0o600)
}

type pendingConsume struct {
	outcome string // execute / cancelled / expired / duplicate / unknown / processing / void
	rec     *pendingRecord
	extra   []*pendingRecord // 本次顺带过期清理的记录（用于写审计）
}

func (pm *pendingManager) createOrReuseItem(ttl time.Duration, channel, sessionKey, publicSessionID, toolName string, publicArgs, execArgs map[string]any, summary string) (*pendingRecord, bool, []*pendingRecord) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	expired := pm.expireStaleLocked(time.Now().UnixMilli())
	sig := normalizeArgsSignature(toolName, execArgs)
	now := time.Now().UnixMilli()
	for _, r := range pm.items {
		if r.SessionKey == sessionKey && r.Status == "pending" && r.ExpiresAt > now && r.execSig == sig {
			return clonePending(r), false, expired
		}
	}

	pm.seq++
	id := newActionID(time.Now(), pm.seq)
	r := &pendingRecord{
		ID:              id,
		Code:            pm.newShortCodeLocked(),
		ToolName:        toolName,
		Arguments:       deepCopyMap(publicArgs),
		ExecArguments:   deepCopyMap(execArgs),
		Summary:         summary,
		SessionKey:      sessionKey,
		PublicSessionID: publicSessionID,
		Channel:         channel,
		CreatedAt:       now,
		ExpiresAt:       now + ttl.Milliseconds(),
		Status:          "pending",
		execSig:         sig,
	}
	pm.items[id] = r
	pm.saveLocked()
	return clonePending(r), true, expired
}

func clonePending(r *pendingRecord) *pendingRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Arguments = deepCopyMap(r.Arguments)
	cp.ExecArguments = deepCopyMap(r.ExecArguments)
	return &cp
}

func (pm *pendingManager) newShortCodeLocked() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for try := 0; try < 50; try++ {
		var b strings.Builder
		for i := 0; i < 4; i++ {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
			if err != nil {
				b.WriteByte(alphabet[(pm.seq+i+try)%len(alphabet)])
			} else {
				b.WriteByte(alphabet[n.Int64()])
			}
		}
		code := b.String()
		used := false
		for _, r := range pm.items {
			if r.Code == code && r.Status == "pending" {
				used = true
				break
			}
		}
		if !used {
			return code
		}
	}
	return strings.ToUpper(str(pm.seq + 100))
}

// findLatestPending 返回某会话最近一笔未处理 pending（QQ 直接回复「确认」时用）。
func (pm *pendingManager) findLatestPending(sessionKey string) *pendingRecord {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	now := time.Now().UnixMilli()
	var best *pendingRecord
	for _, r := range pm.items {
		if r.SessionKey != sessionKey || r.Status != "pending" || r.ExpiresAt <= now {
			continue
		}
		if best == nil || r.CreatedAt > best.CreatedAt {
			best = r
		}
	}
	return clonePending(best)
}

func (pm *pendingManager) listPending(limit int) []*pendingRecord {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	now := time.Now().UnixMilli()
	out := make([]*pendingRecord, 0, limit)
	for _, r := range pm.items {
		if r.Status == "pending" && r.ExpiresAt > now {
			out = append(out, clonePending(r))
		}
	}
	// 按创建时间倒序（新的在前）
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].CreatedAt > out[i].CreatedAt {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (pm *pendingManager) expireStaleLocked(nowMs int64) []*pendingRecord {
	var expired []*pendingRecord
	changed := false
	for _, r := range pm.items {
		if r.Status == "pending" && r.ExpiresAt <= nowMs {
			r.Status = "expired"
			r.ResultType = eventMessage
			r.ResultText = "该确认已过期，请重新发起操作（未执行任何写操作）"
			expired = append(expired, clonePending(r))
			changed = true
		}
	}
	if changed {
		pm.saveLocked()
	}
	return expired
}

// consume 原子消费/检查 pending。绝不重复执行，忽略客户端传入的 arguments/toolName/summary。
func (pm *pendingManager) consumeItem(refID, channel, sessionKey string, approved bool) pendingConsume {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	now := time.Now().UnixMilli()
	extra := pm.expireStaleLocked(now)

	refID = strings.TrimSpace(refID)
	if refID == "" {
		return pendingConsume{outcome: "unknown", extra: extra}
	}
	var rec *pendingRecord
	if r, ok := pm.items[refID]; ok {
		rec = r
	} else {
		// 支持短编号（Code）：限定同渠道；若指定了 sessionKey 则限定同会话（防跨会话误确认）
		up := strings.ToUpper(refID)
		for _, r := range pm.items {
			if r.Code != up {
				continue
			}
			if channel != "" && r.Channel != channel {
				continue
			}
			if sessionKey != "" && r.SessionKey != sessionKey {
				continue
			}
			rec = r
			break
		}
	}
	if rec == nil {
		return pendingConsume{outcome: "unknown", extra: extra}
	}

	switch rec.Status {
	case "pending":
		// expireStaleLocked 已处理过期，这里双保险
		if rec.ExpiresAt <= now {
			rec.Status = "expired"
			rec.ResultType = eventMessage
			rec.ResultText = "该确认已过期，请重新发起操作（未执行任何写操作）"
			pm.saveLocked()
			return pendingConsume{outcome: "expired", rec: clonePending(rec), extra: extra}
		}
		if !approved {
			rec.Status = "rejected"
			rec.ResultType = eventMessage
			rec.ResultText = "已取消：" + rec.Summary + "（未修改面板任何数据）"
			rec.FinishedAt = now
			pm.saveLocked()
			return pendingConsume{outcome: "cancelled", rec: clonePending(rec), extra: extra}
		}
		rec.Status = "processing"
		pm.saveLocked()
		return pendingConsume{outcome: "execute", rec: clonePending(rec), extra: extra}
	case "processing":
		return pendingConsume{outcome: "processing", rec: clonePending(rec), extra: extra}
	case "expired":
		return pendingConsume{outcome: "expired", rec: clonePending(rec), extra: extra}
	case "void":
		return pendingConsume{outcome: "void", rec: clonePending(rec), extra: extra}
	default: // done / rejected
		return pendingConsume{outcome: "duplicate", rec: clonePending(rec), extra: extra}
	}
}

func (pm *pendingManager) finish(id, resultType, resultText string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	r, ok := pm.items[id]
	if !ok {
		return
	}
	r.Status = "done"
	r.ResultType = resultType
	r.ResultText = truncateRunes(resultText, 2000)
	r.FinishedAt = time.Now().UnixMilli()
	pm.saveLocked()
}

// findLatestForSession 返回该会话最近创建的一条确认记录（不限状态），用于追问/口头确认防误判。
func (pm *pendingManager) findLatestForSession(sessionKey string) *pendingRecord {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	var best *pendingRecord
	for _, r := range pm.items {
		if r.SessionKey != sessionKey {
			continue
		}
		if best == nil || r.CreatedAt > best.CreatedAt {
			best = r
		}
	}
	return clonePending(best)
}

// findRecentExecutedBySig 查找指定会话内最近一段时间内已成功执行过相同参数的 pending（防重复弹卡/重复执行）。
func (pm *pendingManager) findRecentExecutedBySig(sessionKey, execSig string, maxAge time.Duration) *pendingRecord {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	cutoff := time.Now().Add(-maxAge).UnixMilli()
	var best *pendingRecord
	for _, r := range pm.items {
		if r.SessionKey != sessionKey || r.execSig != execSig {
			continue
		}
		if r.Status != "done" || r.ResultType != eventMessage || r.FinishedAt < cutoff {
			continue
		}
		if best == nil || r.FinishedAt > best.FinishedAt {
			best = r
		}
	}
	return clonePending(best)
}

// cleanupTerminal 定期清理超过保留窗口的终态 pending 记录，避免文件无限增长。
func (pm *pendingManager) cleanupTerminal(maxAge time.Duration) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	cutoff := time.Now().Add(-maxAge).UnixMilli()
	changed := false
	for id, r := range pm.items {
		if r.Status != "pending" && r.Status != "processing" {
			// 以 expiresAt 为基准保留 maxAge，兼顾幂等回放窗口
			if r.ExpiresAt < cutoff {
				delete(pm.items, id)
				changed = true
			}
		}
	}
	if changed {
		pm.saveLocked()
	}
}
