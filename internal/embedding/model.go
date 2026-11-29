package embedding

import (
	"fmt"
	"math"
	"runtime"
	"sync"
)

// encoder 是纯 Go 的 Transformer 编码器（单条文本，无需 mask）。
type encoder interface {
	Dim() int
	MaxLen() int
	Pooling() string
	Encode(ids []int) ([]float32, error)
}

// ---------- 张量运算 ----------

// dequantRows 把 int8 权重按行还原为 float32。
// 只对当前这一层的矩阵做，峰值内存是一个矩阵，常驻权重仍保持 1/4 大小。
func dequantInto(out []float32, q *QTensor, threads int) {
	rows, cols := q.Shape[0], q.Shape[1]
	if threads < 1 {
		threads = 1
	}
	if q.Bits == 4 {
		dequant4(out, q, threads)
		return
	}
	if q.Block <= 0 {
		// 按行量化（模型自带）
		parallelFor(rows, threads, func(r0, r1 int) {
			for r := r0; r < r1; r++ {
				sc := q.Scale[r]
				dst := out[r*cols : (r+1)*cols]
				src := q.Data[r*cols : (r+1)*cols]
				for i, v := range src {
					dst[i] = float32(v) * sc
				}
			}
		})
		return
	}
	block := q.Block
	nb := (cols + block - 1) / block
	parallelFor(rows, threads, func(r0, r1 int) {
		for r := r0; r < r1; r++ {
			dst := out[r*cols : (r+1)*cols]
			src := q.Data[r*cols : (r+1)*cols]
			for b := 0; b < nb; b++ {
				lo := b * block
				hi := lo + block
				if hi > cols {
					hi = cols
				}
				sc := q.Scale[r*nb+b]
				for i := lo; i < hi; i++ {
					dst[i] = float32(src[i]) * sc
				}
			}
		}
	})
}

// dequant4 还原 4bit 打包权重：每字节两个值，低 4 位在前，值域 [-8,7]。
func dequant4(out []float32, q *QTensor, threads int) {
	rows, cols := q.Shape[0], q.Shape[1]
	half := (cols + 1) / 2
	block := q.Block
	nb := (cols + block - 1) / block
	parallelFor(rows, threads, func(r0, r1 int) {
		for r := r0; r < r1; r++ {
			dst := out[r*cols : (r+1)*cols]
			src := q.Data[r*half : (r+1)*half]
			for b := 0; b < nb; b++ {
				lo := b * block
				hi := lo + block
				if hi > cols {
					hi = cols
				}
				sc := q.Scale[r*nb+b]
				for i := lo; i < hi; i += 2 {
					v := byte(src[i/2])
					dst[i] = float32(int(v&0x0F)-8) * sc
					if i+1 < hi {
						dst[i+1] = float32(int(v>>4)-8) * sc
					}
				}
			}
		}
	})
}

// linear 计算 y = x·Wᵀ + b，x 为 rows×in，W 为 out×in。
// 权重可能是 int8 量化格式：先按行还原这一个矩阵，再走原来的浮点点积。
// 还原成本只占点积的 1/rows，速度与 fp32 基本一致，而权重常驻内存只有 1/4。
func linear(x []float32, rows, in int, w *Tensor, b *Tensor, threads int) []float32 {
	outDim := w.Shape[0]
	out := make([]float32, rows*outDim)
	if threads < 1 {
		threads = 1
	}
	wd := w.Data
	if wd == nil && w.Q != nil {
		if v := w.pool.Get(); v != nil {
			wd = *v.(*[]float32)
		}
		need := outDim * in
		if len(wd) != need {
			wd = make([]float32, need)
		}
		dequantInto(wd, w.Q, threads)
		defer w.pool.Put(&wd)
	}
	if rows >= threads {
		parallelFor(rows, threads, func(r0, r1 int) {
			for r := r0; r < r1; r++ {
				xr := x[r*in : (r+1)*in]
				or := out[r*outDim : (r+1)*outDim]
				for o := 0; o < outDim; o++ {
					wr := wd[o*in : (o+1)*in]
					var s float32
					k := 0
					for ; k+8 <= in; k += 8 {
						s += xr[k]*wr[k] + xr[k+1]*wr[k+1] + xr[k+2]*wr[k+2] + xr[k+3]*wr[k+3] +
							xr[k+4]*wr[k+4] + xr[k+5]*wr[k+5] + xr[k+6]*wr[k+6] + xr[k+7]*wr[k+7]
					}
					for ; k < in; k++ {
						s += xr[k] * wr[k]
					}
					if b != nil {
						s += b.Data[o]
					}
					or[o] = s
				}
			}
		})
		return out
	}
	// 按输出维度切分
	parallelFor(outDim, threads, func(o0, o1 int) {
		for r := 0; r < rows; r++ {
			xr := x[r*in : (r+1)*in]
			or := out[r*outDim : (r+1)*outDim]
			for o := o0; o < o1; o++ {
				wr := wd[o*in : (o+1)*in]
				var s float32
				k := 0
				for ; k+8 <= in; k += 8 {
					s += xr[k]*wr[k] + xr[k+1]*wr[k+1] + xr[k+2]*wr[k+2] + xr[k+3]*wr[k+3] +
						xr[k+4]*wr[k+4] + xr[k+5]*wr[k+5] + xr[k+6]*wr[k+6] + xr[k+7]*wr[k+7]
				}
				for ; k < in; k++ {
					s += xr[k] * wr[k]
				}
				if b != nil {
					s += b.Data[o]
				}
				or[o] = s
			}
		}
	})
	return out
}

func layerNorm(x []float32, rows, d int, w, b *Tensor, eps float64) {
	parallelFor(rows, runtime.GOMAXPROCS(0), func(r0, r1 int) {
		for r := r0; r < r1; r++ {
			row := x[r*d : (r+1)*d]
			var mean float32
			for _, v := range row {
				mean += v
			}
			mean /= float32(d)
			var variance float32
			for _, v := range row {
				diff := v - mean
				variance += diff * diff
			}
			variance /= float32(d)
			inv := float32(1 / math.Sqrt(float64(variance)+eps))
			for i, v := range row {
				row[i] = (v-mean)*inv*w.Data[i] + b.Data[i]
			}
		}
	})
}

func geluInPlace(x []float32) {
	const invSqrt2 = 0.70710678118654752440
	for i, v := range x {
		x[i] = 0.5 * v * (1 + float32(math.Erf(float64(v)*invSqrt2)))
	}
}

// selfAttention 输入 [T, 3*d]，输出 [T, d]；按头并行。
func selfAttention(qkv []float32, T, heads, headDim, threads int) []float32 {
	d := heads * headDim
	out := make([]float32, T*d)
	if threads < 1 {
		threads = 1
	}
	parallelFor(heads, threads, func(h0, h1 int) {
		scores := make([]float32, T*T)
		for h := h0; h < h1; h++ {
			qOff := h * headDim
			kOff := d + h*headDim
			vOff := 2*d + h*headDim
			scale := float32(1 / math.Sqrt(float64(headDim)))
			for i := 0; i < T; i++ {
				qi := qkv[i*3*d+qOff : i*3*d+qOff+headDim]
				row := scores[i*T : (i+1)*T]
				for j := 0; j < T; j++ {
					kj := qkv[j*3*d+kOff : j*3*d+kOff+headDim]
					var s float32
					for x := 0; x < headDim; x++ {
						s += qi[x] * kj[x]
					}
					row[j] = s * scale
				}
				softmaxInPlace(row)
			}
			for i := 0; i < T; i++ {
				orow := out[i*d+h*headDim : i*d+h*headDim+headDim]
				for j := 0; j < T; j++ {
					p := scores[i*T+j]
					if p == 0 {
						continue
					}
					vj := qkv[j*3*d+vOff : j*3*d+vOff+headDim]
					for x := 0; x < headDim; x++ {
						orow[x] += p * vj[x]
					}
				}
			}
		}
	})
	return out
}

func softmaxInPlace(row []float32) {
	maxv := row[0]
	for _, v := range row[1:] {
		if v > maxv {
			maxv = v
		}
	}
	var sum float32
	for i, v := range row {
		e := float32(math.Exp(float64(v - maxv)))
		row[i] = e
		sum += e
	}
	if sum == 0 {
		return
	}
	inv := 1 / sum
	for i := range row {
		row[i] *= inv
	}
}

func l2norm(v []float32) {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return
	}
	inv := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= inv
	}
}

// vecMat 计算行向量 v 与矩阵 W（d×d，行主序）的乘积：out[j] = Σ v[i]*W[i][j]。
func vecMat(v []float32, w *Tensor) []float32 {
	d := len(v)
	out := make([]float32, d)
	for i := 0; i < d; i++ {
		vi := v[i]
		row := w.Data[i*d : (i+1)*d]
		for j := 0; j < d; j++ {
			out[j] += vi * row[j]
		}
	}
	return out
}

func parallelFor(n, threads int, fn func(i0, i1 int)) {
	if n <= 0 {
		return
	}
	if threads < 1 {
		threads = 1
	}
	if threads > n {
		threads = n
	}
	if threads == 1 {
		fn(0, n)
		return
	}
	var wg sync.WaitGroup
	chunk := (n + threads - 1) / threads
	for i := 0; i < threads; i++ {
		start := i * chunk
		if start >= n {
			break
		}
		end := start + chunk
		if end > n {
			end = n
		}
		wg.Add(1)
		go func(a, b int) {
			defer wg.Done()
			fn(a, b)
		}(start, end)
	}
	wg.Wait()
}

// ---------- BERT ----------

type bertLayer struct {
	qw, qb, kw, kb, vw, vb *Tensor
	ow, ob                 *Tensor
	ln1w, ln1b             *Tensor
	fc1w, fc1b             *Tensor
	fc2w, fc2b             *Tensor
	ln2w, ln2b             *Tensor
}

type bertModel struct {
	word, pos, typ         *Tensor
	embLNw, embLNb         *Tensor
	layers                 []bertLayer
	headDim, heads, hidden int
	ffn                    int
	maxLen                 int
	eps                    float64
	pooling                string
	threads                int
}

func (m *bertModel) Dim() int        { return m.hidden }
func (m *bertModel) MaxLen() int     { return m.maxLen }
func (m *bertModel) Pooling() string { return m.pooling }

func (m *bertModel) Encode(ids []int) ([]float32, error) {
	T := len(ids)
	if T == 0 {
		return nil, fmt.Errorf("空输入")
	}
	if T > m.maxLen {
		ids = ids[:m.maxLen]
		T = m.maxLen
	}
	d := m.hidden
	x := make([]float32, T*d)
	for i := 0; i < T; i++ {
		id := ids[i]
		if id < 0 || id >= len(m.word.Data)/d {
			id = 0
		}
		copy(x[i*d:(i+1)*d], m.word.Data[id*d:(id+1)*d])
		if m.pos != nil && i < len(m.pos.Data)/d {
			for j := 0; j < d; j++ {
				x[i*d+j] += m.pos.Data[i*d+j]
			}
		}
		if m.typ != nil && len(m.typ.Data) >= d {
			for j := 0; j < d; j++ {
				x[i*d+j] += m.typ.Data[j]
			}
		}
	}
	layerNorm(x, T, d, m.embLNw, m.embLNb, m.eps)

	for li := range m.layers {
		l := &m.layers[li]
		// BERT 的 self-attention 直接作用在隐状态上，不做前置 LayerNorm
		q := linear(x, T, d, l.qw, l.qb, m.threads)
		k := linear(x, T, d, l.kw, l.kb, m.threads)
		v := linear(x, T, d, l.vw, l.vb, m.threads)
		qkv := make([]float32, T*3*d)
		for i := 0; i < T; i++ {
			copy(qkv[i*3*d:i*3*d+d], q[i*d:(i+1)*d])
			copy(qkv[i*3*d+d:i*3*d+2*d], k[i*d:(i+1)*d])
			copy(qkv[i*3*d+2*d:i*3*d+3*d], v[i*d:(i+1)*d])
		}
		attn := selfAttention(qkv, T, m.heads, m.headDim, m.threads)
		proj := linear(attn, T, d, l.ow, l.ob, m.threads)
		for i := range x {
			x[i] += proj[i]
		}
		// BERT post-LN：注意力残差后归一化
		layerNorm(x, T, d, l.ln1w, l.ln1b, m.eps)

		f1 := linear(x, T, d, l.fc1w, l.fc1b, m.threads)
		geluInPlace(f1)
		f2 := linear(f1, T, m.ffn, l.fc2w, l.fc2b, m.threads)
		for i := range x {
			x[i] += f2[i]
		}
		// FFN 残差后归一化
		layerNorm(x, T, d, l.ln2w, l.ln2b, m.eps)
	}

	// pooling
	var out []float32
	if m.pooling == "mean" {
		out = make([]float32, d)
		for i := 0; i < T; i++ {
			for j := 0; j < d; j++ {
				out[j] += x[i*d+j]
			}
		}
		inv := float32(1) / float32(T)
		for j := range out {
			out[j] *= inv
		}
	} else {
		out = append([]float32{}, x[:d]...)
	}
	l2norm(out)
	return out, nil
}

// ---------- awaembedding ----------

type awaLayer struct {
	ln1w, ln1b   *Tensor
	qkvw, qkvb   *Tensor
	projw, projb *Tensor
	ln2w, ln2b   *Tensor
	fc1w, fc1b   *Tensor
	fc2w, fc2b   *Tensor
}

type awaModel struct {
	tok, pos       *Tensor
	embLNw, embLNb *Tensor
	layers         []awaLayer
	lnfw, lnfb     *Tensor
	headw, headb   *Tensor
	whiten         *Tensor
	d, heads, ffn  int
	maxLen         int
	threads        int
}

func (m *awaModel) Dim() int        { return m.d }
func (m *awaModel) MaxLen() int     { return m.maxLen }
func (m *awaModel) Pooling() string { return "mean" }

func (m *awaModel) Encode(ids []int) ([]float32, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("空输入")
	}
	if len(ids) > m.maxLen {
		ids = ids[:m.maxLen]
	}
	T, d := len(ids), m.d
	x := make([]float32, T*d)
	for i, id := range ids {
		if id < 0 || id >= len(m.tok.Data)/d {
			id = 0
		}
		copy(x[i*d:(i+1)*d], m.tok.Data[id*d:(id+1)*d])
		for j := 0; j < d; j++ {
			x[i*d+j] += m.pos.Data[i*d+j]
		}
	}
	layerNorm(x, T, d, m.embLNw, m.embLNb, 1e-5)

	for li := range m.layers {
		l := &m.layers[li]
		y := make([]float32, len(x))
		copy(y, x)
		layerNorm(y, T, d, l.ln1w, l.ln1b, 1e-5)
		qkv := linear(y, T, d, l.qkvw, l.qkvb, m.threads)
		attn := selfAttention(qkv, T, m.heads, d/m.heads, m.threads)
		proj := linear(attn, T, d, l.projw, l.projb, m.threads)
		for i := range x {
			x[i] += proj[i]
		}
		y2 := make([]float32, len(x))
		copy(y2, x)
		layerNorm(y2, T, d, l.ln2w, l.ln2b, 1e-5)
		f1 := linear(y2, T, d, l.fc1w, l.fc1b, m.threads)
		geluInPlace(f1)
		f2 := linear(f1, T, m.ffn, l.fc2w, l.fc2b, m.threads)
		for i := range x {
			x[i] += f2[i]
		}
	}
	layerNorm(x, T, d, m.lnfw, m.lnfb, 1e-5)

	// masked mean（无 padding，等价于普通均值）
	pooled := make([]float32, d)
	for i := 0; i < T; i++ {
		for j := 0; j < d; j++ {
			pooled[j] += x[i*d+j]
		}
	}
	inv := float32(1) / float32(T)
	for j := range pooled {
		pooled[j] *= inv
	}
	h := linear(pooled, 1, d, m.headw, m.headb, 1)
	h = vecMat(h, m.whiten)
	var mean float32
	for _, v := range h {
		mean += v
	}
	mean /= float32(d)
	for i := range h {
		h[i] -= mean
	}
	l2norm(h)
	return h, nil
}

// ---------- 加载 ----------

// newEncoder 加载权重并构建编码器，同时返回量化状态标签。
func newEncoder(dir string, spec *ModelSpec, threads int, quantize string) (encoder, string, error) {
	w, err := LoadWeights(dir, spec)
	if err != nil {
		return nil, "", err
	}
	mode := NormalizeQuant(quantize)
	quant := "off"
	if mode != "off" {
		bits := 8
		if mode == "int4" {
			bits = 4
		}
		fromModel := 0
		if bits == 8 {
			// 模型自带的量化权重只有 int8 格式；int4 一律本机重新量化
			for _, f := range spec.QuantFiles {
				fromModel += w.ApplyQuantOverlay(dir, f)
				if fromModel > 0 {
					break
				}
			}
		}
		local := w.Quantize(bits)
		switch {
		case bits == 4 && local > 0:
			quant = "int4-local"
		case fromModel > 0 && local > 0:
			quant = "int8-mixed"
		case fromModel > 0:
			quant = "int8-model"
		case local > 0:
			quant = "int8-local"
		}
	}
	if threads < 1 {
		threads = runtime.NumCPU()
		if threads > 8 {
			threads = 8
		}
	}
	if spec.Arch == "awa" {
		e, err := buildAwa(w, threads)
		return e, quant, err
	}
	e, err := buildBert(w, spec, threads)
	return e, quant, err
}

func buildAwa(w *Weights, threads int) (encoder, error) {
	d := w.Int("d", 256)
	layers := w.Int("layers", 8)
	heads := w.Int("h", 8)
	ffn := w.Int("ffn", 1664)
	maxLen := w.Int("max_len", 384)
	m := &awaModel{
		tok: w.Get("tok_emb.weight"), pos: w.Get("pos_emb.weight"),
		embLNw: w.Get("emb_ln.weight"), embLNb: w.Get("emb_ln.bias"),
		lnfw: w.Get("ln_f.weight"), lnfb: w.Get("ln_f.bias"),
		headw: w.Get("head.weight"), headb: w.Get("head.bias"),
		whiten: w.Get("whiten"),
		d:      d, heads: heads, ffn: ffn, maxLen: maxLen, threads: threads,
	}
	if m.tok == nil || m.pos == nil || m.embLNw == nil || m.headw == nil || m.whiten == nil {
		return nil, fmt.Errorf("awa 模型权重不完整")
	}
	for i := 0; i < layers; i++ {
		p := fmt.Sprintf("layers.%d.", i)
		l := awaLayer{
			ln1w: w.Get(p + "ln1.weight"), ln1b: w.Get(p + "ln1.bias"),
			qkvw: w.Get(p + "qkv.weight"), qkvb: w.Get(p + "qkv.bias"),
			projw: w.Get(p + "proj.weight"), projb: w.Get(p + "proj.bias"),
			ln2w: w.Get(p + "ln2.weight"), ln2b: w.Get(p + "ln2.bias"),
			fc1w: w.Get(p + "fc1.weight"), fc1b: w.Get(p + "fc1.bias"),
			fc2w: w.Get(p + "fc2.weight"), fc2b: w.Get(p + "fc2.bias"),
		}
		if l.qkvw == nil || l.fc1w == nil {
			return nil, fmt.Errorf("awa 第 %d 层权重缺失", i)
		}
		m.layers = append(m.layers, l)
	}
	return m, nil
}

func buildBert(w *Weights, spec *ModelSpec, threads int) (encoder, error) {
	hidden := w.Int("hidden_size", spec.Dim)
	layers := w.Int("num_hidden_layers", 4)
	heads := w.Int("num_attention_heads", 8)
	ffn := w.Int("intermediate_size", 2048)
	maxLen := w.Int("max_position_embeddings", 512)
	eps := w.Float("layer_norm_eps", 1e-12)
	pooling := spec.Pooling
	if v, ok := w.Config["_pooling"].(string); ok && v != "" {
		pooling = v
	}
	m := &bertModel{
		word:    w.Get("embeddings.word_embeddings.weight"),
		pos:     w.Get("embeddings.position_embeddings.weight"),
		typ:     w.Get("embeddings.token_type_embeddings.weight"),
		embLNw:  w.Get("embeddings.LayerNorm.weight"),
		embLNb:  w.Get("embeddings.LayerNorm.bias"),
		headDim: hidden / heads, heads: heads, hidden: hidden, ffn: ffn,
		maxLen: maxLen, eps: eps, pooling: pooling, threads: threads,
	}
	if m.word == nil || m.embLNw == nil {
		return nil, fmt.Errorf("BERT 词嵌入权重缺失")
	}
	for i := 0; i < layers; i++ {
		p := fmt.Sprintf("encoder.layer.%d.", i)
		l := bertLayer{
			qw: w.Get(p + "attention.self.query.weight"), qb: w.Get(p + "attention.self.query.bias"),
			kw: w.Get(p + "attention.self.key.weight"), kb: w.Get(p + "attention.self.key.bias"),
			vw: w.Get(p + "attention.self.value.weight"), vb: w.Get(p + "attention.self.value.bias"),
			ow: w.Get(p + "attention.output.dense.weight"), ob: w.Get(p + "attention.output.dense.bias"),
			ln1w: w.Get(p + "attention.output.LayerNorm.weight"), ln1b: w.Get(p + "attention.output.LayerNorm.bias"),
			fc1w: w.Get(p + "intermediate.dense.weight"), fc1b: w.Get(p + "intermediate.dense.bias"),
			fc2w: w.Get(p + "output.dense.weight"), fc2b: w.Get(p + "output.dense.bias"),
			ln2w: w.Get(p + "output.LayerNorm.weight"), ln2b: w.Get(p + "output.LayerNorm.bias"),
		}
		if l.qw == nil || l.fc1w == nil || l.ln2w == nil {
			return nil, fmt.Errorf("BERT 第 %d 层权重缺失", i)
		}
		m.layers = append(m.layers, l)
	}
	return m, nil
}
