// qztfm.cpp — Transformer 前向 C++ 内核实现。见 qztfm.h。
#include "qztfm.h"

#include <cmath>
#include <cstdlib>

extern "C" {

void qz_linear_range(float* out, const float* x, const float* w, const float* b,
                     int r0, int r1, int in_dim, int out_dim) {
    for (int r = r0; r < r1; r++) {
        const float* xr = x + (size_t)r * in_dim;
        float* orow = out + (size_t)r * out_dim;
        for (int o = 0; o < out_dim; o++) {
            const float* wr = w + (size_t)o * in_dim;
            float s = 0.f;
            int k = 0;
            for (; k + 8 <= in_dim; k += 8) {
                s += xr[k] * wr[k] + xr[k + 1] * wr[k + 1] + xr[k + 2] * wr[k + 2] +
                     xr[k + 3] * wr[k + 3] + xr[k + 4] * wr[k + 4] + xr[k + 5] * wr[k + 5] +
                     xr[k + 6] * wr[k + 6] + xr[k + 7] * wr[k + 7];
            }
            for (; k < in_dim; k++) s += xr[k] * wr[k];
            if (b) s += b[o];
            orow[o] = s;
        }
    }
}

static inline void layernorm_row(float* row, const float* gamma, const float* beta,
                                 int d, float eps) {
    float mean = 0.f;
    for (int i = 0; i < d; i++) mean += row[i];
    mean /= (float)d;
    float variance = 0.f;
    for (int i = 0; i < d; i++) {
        float diff = row[i] - mean;
        variance += diff * diff;
    }
    variance /= (float)d;
    float inv = (float)(1.0 / std::sqrt((double)variance + (double)eps));
    for (int i = 0; i < d; i++) {
        row[i] = (row[i] - mean) * inv * gamma[i] + beta[i];
    }
}

void qz_layernorm_range(float* x, const float* gamma, const float* beta,
                        int r0, int r1, int d, float eps) {
    for (int r = r0; r < r1; r++) {
        layernorm_row(x + (size_t)r * d, gamma, beta, d, eps);
    }
}

// softmaxInPlace 的等价实现：max 减除 + double 指数，保证与 Go 版数值一致。
static inline void softmax_row(float* row, int n) {
    float maxv = row[0];
    for (int i = 1; i < n; i++)
        if (row[i] > maxv) maxv = row[i];
    float sum = 0.f;
    for (int i = 0; i < n; i++) {
        float e = (float)std::exp((double)(row[i] - maxv));
        row[i] = e;
        sum += e;
    }
    if (sum == 0.f) return;
    float inv = 1.f / sum;
    for (int i = 0; i < n; i++) row[i] *= inv;
}

void qz_attention_heads(const float* qkv, float* out, int T, int d_model,
                        int head_dim, int h0, int h1) {
    const size_t row = (size_t)3 * d_model;
    for (int h = h0; h < h1; h++) {
        const int qOff = h * head_dim;
        const int kOff = d_model + h * head_dim;
        const int vOff = 2 * d_model + h * head_dim;
        const float scale = (float)(1.0 / std::sqrt((double)head_dim));
        float* scores = (float*)std::malloc(sizeof(float) * (size_t)T * T);
        if (!scores) return;
        for (int i = 0; i < T; i++) {
            const float* qi = qkv + (size_t)i * row + qOff;
            float* srow = scores + (size_t)i * T;
            for (int j = 0; j < T; j++) {
                const float* kj = qkv + (size_t)j * row + kOff;
                float s = 0.f;
                for (int x = 0; x < head_dim; x++) s += qi[x] * kj[x];
                srow[j] = s * scale;
            }
            softmax_row(srow, T);
        }
        for (int i = 0; i < T; i++) {
            float* orow = out + (size_t)i * d_model + h * head_dim;
            const float* srow = scores + (size_t)i * T;
            for (int j = 0; j < T; j++) {
                float p = srow[j];
                if (p == 0.f) continue;
                const float* vj = qkv + (size_t)j * row + vOff;
                for (int x = 0; x < head_dim; x++) orow[x] += p * vj[x];
            }
        }
        std::free(scores);
    }
}

void qz_gelu_range(float* x, int i0, int i1) {
    const double invSqrt2 = 0.70710678118654752440;
    for (int i = i0; i < i1; i++) {
        x[i] = 0.5f * x[i] * (float)(1.0 + std::erf((double)x[i] * invSqrt2));
    }
}

void qz_vecmat(const float* v, const float* w, float* out, int d) {
    for (int i = 0; i < d; i++) {
        float vi = v[i];
        const float* row = w + (size_t)i * d;
        for (int j = 0; j < d; j++) out[j] += vi * row[j];
    }
}

void qz_dequant_range(float* out, const signed char* data, const float* scale,
                      int r0, int r1, int cols, int block, int bits) {
    if (bits == 4) {
        // 4bit：两个值打包进一个字节（低 4 位偶数下标），block 元素一块
        const int half = (cols + 1) / 2;
        const int nb = (cols + block - 1) / block;
        for (int r = r0; r < r1; r++) {
            const signed char* src = data + (size_t)r * half;
            float* dst = out + (size_t)r * cols;
            for (int b = 0; b < nb; b++) {
                const int lo = b * block;
                const int hi = lo + block < cols ? lo + block : cols;
                const float sc = scale[(size_t)r * nb + b];
                for (int i = lo; i < hi; i += 2) {
                    unsigned char v = (unsigned char)src[i / 2];
                    dst[i] = (float)((int)(v & 0x0F) - 8) * sc;
                    if (i + 1 < hi) dst[i + 1] = (float)((int)(v >> 4) - 8) * sc;
                }
            }
        }
        return;
    }
    if (block <= 0) {
        // 模型自带量化：每行一个 scale
        for (int r = r0; r < r1; r++) {
            const signed char* src = data + (size_t)r * cols;
            float* dst = out + (size_t)r * cols;
            const float sc = scale[r];
            for (int i = 0; i < cols; i++) dst[i] = (float)src[i] * sc;
        }
        return;
    }
    // int8 分块：block 元素一块，块内 scale = max|x| / 127
    const int nb = (cols + block - 1) / block;
    for (int r = r0; r < r1; r++) {
        const signed char* src = data + (size_t)r * cols;
        float* dst = out + (size_t)r * cols;
        for (int b = 0; b < nb; b++) {
            const int lo = b * block;
            const int hi = lo + block < cols ? lo + block : cols;
            const float sc = scale[(size_t)r * nb + b];
            for (int i = lo; i < hi; i++) dst[i] = (float)src[i] * sc;
        }
    }
}

} // extern "C"
