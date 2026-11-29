// HNSW 向量索引的 C 封装：内部直接使用 hnswlib（header-only）。
// 选它而不是手写图的原因：SIMD 距离计算、分层剪枝、并发检索都经过大规模验证，
// 召回率与构建速度比手写版本稳定得多。
#include "qzhnsw.h"

#include "hnswlib/hnswlib.h"

#include <cstring>
#include <mutex>
#include <shared_mutex>
#include <string>
#include <unordered_set>

struct qz_hnsw {
    int dim = 0;
    size_t cap = 0;
    hnswlib::InnerProductSpace* space = nullptr;
    hnswlib::HierarchicalNSW<float>* index = nullptr;
    // labels 记录 index 里已存在的 label（含已逻辑删除的），用于区分新增与更新
    std::unordered_set<int64_t> labels;
    // 读多写少：检索持共享锁可并发，写入/扩容持独占锁
    mutable std::shared_mutex rw;
    std::string err;
};

namespace {
thread_local std::string g_last_error;

void setErr(qz_hnsw* h, const char* msg) {
    if (h) {
        h->err = msg ? msg : "";
    }
    g_last_error = msg ? msg : "";
}
}  // namespace

extern "C" {

qz_hnsw* qz_hnsw_new(int dim, int m, int ef_construction, int ef_search, int64_t max_elements) {
    if (dim <= 0 || dim > 8192) {
        g_last_error = "invalid dim";
        return nullptr;
    }
    if (max_elements < 1024) {
        max_elements = 1024;
    }
    try {
        auto* h = new qz_hnsw();
        h->dim = dim;
        h->cap = static_cast<size_t>(max_elements);
        h->space = new hnswlib::InnerProductSpace(dim);
        h->index = new hnswlib::HierarchicalNSW<float>(h->space, h->cap,
                                                       m > 0 ? m : 16,
                                                       ef_construction > 0 ? ef_construction : 128);
        h->index->setEf(ef_search > 0 ? ef_search : 128);
        return h;
    } catch (const std::exception& e) {
        g_last_error = e.what();
        return nullptr;
    } catch (...) {
        g_last_error = "unknown error";
        return nullptr;
    }
}

void qz_hnsw_free(qz_hnsw* h) {
    if (!h) {
        return;
    }
    {
        std::unique_lock<std::shared_mutex> lk(h->rw);
        delete h->index;
        delete h->space;
        h->index = nullptr;
        h->space = nullptr;
    }
    delete h;
}

int qz_hnsw_add(qz_hnsw* h, int64_t label, const float* vec) {
    if (!h || !vec) {
        return -1;
    }
    std::unique_lock<std::shared_mutex> lk(h->rw);
    try {
        if (h->labels.find(label) != h->labels.end()) {
            // 同一文档重复抓取：原地替换向量（概率 0 表示只更新数据、不动邻居图），
            // 避免节点无限膨胀，也避免文档更新后仍返回旧语义。
            auto iid = h->index->getInternalIdByLabel(static_cast<size_t>(label));
            if (h->index->isMarkedDeleted(iid)) {
                h->index->unmarkDelete(static_cast<size_t>(label));
            }
            auto st = h->index->updatePoint(vec, iid, 0.0f);
            if (!st.ok()) {
                setErr(h, st.message());
                return -1;
            }
            return 1;
        }
        if (h->index->cur_element_count >= h->cap) {
            size_t next = h->cap * 2;
            h->index->resizeIndex(next);
            h->cap = next;
        }
        h->index->addPoint(vec, static_cast<size_t>(label));
        h->labels.insert(label);
        return 0;
    } catch (const std::exception& e) {
        setErr(h, e.what());
        return -1;
    } catch (...) {
        setErr(h, "add failed");
        return -1;
    }
}

int qz_hnsw_delete(qz_hnsw* h, int64_t label) {
    if (!h) {
        return 0;
    }
    std::unique_lock<std::shared_mutex> lk(h->rw);
    if (h->labels.find(label) == h->labels.end()) {
        return 0;
    }
    try {
        h->index->markDelete(static_cast<size_t>(label));
        return 1;
    } catch (...) {
        return 0;
    }
}

int qz_hnsw_search(qz_hnsw* h, const float* q, int k, int64_t* labels, float* dists) {
    if (!h || !q || k <= 0 || !labels || !dists) {
        return 0;
    }
    std::shared_lock<std::shared_mutex> lk(h->rw);
    try {
        auto res = h->index->searchKnn(q, static_cast<size_t>(k));
        int n = static_cast<int>(res.size());
        // 优先队列堆顶是距离最大的，倒序填充即为升序
        for (int i = n - 1; i >= 0; i--) {
            const auto& top = res.top();
            labels[i] = static_cast<int64_t>(top.second);
            dists[i] = top.first;
            res.pop();
        }
        return n;
    } catch (const std::exception& e) {
        setErr(h, e.what());
        return 0;
    } catch (...) {
        return 0;
    }
}

int64_t qz_hnsw_count(qz_hnsw* h) {
    if (!h) {
        return 0;
    }
    std::shared_lock<std::shared_mutex> lk(h->rw);
    return static_cast<int64_t>(h->labels.size());
}

int64_t qz_hnsw_capacity(qz_hnsw* h) {
    if (!h) {
        return 0;
    }
    std::shared_lock<std::shared_mutex> lk(h->rw);
    return static_cast<int64_t>(h->cap);
}

int qz_hnsw_dim(qz_hnsw* h) { return h ? h->dim : 0; }

const char* qz_hnsw_last_error(qz_hnsw* h) {
    if (h && !h->err.empty()) {
        return h->err.c_str();
    }
    return g_last_error.c_str();
}

}  // extern "C"
