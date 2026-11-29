#ifndef QZHNSW_H
#define QZHNSW_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* HNSW 向量索引（封装 hnswlib，header-only，Apache-2.0）。
 * 距离度量为内积空间：内部按 1 - dot(q,v) 计算，调用方需先把向量 L2 归一化，
 * 这样距离即余弦距离，相似度 = 1 - dist。 */

typedef struct qz_hnsw qz_hnsw;

/* 创建索引。dim 为向量维度；m/ef_construction 为建图参数；
 * max_elements 为初始容量，满了会自动扩容。失败返回 NULL。 */
qz_hnsw* qz_hnsw_new(int dim, int m, int ef_construction, int ef_search, int64_t max_elements);

void qz_hnsw_free(qz_hnsw* h);

/* 写入/更新一个向量。返回 0 新增、1 更新已存在的 label、-1 失败。 */
int qz_hnsw_add(qz_hnsw* h, int64_t label, const float* vec);

/* 逻辑删除（hnswlib 的 markDelete），检索时自动跳过。返回 1 命中、0 不存在。 */
int qz_hnsw_delete(qz_hnsw* h, int64_t label);

/* 最近邻检索，返回实际条数（<= k）。labels/dists 由调用方分配。 */
int qz_hnsw_search(qz_hnsw* h, const float* q, int k, int64_t* labels, float* dists);

int64_t qz_hnsw_count(qz_hnsw* h);
int64_t qz_hnsw_capacity(qz_hnsw* h);
int qz_hnsw_dim(qz_hnsw* h);
const char* qz_hnsw_last_error(qz_hnsw* h);

#ifdef __cplusplus
}
#endif
#endif
