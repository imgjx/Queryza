package index

// HNSW 的 cgo 绑定：底层是 algo/qzhnsw.cpp 对 hnswlib 的封装，
// 静态库随二进制链接，分发时不需要额外 .so。

/*
#cgo CFLAGS: -I${SRCDIR}/../../algo
#cgo LDFLAGS: -L${SRCDIR}/../../algo -lqzalgo -lstdc++ -lm
#include <stdlib.h>
#include "qzhnsw.h"
*/
import "C"

import (
	"errors"
	"unsafe"
)

type hnswHandle struct {
	p   *C.qz_hnsw
	dim int
}

func newHNSW(dim, m, efBuild, efSearch, maxElems int) (*hnswHandle, error) {
	if dim <= 0 {
		return nil, errors.New("向量维度无效")
	}
	if maxElems < 1024 {
		maxElems = 1024
	}
	p := C.qz_hnsw_new(C.int(dim), C.int(m), C.int(efBuild), C.int(efSearch), C.int64_t(maxElems))
	if p == nil {
		return nil, errors.New("HNSW 索引初始化失败: " + C.GoString(C.qz_hnsw_last_error(nil)))
	}
	return &hnswHandle{p: p, dim: dim}, nil
}

func (h *hnswHandle) Add(label int64, vec []float32) int {
	if h == nil || h.p == nil || len(vec) != h.dim {
		return -1
	}
	return int(C.qz_hnsw_add(h.p, C.int64_t(label), (*C.float)(unsafe.Pointer(&vec[0]))))
}

func (h *hnswHandle) Delete(label int64) bool {
	if h == nil || h.p == nil {
		return false
	}
	return C.qz_hnsw_delete(h.p, C.int64_t(label)) == 1
}

// Search 返回按距离升序的 label 与余弦距离（1-cos，越小越相似）。
func (h *hnswHandle) Search(q []float32, k int) ([]int64, []float32) {
	if h == nil || h.p == nil || len(q) != h.dim || k <= 0 {
		return nil, nil
	}
	labels := make([]C.int64_t, k)
	dists := make([]C.float, k)
	n := int(C.qz_hnsw_search(h.p, (*C.float)(unsafe.Pointer(&q[0])), C.int(k), &labels[0], &dists[0]))
	if n <= 0 {
		return nil, nil
	}
	outL := make([]int64, n)
	outD := make([]float32, n)
	for i := 0; i < n; i++ {
		outL[i] = int64(labels[i])
		outD[i] = float32(dists[i])
	}
	return outL, outD
}

func (h *hnswHandle) LastError() string {
	if h == nil || h.p == nil {
		return ""
	}
	return C.GoString(C.qz_hnsw_last_error(h.p))
}

func (h *hnswHandle) Count() int {
	if h == nil || h.p == nil {
		return 0
	}
	return int(C.qz_hnsw_count(h.p))
}

func (h *hnswHandle) Capacity() int {
	if h == nil || h.p == nil {
		return 0
	}
	return int(C.qz_hnsw_capacity(h.p))
}

func (h *hnswHandle) Close() {
	if h == nil || h.p == nil {
		return
	}
	C.qz_hnsw_free(h.p)
	h.p = nil
}
