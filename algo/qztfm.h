// qztfm — Transformer 前向的 C++ 算子内核。
// 只做连续计算密集的区间级计算，线程并行由 Go 侧编排（parallelFor 分块调用），
// 因此这里没有全局状态、没有静态缓冲，多 goroutine 并发调用是安全的。
// 与 Go 版逐位对齐：同样的累加顺序与精度（float32 累加、double 指数）。
#ifndef QZTFM_H
#define QZTFM_H

#ifdef __cplusplus
extern "C" {
#endif

// 区间级线性层：out[r][o] = Σ_k x[r][k]*W[o][k] + b[o]，处理行区间 [r0, r1)。
// w 行主序 [out_dim, in_dim]；b 可为 NULL。
void qz_linear_range(float* out, const float* x, const float* w, const float* b,
                     int r0, int r1, int in_dim, int out_dim);

// 区间级 LayerNorm：对行区间 [r0, r1) 就地归一化。
void qz_layernorm_range(float* x, const float* gamma, const float* beta,
                        int r0, int r1, int d, float eps);

// self-attention 的头区间 [h0, h1)：qkv 布局 [T, 3*d_model]，输出 [T, d_model]。
// 双向（无因果掩码），softmax 用 double 计算与 Go 版一致。
void qz_attention_heads(const float* qkv, float* out, int T, int d_model,
                        int head_dim, int h0, int h1);

// 区间级 GELU（tanh 近似前的精确 erf 版）。
void qz_gelu_range(float* x, int i0, int i1);

// 行向量乘矩阵：out[j] = Σ_i v[i]*W[i][j]，W 行主序 [d, d]。
void qz_vecmat(const float* v, const float* w, float* out, int d);

// 区间级反量化：按 q.block 与 bits 选择按行 / int8 分块 / int4 打包路径。
void qz_dequant_range(float* out, const signed char* data, const float* scale,
                      int r0, int r1, int cols, int block, int bits);

#ifdef __cplusplus
}
#endif

#endif
