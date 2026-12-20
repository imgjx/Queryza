package embedding

import (
	"archive/zip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Tensor 是行主序的张量。量化后 Data 置空，改用 Q（int8 + 每行 scale）。
type Tensor struct {
	Shape []int
	Data  []float32
	Q     *QTensor
	// pool 复用反量化缓冲，避免每次前向都分配整层矩阵
	pool sync.Pool
}

// QTensor 是分块对称量化的 int8 权重：value ≈ Data[i] * Scale[i/Block + row*nblocks]。
// 按 64 个元素一块而不是整行一个 scale，768 维模型的误差能从 1% 降到 0.3% 以内；
// 额外存储只有每块一个 float32（约 0.06 字节/元素）。
// Block==0 表示按行量化（模型自带的量化权重用这种）。
type QTensor struct {
	Shape []int
	Data  []int8 // int4 时为打包字节：低 4 位是偶数下标，高 4 位是奇数下标
	Scale []float32
	Block int
	// Bits 是量化位宽：8（默认）或 4。0 兼容旧数据，按 8 处理。
	Bits int
}

// qBlock 是量化分块大小，32 的倍数便于反量化时展开。
const qBlock = 64

// qBlock4 是 4bit 的分块大小：位宽只有 15 级，块要更小才能压住误差。
const qBlock4 = 16

func qBlocks(cols int) int { return (cols + qBlock - 1) / qBlock }

func qBlocksN(cols, block int) int { return (cols + block - 1) / block }

// quantSkip 标记不能量化的张量：词向量按 id 直接查表，whitening 矩阵也按行直读，
// 量化后需要额外反量化，收益不如保持 float32。
func quantSkip(name string) bool {
	n := strings.ToLower(name)
	for _, k := range []string{"emb", "embedding", "whiten"} {
		if strings.Contains(n, k) {
			return true
		}
	}
	return false
}

// Quantize 就地量化，bits 支持 8 或 4，返回量化了多少个张量。
// 阈值 16384 个元素：太小的矩阵量化收益抵不过反量化的开销。
func (w *Weights) Quantize(bits int) int {
	if bits != 4 {
		bits = 8
	}
	n := 0
	for name, t := range w.Tensors {
		if t.Q != nil || len(t.Shape) != 2 || len(t.Data) == 0 || quantSkip(name) {
			continue
		}
		rows, cols := t.Shape[0], t.Shape[1]
		if rows <= 0 || cols <= 0 || rows*cols != len(t.Data) || rows*cols < 16384 {
			continue
		}
		if bits == 4 {
			t.Q = quantizeRows4(t.Data, rows, cols)
		} else {
			t.Q = quantizeRows(t.Data, rows, cols)
		}
		t.Data = nil
		n++
	}
	return n
}

func quantizeRows(data []float32, rows, cols int) *QTensor {
	nb := qBlocks(cols)
	q := &QTensor{Shape: []int{rows, cols}, Data: make([]int8, len(data)),
		Scale: make([]float32, rows*nb), Block: qBlock, Bits: 8}
	for r := 0; r < rows; r++ {
		row := data[r*cols : (r+1)*cols]
		out := q.Data[r*cols : (r+1)*cols]
		for b := 0; b < nb; b++ {
			lo := b * qBlock
			hi := lo + qBlock
			if hi > cols {
				hi = cols
			}
			seg := row[lo:hi]
			var maxAbs float32
			for _, v := range seg {
				if v < 0 {
					v = -v
				}
				if v > maxAbs {
					maxAbs = v
				}
			}
			if maxAbs == 0 {
				q.Scale[r*nb+b] = 1
				continue
			}
			scale := maxAbs / 127
			q.Scale[r*nb+b] = scale
			inv := 1 / scale
			for i, v := range seg {
				x := math.Round(float64(v * inv))
				if x > 127 {
					x = 127
				} else if x < -127 {
					x = -127
				}
				out[lo+i] = int8(x)
			}
		}
	}
	return q
}

// quantizeRows4 做 4bit 分组量化：每 32 个元素一块，块内对称量化到 [-7,7]，
// 两个值打包进一个字节。常驻内存只有 fp32 的 1/8，适合内存紧张的边缘设备。
func quantizeRows4(data []float32, rows, cols int) *QTensor {
	block := qBlock4
	nb := qBlocksN(cols, block)
	half := (cols + 1) / 2
	q := &QTensor{Shape: []int{rows, cols}, Data: make([]int8, rows*half),
		Scale: make([]float32, rows*nb), Block: block, Bits: 4}
	for r := 0; r < rows; r++ {
		row := data[r*cols : (r+1)*cols]
		out := q.Data[r*half : (r+1)*half]
		for b := 0; b < nb; b++ {
			lo := b * block
			hi := lo + block
			if hi > cols {
				hi = cols
			}
			seg := row[lo:hi]
			var maxAbs float32
			for _, v := range seg {
				if v < 0 {
					v = -v
				}
				if v > maxAbs {
					maxAbs = v
				}
			}
			if maxAbs == 0 {
				q.Scale[r*nb+b] = 1
				continue
			}
			scale := maxAbs / 7
			q.Scale[r*nb+b] = scale
			inv := 1 / scale
			for i, v := range seg {
				x := math.Round(float64(v * inv))
				if x > 7 {
					x = 7
				} else if x < -7 {
					x = -7
				}
				nib := byte(int8(x) + 8) // 0..15，8 表示 0
				gi := lo + i             // 全局列下标：块起点是 64 的倍数，直接映射到打包字节
				if gi%2 == 0 {
					out[gi/2] = int8(nib)
				} else {
					out[gi/2] = int8(byte(out[gi/2]) | (nib << 4))
				}
			}
		}
	}
	return q
}

// ApplyQuantOverlay 用模型自带的量化权重覆盖同名张量。
// 约定：`<name>` 为 I8（int8），`<name>.scale` 为 F32（每行一个 scale）。
// 返回成功套用的张量数；文件缺失或格式不符时静默返回 0，由本地量化兜底。
func (w *Weights) ApplyQuantOverlay(dir, file string) int {
	if dir == "" || file == "" {
		return 0
	}
	overlay := map[string]*Tensor{}
	if err := loadSafetensors(filepath.Join(dir, file), overlay); err != nil {
		return 0
	}
	n := 0
	for name, q := range overlay {
		if q.Q == nil || len(q.Shape) != 2 || quantSkip(name) {
			continue
		}
		sc, ok := overlay[name+".scale"]
		if !ok || len(sc.Data) < q.Shape[0] {
			continue
		}
		t, ok := w.Tensors[name]
		if !ok {
			continue
		}
		t.Q = &QTensor{Shape: append([]int{}, q.Shape...), Data: q.Q.Data,
			Scale: append([]float32{}, sc.Data[:q.Shape[0]]...), Block: 0, Bits: 8}
		t.Data = nil
		n++
	}
	return n
}

// Weights 是模型权重与配置的集合。
type Weights struct {
	Tensors map[string]*Tensor
	Config  map[string]interface{}
}

// Get 兼容不同导出器的前缀（bert. / model. / module.），按名称查找。
func (w *Weights) Get(name string) *Tensor {
	if t, ok := w.Tensors[name]; ok {
		return t
	}
	for _, p := range []string{"model.", "bert.", "module.", "encoder."} {
		if t, ok := w.Tensors[p+name]; ok {
			return t
		}
	}
	var hit *Tensor
	for k, t := range w.Tensors {
		if k == name || strings.HasSuffix(k, "."+name) {
			if hit != nil {
				return nil
			}
			hit = t
		}
	}
	return hit
}

func (w *Weights) Int(key string, def int) int {
	v, ok := w.Config[key]
	if !ok {
		return def
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case float32:
		return int(x)
	case int64:
		return int(x)
	case int:
		return x
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return def
}

func (w *Weights) Float(key string, def float64) float64 {
	if v, ok := w.Config[key]; ok {
		switch x := v.(type) {
		case float64:
			return x
		case int64:
			return float64(x)
		case int:
			return float64(x)
		}
	}
	return def
}

func (w *Weights) Str(key, def string) string {
	if v, ok := w.Config[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return def
}

// LoadWeights 按模型目录里的文件自动选择加载器。
func LoadWeights(dir string, spec *ModelSpec) (*Weights, error) {
	w := &Weights{Tensors: map[string]*Tensor{}, Config: map[string]interface{}{}}
	if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		var cfg map[string]interface{}
		if json.Unmarshal(b, &cfg) == nil {
			w.Config = cfg
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "1_Pooling", "config.json")); err == nil {
		var p map[string]interface{}
		if json.Unmarshal(b, &p) == nil {
			if v, ok := p["pooling_mode_cls_token"].(bool); ok && v {
				w.Config["_pooling"] = "cls"
			}
			if v, ok := p["pooling_mode_mean_tokens"].(bool); ok && v {
				w.Config["_pooling"] = "mean"
			}
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "model.safetensors")); err == nil {
		if err := loadSafetensors(filepath.Join(dir, "model.safetensors"), w.Tensors); err != nil {
			return nil, err
		}
		return w, nil
	}
	for _, name := range []string{"pytorch_model.bin", "model.pt"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		tensors, cfg, err := loadTorch(p)
		if err != nil {
			return nil, err
		}
		for k, v := range tensors {
			w.Tensors[k] = v
		}
		for k, v := range cfg {
			w.Config[k] = v
		}
		return w, nil
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".bin") || strings.HasSuffix(e.Name(), ".pt") {
			tensors, cfg, err := loadTorch(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			for k, v := range tensors {
				w.Tensors[k] = v
			}
			for k, v := range cfg {
				w.Config[k] = v
			}
			return w, nil
		}
	}
	return nil, errors.New("未找到模型权重文件（model.safetensors / pytorch_model.bin / model.pt）")
}

// ---------- safetensors ----------

func loadSafetensors(path string, out map[string]*Tensor) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var n uint64
	if err := binary.Read(f, binary.LittleEndian, &n); err != nil {
		return err
	}
	if n == 0 || n > uint64(st.Size()) || n > 100<<20 {
		return errors.New("safetensors 头部长度非法")
	}
	hdr := make([]byte, n)
	if _, err := io.ReadFull(f, hdr); err != nil {
		return err
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(hdr, &meta); err != nil {
		return err
	}
	type item struct {
		name  string
		dtype string
		shape []int
		begin int64
		end   int64
	}
	var items []item
	for name, raw := range meta {
		if name == "__metadata__" {
			continue
		}
		var h struct {
			DType   string  `json:"dtype"`
			Shape   []int   `json:"shape"`
			Offsets []int64 `json:"data_offsets"`
		}
		if json.Unmarshal(raw, &h) != nil || len(h.Offsets) != 2 {
			continue
		}
		items = append(items, item{name: name, dtype: h.DType, shape: h.Shape, begin: h.Offsets[0], end: h.Offsets[1]})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].begin < items[j].begin })
	dataStart := int64(8 + n)
	dataSize := st.Size() - dataStart
	if dataSize < 0 {
		return errors.New("safetensors 头部超出文件长度")
	}
	for _, it := range items {
		if it.begin < 0 || it.end < it.begin {
			return fmt.Errorf("张量 %s 的 data_offsets 非法", it.name)
		}
		size := it.end - it.begin
		if size == 0 {
			continue
		}
		if it.end > dataSize || size > 1<<30 {
			return fmt.Errorf("张量 %s 的数据区间非法", it.name)
		}
		buf := make([]byte, size)
		if _, err := f.ReadAt(buf, dataStart+it.begin); err != nil {
			return fmt.Errorf("读取 %s: %w", it.name, err)
		}
		if isInt8Dtype(it.dtype) {
			q := make([]int8, len(buf))
			for i, b := range buf {
				q[i] = int8(b)
			}
			out[it.name] = &Tensor{Shape: it.shape, Q: &QTensor{Shape: it.shape, Data: q}}
			continue
		}
		vals, err := decodeFloats(buf, it.dtype)
		if err != nil {
			continue
		}
		out[it.name] = &Tensor{Shape: it.shape, Data: vals}
	}
	return nil
}

func isInt8Dtype(dtype string) bool {
	switch strings.ToUpper(dtype) {
	case "I8", "INT8":
		return true
	}
	return false
}

func decodeFloats(buf []byte, dtype string) ([]float32, error) {
	switch strings.ToUpper(dtype) {
	case "F32", "FLOAT32", "FLOAT":
		out := make([]float32, len(buf)/4)
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
		}
		return out, nil
	case "F16", "FLOAT16":
		out := make([]float32, len(buf)/2)
		for i := range out {
			out[i] = halfToFloat(binary.LittleEndian.Uint16(buf[i*2:]))
		}
		return out, nil
	case "F64", "FLOAT64", "DOUBLE":
		out := make([]float32, len(buf)/8)
		for i := range out {
			out[i] = float32(math.Float64frombits(binary.LittleEndian.Uint64(buf[i*8:])))
		}
		return out, nil
	}
	return nil, fmt.Errorf("不支持的权重类型 %s", dtype)
}

func halfToFloat(h uint16) float32 {
	sign := uint32(h&0x8000) << 16
	exp := (h >> 10) & 0x1F
	frac := uint32(h & 0x3FF)
	var bits uint32
	switch {
	case exp == 0:
		if frac == 0 {
			bits = sign
		} else {
			e := uint32(127 - 15 + 1)
			for frac&0x400 == 0 {
				frac <<= 1
				e--
			}
			frac &= 0x3FF
			bits = sign | e<<23 | frac<<13
		}
	case exp == 0x1F:
		bits = sign | 0x7F800000 | frac<<13
	default:
		bits = sign | (uint32(exp)+112)<<23 | frac<<13
	}
	return math.Float32frombits(bits)
}

// ---------- PyTorch (.pt / .bin) ----------

type storageRef struct {
	Key   string
	Class string
	Numel int
}

type globalVal struct{ Mod, Name string }

type markVal struct{}

type pickler struct {
	b      []byte
	pos    int
	stack  []interface{}
	memo   map[int]interface{}
	prefix string
	zr     *zip.ReadCloser
	cache  map[string][]float32
}

func loadTorch(path string) (tensors map[string]*Tensor, cfg map[string]interface{}, err error) {
	// 权重文件可能损坏或被替换：解析任意切片越界都转成错误，不能让进程 panic
	defer func() {
		if r := recover(); r != nil {
			tensors, cfg, err = nil, nil, fmt.Errorf("权重文件解析失败: %v", r)
		}
	}()
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, nil, fmt.Errorf("打开权重文件: %w", err)
	}
	defer zr.Close()
	var pkl *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "data.pkl") {
			pkl = f
			break
		}
	}
	if pkl == nil {
		return nil, nil, errors.New("不是合法的 PyTorch 权重文件（缺少 data.pkl）")
	}
	if pkl.UncompressedSize64 > 256<<20 {
		return nil, nil, errors.New("data.pkl 体积超过上限")
	}
	rc, err := pkl.Open()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(rc, (256<<20)+1))
	rc.Close()
	if err != nil {
		return nil, nil, err
	}
	if len(data) > 256<<20 {
		return nil, nil, errors.New("data.pkl 体积超过上限")
	}
	p := &pickler{b: data, memo: map[int]interface{}{}, cache: map[string][]float32{}, zr: zr}
	if i := strings.LastIndex(pkl.Name, "/"); i > 0 {
		p.prefix = pkl.Name[:i+1]
	}
	v, err := p.run()
	if err != nil {
		return nil, nil, err
	}
	root, ok := v.(map[string]interface{})
	if !ok {
		return nil, nil, errors.New("权重文件顶层不是字典")
	}
	tensors = map[string]*Tensor{}
	cfg = map[string]interface{}{}
	for k, val := range root {
		switch x := val.(type) {
		case *Tensor:
			tensors[k] = x
		case map[string]interface{}:
			if k == "model" || k == "state_dict" {
				for kk, vv := range x {
					if t, ok := vv.(*Tensor); ok {
						tensors[kk] = t
					}
				}
			} else if k == "cfg" || k == "config" {
				for kk, vv := range x {
					cfg[kk] = vv
				}
			}
		}
	}
	if len(tensors) == 0 {
		return nil, nil, errors.New("权重文件里没有张量")
	}
	return tensors, cfg, nil
}

func (p *pickler) run() (interface{}, error) {
	for p.pos < len(p.b) {
		op := p.b[p.pos]
		p.pos++
		switch op {
		case 0x80: // PROTO
			p.pos++
		case 0x95: // FRAME
			p.pos += 8
		case 0x2E: // STOP
			if len(p.stack) == 0 {
				return nil, errors.New("pickle 栈为空")
			}
			return p.stack[len(p.stack)-1], nil
		case 0x28: // MARK
			p.stack = append(p.stack, markVal{})
		case 0x29: // EMPTY_TUPLE
			p.stack = append(p.stack, []interface{}{})
		case 0x7D: // EMPTY_DICT
			p.stack = append(p.stack, map[string]interface{}{})
		case 0x5D: // EMPTY_LIST
			p.stack = append(p.stack, &[]interface{}{})
		case 0x5B: // LIST
			items, err := p.popMark()
			if err != nil {
				return nil, err
			}
			l := items
			p.stack = append(p.stack, &l)
		case 0x74: // TUPLE
			items, err := p.popMark()
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, items)
		case 0x85, 0x86, 0x87: // TUPLE1/2/3
			n := int(op - 0x84)
			if len(p.stack) < n {
				return nil, errors.New("pickle 栈不足")
			}
			items := append([]interface{}{}, p.stack[len(p.stack)-n:]...)
			p.stack = p.stack[:len(p.stack)-n]
			p.stack = append(p.stack, items)
		case 0x58: // BINUNICODE
			s, err := p.readString(4)
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, s)
		case 0x8C: // SHORT_BINUNICODE
			s, err := p.readString(1)
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, s)
		case 0x8D: // BINUNICODE8
			s, err := p.readString(8)
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, s)
		case 0x55, 0x54: // SHORT_BINSTRING / BINSTRING (py2)
			n := 1
			if op == 0x54 {
				n = 4
			}
			s, err := p.readString(n)
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, s)
		case 0x71: // BINPUT
			if p.pos >= len(p.b) {
				return nil, io.ErrUnexpectedEOF
			}
			idx := int(p.b[p.pos])
			p.pos++
			p.memo[idx] = p.top()
		case 0x72: // LONG_BINPUT
			if p.pos+4 > len(p.b) {
				return nil, io.ErrUnexpectedEOF
			}
			idx := int(binary.LittleEndian.Uint32(p.b[p.pos:]))
			p.pos += 4
			p.memo[idx] = p.top()
		case 0x94: // MEMOIZE
			p.memo[len(p.memo)] = p.top()
		case 0x68: // BINGET
			if p.pos >= len(p.b) {
				return nil, io.ErrUnexpectedEOF
			}
			p.stack = append(p.stack, p.memo[int(p.b[p.pos])])
			p.pos++
		case 0x6A: // LONG_BINGET
			if p.pos+4 > len(p.b) {
				return nil, io.ErrUnexpectedEOF
			}
			p.stack = append(p.stack, p.memo[int(binary.LittleEndian.Uint32(p.b[p.pos:]))])
			p.pos += 4
		case 0x63: // GLOBAL
			mod, err := p.readLine()
			if err != nil {
				return nil, err
			}
			name, err := p.readLine()
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, globalVal{mod, name})
		case 0x93: // STACK_GLOBAL
			name := p.popString()
			mod := p.popString()
			p.stack = append(p.stack, globalVal{mod, name})
		case 0x4B: // BININT1
			p.stack = append(p.stack, int64(p.b[p.pos]))
			p.pos++
		case 0x4D: // BININT2
			p.stack = append(p.stack, int64(binary.LittleEndian.Uint16(p.b[p.pos:])))
			p.pos += 2
		case 0x4A: // BININT
			p.stack = append(p.stack, int64(int32(binary.LittleEndian.Uint32(p.b[p.pos:]))))
			p.pos += 4
		case 0x47: // BINFLOAT（大端）
			p.stack = append(p.stack, math.Float64frombits(binary.BigEndian.Uint64(p.b[p.pos:])))
			p.pos += 8
		case 0x88: // NEWTRUE
			p.stack = append(p.stack, true)
		case 0x89: // NEWFALSE
			p.stack = append(p.stack, false)
		case 0x4E: // NONE
			p.stack = append(p.stack, nil)
		case 0x51: // BINPERSID
			ref, err := p.persid()
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, ref)
		case 0x52: // REDUCE
			args := p.pop()
			fn := p.pop()
			v, err := p.reduce(fn, args)
			if err != nil {
				return nil, err
			}
			p.stack = append(p.stack, v)
		case 0x62: // BUILD
			state := p.pop()
			inst := p.top()
			if m, ok := inst.(map[string]interface{}); ok {
				if sm, ok := state.(map[string]interface{}); ok {
					for k, v := range sm {
						m[k] = v
					}
				}
			}
			_ = state
		case 0x73: // SETITEM
			val := p.pop()
			key := p.pop()
			p.setItem(key, val)
		case 0x75: // SETITEMS
			items, err := p.popMark()
			if err != nil {
				return nil, err
			}
			for i := 0; i+1 < len(items); i += 2 {
				p.setItem(items[i], items[i+1])
			}
		case 0x61: // APPEND
			val := p.pop()
			if l, ok := p.top().(*[]interface{}); ok {
				*l = append(*l, val)
			}
		case 0x65: // APPENDS
			items, err := p.popMark()
			if err != nil {
				return nil, err
			}
			if l, ok := p.top().(*[]interface{}); ok {
				*l = append(*l, items...)
			}
		case 0x42: // BINBYTES
			if p.pos+4 > len(p.b) {
				return nil, io.ErrUnexpectedEOF
			}
			n := int(binary.LittleEndian.Uint32(p.b[p.pos:]))
			p.pos += 4 + n
		case 0x43: // SHORT_BINBYTES
			n := int(p.b[p.pos])
			p.pos += 1 + n
		case 0x8E: // BINBYTES8
			if p.pos+8 > len(p.b) {
				return nil, io.ErrUnexpectedEOF
			}
			n := int(binary.LittleEndian.Uint64(p.b[p.pos:]))
			p.pos += 8 + n
		case 0x82: // LONG1
			n := int(p.b[p.pos])
			p.pos++
			p.stack = append(p.stack, readLong(p.b[p.pos:p.pos+n]))
			p.pos += n
		case 0x83: // LONG4
			n := int(int32(binary.LittleEndian.Uint32(p.b[p.pos:])))
			p.pos += 4
			p.stack = append(p.stack, readLong(p.b[p.pos:p.pos+n]))
			p.pos += n
		case 0x4C: // LONG (py2)
			s, err := p.readLine()
			if err != nil {
				return nil, err
			}
			var v int64
			fmt.Sscan(strings.TrimSuffix(s, "L"), &v)
			p.stack = append(p.stack, v)
		case 0x8F: // EMPTY_SET
			p.stack = append(p.stack, map[string]interface{}{})
		case 0x81: // NEWOBJ
			args := p.pop()
			cls := p.pop()
			_ = cls
			_ = args
			p.stack = append(p.stack, map[string]interface{}{})
		default:
			return nil, fmt.Errorf("不支持的 pickle 操作码 0x%02x（位置 %d）", op, p.pos-1)
		}
	}
	return nil, errors.New("pickle 缺少 STOP")
}

func (p *pickler) readString(nbytes int) (string, error) {
	if p.pos+nbytes > len(p.b) {
		return "", io.ErrUnexpectedEOF
	}
	var n int
	switch nbytes {
	case 1:
		n = int(p.b[p.pos])
	case 4:
		n = int(binary.LittleEndian.Uint32(p.b[p.pos:]))
	case 8:
		n = int(binary.LittleEndian.Uint64(p.b[p.pos:]))
	}
	p.pos += nbytes
	if p.pos+n > len(p.b) {
		return "", io.ErrUnexpectedEOF
	}
	s := string(p.b[p.pos : p.pos+n])
	p.pos += n
	return s, nil
}

func (p *pickler) readLine() (string, error) {
	i := strings.IndexByte(string(p.b[p.pos:]), '\n')
	if i < 0 {
		return "", io.ErrUnexpectedEOF
	}
	s := string(p.b[p.pos : p.pos+i])
	p.pos += i + 1
	return s, nil
}

func (p *pickler) top() interface{} {
	if len(p.stack) == 0 {
		return nil
	}
	return p.stack[len(p.stack)-1]
}

func (p *pickler) pop() interface{} {
	if len(p.stack) == 0 {
		return nil
	}
	v := p.stack[len(p.stack)-1]
	p.stack = p.stack[:len(p.stack)-1]
	return v
}

func (p *pickler) popString() string {
	s, _ := p.pop().(string)
	return s
}

func (p *pickler) popMark() ([]interface{}, error) {
	for i := len(p.stack) - 1; i >= 0; i-- {
		if _, ok := p.stack[i].(markVal); ok {
			items := append([]interface{}{}, p.stack[i+1:]...)
			p.stack = p.stack[:i]
			return items, nil
		}
	}
	return nil, errors.New("pickle 缺少 MARK")
}

func (p *pickler) setItem(key, val interface{}) {
	m, ok := p.top().(map[string]interface{})
	if !ok {
		return
	}
	ks, ok := key.(string)
	if !ok {
		ks = fmt.Sprint(key)
	}
	m[ks] = val
}

func (p *pickler) persid() (interface{}, error) {
	v := p.pop()
	if sr, ok := v.(storageRef); ok {
		return sr, nil
	}
	items, ok := v.([]interface{})
	if !ok || len(items) < 3 {
		return nil, errors.New("无法解析 PERSID")
	}
	ref := storageRef{}
	if g, ok := items[1].(globalVal); ok {
		ref.Class = g.Name
	}
	if s, ok := items[2].(string); ok {
		ref.Key = s
	}
	if n, ok := items[len(items)-1].(int64); ok {
		ref.Numel = int(n)
	}
	return ref, nil
}

func (p *pickler) reduce(fn, args interface{}) (interface{}, error) {
	g, _ := fn.(globalVal)
	argList, _ := args.([]interface{})
	name := g.Name
	switch name {
	case "_rebuild_tensor_v2", "_rebuild_tensor":
		return p.rebuildTensor(argList)
	case "OrderedDict":
		return map[string]interface{}{}, nil
	case "FloatStorage", "DoubleStorage", "HalfStorage":
		return storageRef{Class: name}, nil
	}
	if strings.HasSuffix(name, "Storage") {
		return storageRef{Class: name}, nil
	}
	if g.Mod == "collections" && name == "OrderedDict" {
		return map[string]interface{}{}, nil
	}
	return map[string]interface{}{}, nil
}

func (p *pickler) rebuildTensor(args []interface{}) (interface{}, error) {
	if len(args) < 4 {
		return nil, errors.New("张量参数不足")
	}
	ref, ok := args[0].(storageRef)
	if !ok {
		return nil, errors.New("张量缺少 storage")
	}
	offset := toInt(args[1])
	shape := toInts(args[2])
	stride := toInts(args[3])
	data, err := p.storage(ref)
	if err != nil {
		return nil, err
	}
	n := 1
	for _, d := range shape {
		n *= d
	}
	if n < 0 || n > 100_000_000 {
		return nil, fmt.Errorf("张量尺寸异常: %v", shape)
	}
	out := make([]float32, n)
	if len(shape) == 0 {
		if offset >= 0 && offset < len(data) {
			out[0] = data[offset]
		}
		return &Tensor{Shape: shape, Data: out}, nil
	}
	// 连续张量直接切片
	contiguous := true
	expect := 1
	for i := len(shape) - 1; i >= 0; i-- {
		if stride[i] != expect {
			contiguous = false
			break
		}
		expect *= shape[i]
	}
	if contiguous {
		end := offset + n
		if offset < 0 || end > len(data) {
			return nil, errors.New("张量越界")
		}
		copy(out, data[offset:end])
		return &Tensor{Shape: shape, Data: out}, nil
	}
	idx := make([]int, len(shape))
	for i := 0; i < n; i++ {
		src := offset
		for d := range shape {
			src += idx[d] * stride[d]
		}
		if src >= 0 && src < len(data) {
			out[i] = data[src]
		}
		for d := len(shape) - 1; d >= 0; d-- {
			idx[d]++
			if idx[d] < shape[d] {
				break
			}
			idx[d] = 0
		}
	}
	return &Tensor{Shape: shape, Data: out}, nil
}

func (p *pickler) storage(ref storageRef) ([]float32, error) {
	if v, ok := p.cache[ref.Key]; ok {
		return v, nil
	}
	name := p.prefix + "data/" + ref.Key
	var file *zip.File
	for _, f := range p.zr.File {
		if f.Name == name {
			file = f
			break
		}
	}
	if file == nil {
		return nil, fmt.Errorf("权重文件缺少 storage %s", ref.Key)
	}
	if file.UncompressedSize64 > 1<<30 {
		return nil, fmt.Errorf("权重存储 %s 体积超过上限", ref.Key)
	}
	rc, err := file.Open()
	if err != nil {
		return nil, err
	}
	buf, err := io.ReadAll(io.LimitReader(rc, (1<<30)+1))
	rc.Close()
	if err != nil {
		return nil, err
	}
	if len(buf) > 1<<30 {
		return nil, fmt.Errorf("权重存储 %s 体积超过上限", ref.Key)
	}
	var vals []float32
	switch ref.Class {
	case "DoubleStorage":
		vals = make([]float32, len(buf)/8)
		for i := range vals {
			vals[i] = float32(math.Float64frombits(binary.LittleEndian.Uint64(buf[i*8:])))
		}
	case "HalfStorage":
		vals = make([]float32, len(buf)/2)
		for i := range vals {
			vals[i] = halfToFloat(binary.LittleEndian.Uint16(buf[i*2:]))
		}
	default:
		vals = make([]float32, len(buf)/4)
		for i := range vals {
			vals[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
		}
	}
	p.cache[ref.Key] = vals
	return vals, nil
}

func toInt(v interface{}) int {
	switch x := v.(type) {
	case int64:
		return int(x)
	case int:
		return x
	case float64:
		return int(x)
	}
	return 0
}

func toInts(v interface{}) []int {
	items, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]int, 0, len(items))
	for _, it := range items {
		out = append(out, toInt(it))
	}
	return out
}

func readLong(b []byte) int64 {
	if len(b) == 0 {
		return 0
	}
	var v int64
	for i := len(b) - 1; i >= 0; i-- {
		v = v<<8 | int64(b[i])
	}
	// 负数（二进制补码）
	if b[len(b)-1]&0x80 != 0 && len(b) < 8 {
		v -= int64(1) << (8 * uint(len(b)))
	}
	return v
}
