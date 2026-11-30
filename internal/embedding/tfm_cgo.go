package embedding

// Transformer 前向的 cgo 绑定：算子内核在 algo/qztfm.cpp，随 libqzalgo.a 静态链接。
// C 端只做区间级计算，并行仍由本包的 parallelFor 编排（goroutine），无全局状态。

/*
#cgo CFLAGS: -I${SRCDIR}/../../algo
#cgo LDFLAGS: -L${SRCDIR}/../../algo -lqzalgo -lstdc++ -lm
#include "qztfm.h"
*/
import "C"

import (
	"unsafe"
)

// cBytes 返回 slice 的 C 指针；空 slice 返回 NULL（对应可选 bias 等）。
func cBytes(b []float32) *C.float {
	if len(b) == 0 {
		return nil
	}
	return (*C.float)(unsafe.Pointer(&b[0]))
}

func cFloats(b []float32) *C.float { return cBytes(b) }

// cLinear 区间 [r0,r1) 的线性层；w 为 fp32 权重（调用方保证已反量化）。
func cLinear(out, x, w, bias []float32, r0, r1, inDim, outDim int) {
	C.qz_linear_range((*C.float)(unsafe.Pointer(&out[0])), cFloats(x), cFloats(w),
		cBytes(bias), C.int(r0), C.int(r1), C.int(inDim), C.int(outDim))
}

func cLayerNorm(x, gamma, beta []float32, r0, r1, d int, eps float64) {
	C.qz_layernorm_range((*C.float)(unsafe.Pointer(&x[0])), cFloats(gamma), cFloats(beta),
		C.int(r0), C.int(r1), C.int(d), C.float(eps))
}

func cAttention(qkv, out []float32, T, dModel, headDim, h0, h1 int) {
	C.qz_attention_heads(cFloats(qkv), (*C.float)(unsafe.Pointer(&out[0])),
		C.int(T), C.int(dModel), C.int(headDim), C.int(h0), C.int(h1))
}

func cGelu(x []float32, i0, i1 int) {
	C.qz_gelu_range((*C.float)(unsafe.Pointer(&x[0])), C.int(i0), C.int(i1))
}

func cVecMat(v, w, out []float32) {
	C.qz_vecmat(cFloats(v), cFloats(w), (*C.float)(unsafe.Pointer(&out[0])), C.int(len(v)))
}

func cDequant(out []float32, q *QTensor, r0, r1 int) {
	C.qz_dequant_range((*C.float)(unsafe.Pointer(&out[0])),
		(*C.schar)(unsafe.Pointer(&q.Data[0])), cFloats(q.Scale),
		C.int(r0), C.int(r1), C.int(q.Shape[1]), C.int(q.Block), C.int(q.Bits))
}
