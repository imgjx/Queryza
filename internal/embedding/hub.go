package embedding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	OfficialBase = "https://huggingface.co"
	MirrorBase   = "https://hf-mirror.com"
)

// Hub 负责模型文件的下载与镜像选择。
// 自动判断网络：先探测 Hugging Face 官方，超时/失败则走 hf-mirror。
type Hub struct {
	dir      string
	endpoint string // auto | official | mirror

	mu         sync.Mutex
	detected   string
	detectedAt time.Time
	client     *http.Client
}

func NewHub(dir, endpoint string) *Hub {
	if endpoint == "" {
		endpoint = "auto"
	}
	return &Hub{
		dir:      dir,
		endpoint: endpoint,
		client:   &http.Client{Timeout: 0},
	}
}

// Base 返回本次应使用的站点地址；kind 为 official / mirror。
func (h *Hub) Base(ctx context.Context, repo string) (string, string) {
	switch h.endpoint {
	case "mirror":
		return MirrorBase, "mirror"
	case "official":
		return OfficialBase, "official"
	}
	h.mu.Lock()
	if h.detected != "" && time.Since(h.detectedAt) < 10*time.Minute {
		base := h.detected
		h.mu.Unlock()
		return base, kindOf(base)
	}
	h.mu.Unlock()

	base := probe(ctx, OfficialBase, repo, 2500*time.Millisecond)
	if base == "" {
		base = probe(ctx, MirrorBase, repo, 4000*time.Millisecond)
	}
	if base == "" {
		// 都探测不通时仍返回镜像：真实下载可能走代理成功，让下载阶段给出具体错误
		base = MirrorBase
	}
	h.mu.Lock()
	h.detected, h.detectedAt = base, time.Now()
	h.mu.Unlock()
	return base, kindOf(base)
}

func kindOf(base string) string {
	if strings.Contains(base, "hf-mirror") {
		return "mirror"
	}
	return "official"
}

func probe(ctx context.Context, base, repo string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/models/"+repo, nil)
	if err != nil {
		return ""
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == 200 {
		return base
	}
	return ""
}

// Meta 记录一次下载结果，写入模型目录，便于后台展示来源与时间。
type Meta struct {
	Model     string    `json:"model"`
	Repo      string    `json:"repo"`
	Endpoint  string    `json:"endpoint"`
	Files     []string  `json:"files"`
	Bytes     int64     `json:"bytes"`
	CreatedAt time.Time `json:"created_at"`
}

// ModelDir 返回模型在本地磁盘的目录。
func (h *Hub) ModelDir(spec *ModelSpec) string {
	return filepath.Join(h.dir, spec.ID)
}

// Local 判断模型文件是否已经完整落盘。
func (h *Hub) Local(spec *ModelSpec) bool {
	dir := h.ModelDir(spec)
	for _, f := range spec.Files {
		if f == "README.md" {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil || st.Size() == 0 {
			return false
		}
	}
	return true
}

// Ensure 确保模型文件存在；缺失则从官方或镜像下载。
// progress 会按文件回报累计进度。
func (h *Hub) Ensure(ctx context.Context, spec *ModelSpec, progress func(FileProgress)) (string, error) {
	dir := h.ModelDir(spec)
	if h.Local(spec) {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base, kind := h.Base(ctx, spec.Repo)

	// 先算总大小，便于展示百分比；拿不到 Content-Length 时按已知体积估算
	total := int64(spec.SizeMB) * 1024 * 1024
	var done int64
	for _, f := range spec.Files {
		p := filepath.Join(dir, f)
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			done += st.Size()
		}
	}

	var lastReport time.Time
	report := func(f string, n, t int64, speed int64, force bool) {
		if progress == nil {
			return
		}
		if !force && time.Since(lastReport) < 350*time.Millisecond {
			return
		}
		lastReport = time.Now()
		progress(FileProgress{File: f, Downloaded: n, Total: t, SpeedBPS: speed})
	}

	for _, f := range spec.Files {
		dst := filepath.Join(dir, f)
		if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
			continue
		}
		optional := f == "README.md" || strings.HasSuffix(f, "/config.json")
		url := strings.TrimRight(base, "/") + "/" + spec.Repo + "/resolve/main/" + f
		n, err := h.fetch(ctx, url, dst, func(cur, size, speed int64) {
			t := total
			if size > 0 {
				// 用当前文件剩余量校正总量
				t = done + size
			}
			report(f, done+cur, t, speed, false)
		})
		if err != nil {
			// 官方失败自动切镜像重试一次
			alt := MirrorBase
			if base == MirrorBase {
				alt = OfficialBase
			}
			altURL := strings.TrimRight(alt, "/") + "/" + spec.Repo + "/resolve/main/" + f
			n2, err2 := h.fetch(ctx, altURL, dst, func(cur, size, speed int64) {
				report(f, done+cur, done+size, speed, false)
			})
			if err2 != nil {
				if optional {
					os.Remove(dst)
					continue
				}
				return "", fmt.Errorf("下载 %s 失败（官方与镜像均不可用）: %v", f, err2)
			}
			n = n2
			base, kind = alt, kindOf(alt)
		}
		done += n
		report(f, done, total, 0, true)
	}

	if !h.Local(spec) {
		return "", errors.New("模型文件不完整，请检查网络后重试")
	}
	meta := Meta{Model: spec.ID, Repo: spec.Repo, Endpoint: kind, Files: spec.Files, Bytes: done, CreatedAt: time.Now()}
	if b, err := json.MarshalIndent(meta, "", "  "); err == nil {
		os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644)
	}
	if progress != nil {
		progress(FileProgress{File: "", Downloaded: done, Total: done, Done: true})
	}
	return dir, nil
}

// fetch 下载单个文件到 dst，先写 .part 再原子重命名。
func (h *Hub) fetch(ctx context.Context, url, dst string, onProgress func(cur, size, speed int64)) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "Queryza/0.2 (+https://github.com/imgjx/Queryza)")
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	var cur int64
	size := resp.ContentLength
	start := time.Now()
	last := start
	var lastBytes int64
	var speed int64
	buf := make([]byte, 256*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return cur, werr
			}
			cur += int64(n)
			if time.Since(last) > 500*time.Millisecond {
				dt := time.Since(last).Seconds()
				speed = int64(float64(cur-lastBytes) / dt)
				last, lastBytes = time.Now(), cur
				if onProgress != nil {
					onProgress(cur, size, speed)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return cur, rerr
		}
	}
	if err := out.Close(); err != nil {
		return cur, err
	}
	if size > 0 && cur != size {
		return cur, fmt.Errorf("文件长度不一致: %d/%d", cur, size)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return cur, err
	}
	if onProgress != nil {
		onProgress(cur, cur, 0)
	}
	return cur, nil
}
