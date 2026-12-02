package store

import (
	"encoding/json"
	"time"
)

// TermsVersion 合规协议版本。条款有实质修改时改这个值，
// 已确认过的实例会重新被要求确认一次。
const TermsVersion = "2026-12-01"

// Consent 一次合规确认的记录。写进 system_config（key=terms_consent），
// 属于审计信息：谁、什么时候、用什么方式答应了这个协议。
type Consent struct {
	Version string `json:"version"`
	At      string `json:"at"`
	Node    string `json:"node"`
	Method  string `json:"method"`  // typed=终端手打 / flag=命令行确认
	OSUser  string `json:"os_user"` // 操作系统账号，多实例共用库时能区分
}

// TermsConsent 读取已记录的确认信息；ok=false 表示还没同意过。
func (d *DB) TermsConsent() (Consent, bool) {
	raw := d.GetConfig("terms_consent", "")
	if raw == "" {
		return Consent{}, false
	}
	var c Consent
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Consent{}, false
	}
	return c, true
}

// SaveTermsConsent 落库。同一版本重复确认时保留最早的记录，
// 避免每次重启都刷新时间戳、把「首次同意」的时间抹掉。
func (d *DB) SaveTermsConsent(c Consent) error {
	if c.At == "" {
		c.At = time.Now().Format("2006-01-02 15:04:05")
	}
	if c.Version == "" {
		c.Version = TermsVersion
	}
	if old, ok := d.TermsConsent(); ok && old.Version == c.Version {
		return nil
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return d.SetConfig("terms_consent", string(b))
}
