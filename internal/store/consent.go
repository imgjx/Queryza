package store

import (
	"encoding/json"
	"time"
)

// UsageNoticeVersion 使用提示的版本。提示内容有实质修改时改这个值，
// 已看过旧版本提示的实例会再打印一次。
//
// 注意：这不是「许可协议版本」。本软件按 MIT 许可发布，使用、修改、分发都
// 不需要先同意任何附加条款；这里记的只是「这条提示在某台机器上被打印过」，
// 属于运营留痕，不是授权条件。
const UsageNoticeVersion = "2026-12-03"

// UsageNotice 一条「提示已展示」的记录，写进 system_config（key=usage_notice）。
type UsageNotice struct {
	Version string `json:"version"`
	At      string `json:"at"`
	Node    string `json:"node"`
	Method  string `json:"method"`  // enter=终端回车 / auto=非交互环境自动继续 / flag=命令行跳过
	OSUser  string `json:"os_user"` // 操作系统账号，多实例共用库时能区分
}

// UsageNotice 读取已记录的提示展示信息；ok=false 表示这台实例还没打印过。
func (d *DB) UsageNotice() (UsageNotice, bool) {
	raw := d.GetConfig("usage_notice", "")
	if raw == "" {
		return UsageNotice{}, false
	}
	var n UsageNotice
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		return UsageNotice{}, false
	}
	return n, true
}

// SaveUsageNotice 落库。同一版本重复记录时保留最早的一条。
func (d *DB) SaveUsageNotice(n UsageNotice) error {
	if n.At == "" {
		n.At = time.Now().Format("2006-01-02 15:04:05")
	}
	if n.Version == "" {
		n.Version = UsageNoticeVersion
	}
	if old, ok := d.UsageNotice(); ok && old.Version == n.Version {
		return nil
	}
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return d.SetConfig("usage_notice", string(b))
}
