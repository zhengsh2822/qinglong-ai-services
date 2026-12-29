package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Audit 以 JSON Lines 按天滚动记录每一次工具尝试执行与确认结果。
// 文件名：audit-YYYY-MM-DD.jsonl（0600），同时维护 audit.jsonl 软链/副本供旧入口查看。
type Audit struct {
	mu            sync.Mutex
	dir           string
	compatPath    string
	retentionDays int
	knownSecrets  []string
	lastCleanup   time.Time
	symlinkOK     bool
}

var auditDayFileRe = regexp.MustCompile(`^audit-(\d{4}-\d{2}-\d{2})\.jsonl$`)

func newAudit(path string, retentionDays int, knownSecrets []string) *Audit {
	if retentionDays <= 0 {
		retentionDays = 10
	}
	dir := filepath.Dir(path)
	a := &Audit{
		dir:           dir,
		compatPath:    path,
		retentionDays: retentionDays,
		knownSecrets:  knownSecrets,
	}
	// 探测软链能力：支持则 audit.jsonl 始终指向当天文件（避免双写膨胀）
	if err := os.MkdirAll(dir, 0o700); err == nil {
		today := filepath.Join(dir, "audit-2006-01-01.jsonl") // 临时探测用固定名后立即清理
		tmpLink := filepath.Join(dir, ".audit-probe-link")
		_ = os.Remove(tmpLink)
		_ = os.WriteFile(today, nil, 0o600)
		if os.Symlink(today, tmpLink) == nil {
			a.symlinkOK = true
			_ = os.Remove(tmpLink)
		}
		_ = os.Remove(today)
	}
	return a
}

func (a *Audit) SetKnownSecrets(secrets []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.knownSecrets = secrets
}

func (a *Audit) dayPath(day string) string {
	return filepath.Join(a.dir, "audit-"+day+".jsonl")
}

func (a *Audit) log(entry map[string]any) {
	if a == nil || a.dir == "" {
		return
	}
	now := time.Now()
	day := now.Format("2006-01-02")

	// 结构化脱敏（生成 <redacted len=N>），再做已知 secret 字面量与 KV 正则兜底
	clean := redactValue("", entry).(map[string]any)
	clean["ts"] = now.Format(time.RFC3339)
	clean["tsMs"] = now.UnixMilli()
	data, err := json.Marshal(clean)
	if err != nil {
		return
	}
	text := strings.ReplaceAll(string(data), "\n", " ")
	// 保留已生成的 <redacted len=N>，同时对嵌套 JSON 字符串与已知 secret 做完整兜底脱敏
	text = redactPreservingMarkers(text, a.knownSecretsSnapshot()...)
	line := []byte(text + "\n")

	a.mu.Lock()
	defer a.mu.Unlock()

	target := a.dayPath(day)
	writeLineToFile(target, line)
	_ = os.Chmod(target, 0o600)

	if a.compatPath != "" {
		if a.symlinkOK {
			// 跨天时更新软链指向新一天
			if cur, err := os.Readlink(a.compatPath); err != nil || cur != target {
				_ = os.Remove(a.compatPath)
				_ = os.Symlink(target, a.compatPath)
			}
		} else if a.compatPath != target {
			// Windows / 不支持软链环境回退双写，保持 /api/audit 可读
			writeLineToFile(a.compatPath, line)
			_ = os.Chmod(a.compatPath, 0o600)
		}
	}

	if now.Sub(a.lastCleanup) > time.Hour {
		a.cleanupLocked(now)
		a.lastCleanup = now
	}
}

func (a *Audit) knownSecretsSnapshot() []string {
	out := make([]string, len(a.knownSecrets))
	copy(out, a.knownSecrets)
	return out
}

func writeLineToFile(path string, line []byte) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(line)
}

func (a *Audit) cleanupLocked(now time.Time) {
	files, err := filepath.Glob(filepath.Join(a.dir, "audit-*.jsonl"))
	if err != nil {
		return
	}
	cutoff := now.AddDate(0, 0, -a.retentionDays).Format("2006-01-02")
	for _, f := range files {
		m := auditDayFileRe.FindStringSubmatch(filepath.Base(f))
		if len(m) == 2 && m[1] < cutoff {
			_ = os.Remove(f)
		}
	}
}

// readAuditRecords 读取审计记录（最新在前）。date 为空时从最近几天滚动汇总最多 limit 条。
func readAuditRecords(dir, date string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	var days []string
	if strings.TrimSpace(date) != "" {
		d := strings.TrimSpace(date)
		if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(d) {
			return nil, os.ErrInvalid
		}
		days = []string{d}
	} else {
		now := time.Now()
		for i := 0; i < 7; i++ {
			days = append(days, now.AddDate(0, 0, -i).Format("2006-01-02"))
		}
	}

	out := make([]map[string]any, 0, limit)
	for _, day := range days {
		path := filepath.Join(dir, "audit-"+day+".jsonl")
		tail, err := tailFile(path, limit*2+10)
		if err != nil || strings.TrimSpace(tail) == "" {
			continue
		}
		lines := strings.Split(strings.TrimSpace(tail), "\n")
		// 倒序（最新在前）
		for i := len(lines) - 1; i >= 0 && len(out) < limit; i-- {
			var m map[string]any
			if json.Unmarshal([]byte(lines[i]), &m) == nil {
				out = append(out, m)
			}
		}
		if len(out) >= limit || date != "" {
			break
		}
	}
	if out == nil {
		out = []map[string]any{}
	}
	// 跨天合并时按 tsMs 严格倒序
	sort.SliceStable(out, func(i, j int) bool {
		ti, _ := out[i]["tsMs"].(float64)
		tj, _ := out[j]["tsMs"].(float64)
		return ti > tj
	})
	return out, nil
}
