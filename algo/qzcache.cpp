// QZCACHE：Queryza 自研进程内缓存（见 qzcache.h）。
#include "qzcache.h"

#include <algorithm>
#include <atomic>
#include <chrono>
#include <climits>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <limits>
#include <list>
#include <memory>
#include <mutex>
#include <string>
#include <unordered_map>
#include <utility>
#include <vector>

namespace {

using Clock = std::chrono::steady_clock;
using TimePoint = Clock::time_point;

inline long long nowMs() {
  return std::chrono::duration_cast<std::chrono::milliseconds>(Clock::now().time_since_epoch()).count();
}

inline long long nowNs() {
  return std::chrono::duration_cast<std::chrono::nanoseconds>(Clock::now().time_since_epoch()).count();
}

struct Entry {
  std::string val;
  long long expireAt = 0; // 0 = 永不过期（单调时钟 ms）
  long long lastUse = 0;  // 最近访问时间（单调时钟 ns），LRU 与前缀裁剪用
};

struct Shard {
  std::mutex mu;
  std::unordered_map<std::string, Entry> kv;
  std::list<std::string> lru; // front = 最近使用；仅存仍存在的 key
  std::unordered_map<std::string, std::list<std::string>::iterator> pos;

  std::unordered_map<std::string, std::unordered_map<std::string, double>> zsets;
};

inline uint64_t mix64(uint64_t x) {
  x ^= x >> 30;
  x *= 0xbf58476d1ce4e5b9ULL;
  x ^= x >> 27;
  x *= 0x94d049bb133111ebULL;
  x ^= x >> 31;
  return x;
}

// FNV-1a 的低位混合偏弱，分片取模前再做一次 splitmix 终结，改善连续/相似键的分片分布。
inline uint64_t hashKey(const char* p, size_t n) {
  uint64_t h = 1469598103934665603ULL;
  for (size_t i = 0; i < n; i++) {
    h ^= (uint8_t)p[i];
    h *= 1099511628211ULL;
  }
  return mix64(h);
}

bool expired(const Entry& e, long long now) { return e.expireAt > 0 && now >= e.expireAt; }

const long long kMaxTTLMs = 100LL * 365 * 24 * 3600 * 1000; // 100 年，防 now+ttl 溢出
long long clampTTL(long long ttl_ms) {
  if (ttl_ms <= 0) return 0;
  return ttl_ms > kMaxTTLMs ? kMaxTTLMs : ttl_ms;
}

// 单集合容量上限：超过 10 万成员时只留分数最高的 5 万。
// 先构造新表再 swap，分配失败时保留原集合，避免中途 clear 造成数据丢失。
using ZMap = std::unordered_map<std::string, double>;

void pruneZSet(ZMap& z) {
  if (z.size() <= 100000) return;
  std::vector<std::pair<std::string, double>> items(z.begin(), z.end());
  std::sort(items.begin(), items.end(), [](const auto& a, const auto& b2) { return a.second > b2.second; });
  ZMap keep;
  keep.reserve(50000);
  for (size_t i = 0; i < 50000 && i < items.size(); i++) keep.emplace(items[i].first, items[i].second);
  z.swap(keep);
}

// 写入 zset 成员并裁剪；新建的空 zset 在成员写入失败时回滚，避免残留空集合。
void zsetPut(Shard& s, const std::string& zk, const std::string& m, double v) {
  auto it = s.zsets.find(zk);
  bool created = false;
  if (it == s.zsets.end()) {
    auto res = s.zsets.emplace(zk, ZMap());
    it = res.first;
    created = true;
  }
  try {
    it->second[m] = v;
    pruneZSet(it->second);
  } catch (...) {
    if (created && it->second.empty()) s.zsets.erase(it);
    throw;
  }
}

void touch(Shard& s, const std::string& k, Entry& e) {
  long long now = nowNs();
  e.lastUse = now;
  auto it = s.pos.find(k);
  if (it != s.pos.end()) {
    s.lru.splice(s.lru.begin(), s.lru, it->second);
    it->second = s.lru.begin();
  } else {
    s.lru.push_front(k);
    try {
      s.pos.emplace(k, s.lru.begin());
    } catch (...) {
      // pos 插入失败时回滚 lru，避免留下无主节点（后续淘汰会误删同名新键）
      s.lru.pop_front();
      throw;
    }
  }
}

// 写入 kv 并同步 LRU；新键在 touch 失败时回滚 kv，避免条目脱离 LRU 管理。
void storeEntry(Shard& s, const std::string& k, Entry&& e) {
  auto it = s.kv.find(k);
  if (it == s.kv.end()) {
    auto res = s.kv.emplace(k, std::move(e));
    try {
      touch(s, k, res.first->second);
    } catch (...) {
      s.kv.erase(res.first);
      throw;
    }
    return;
  }
  Entry old = std::move(it->second);
  it->second = std::move(e);
  try {
    touch(s, k, it->second);
  } catch (...) {
    it->second = std::move(old);
    throw;
  }
}

void removeKey(Shard& s, const std::string& k) {
  s.kv.erase(k);
  auto it = s.pos.find(k);
  if (it != s.pos.end()) {
    s.lru.erase(it->second);
    s.pos.erase(it);
  }
}

void evictOverflow(Shard& s, int cap) {
  // 按 LRU 从尾部淘汰直到不超过分片容量
  while (!s.lru.empty()) {
    bool over = cap > 0 && s.kv.size() > (size_t)cap;
    if (!over) break;
    const std::string k = s.lru.back(); // 拷贝：erase 后原引用失效
    removeKey(s, k);
  }
}

inline void putU32(std::string& b, uint32_t v) {
  for (int i = 0; i < 4; i++) b.push_back((char)((v >> (8 * i)) & 0xFF));
}
inline void putF64(std::string& b, double d) {
  uint64_t v;
  memcpy(&v, &d, 8);
  for (int i = 0; i < 8; i++) b.push_back((char)((v >> (8 * i)) & 0xFF));
}
inline void putI64(std::string& b, long long v) {
  uint64_t u = (uint64_t)v; // 固定按二补码小端输出，避免负数右移的实现定义行为
  for (size_t i = 0; i < 8; i++) b.push_back((char)((u >> (8 * i)) & 0xFF));
}

} // namespace

struct qzcache {
  int shards = 64;
  int capPerShard = 0;
  Shard* sh = nullptr; // new Shard[shards]：Shard 含 mutex 不可移动，不能用 vector
  // 统计用原子计数，避免每次 Get 都抢全局互斥锁（分片缓存的主要热点）
  std::atomic<long long> hits{0};
  std::atomic<long long> misses{0};

  Shard& shardFor(const void* key, int klen) {
    uint64_t h = hashKey((const char*)key, (size_t)klen);
    return sh[(size_t)(h % (uint64_t)shards)];
  }
};

extern "C" {

qzcache* qzcache_new(int shards, int capacity_per_shard) {
  if (shards <= 0) shards = 64;
  if (shards > 1024) shards = 1024;
  try {
    // 用 unique_ptr 接管：分片数组分配失败时不会泄漏 qzcache 对象本身
    std::unique_ptr<qzcache> c(new qzcache());
    c->shards = shards;
    c->capPerShard = capacity_per_shard > 0 ? capacity_per_shard : 0;
    c->sh = new Shard[(size_t)shards];
    return c.release();
  } catch (...) {
    return nullptr;
  }
}

void qzcache_free(qzcache* c) {
  if (!c) return;
  delete[] c->sh;
  delete c;
}

int qzcache_set(qzcache* c, const void* key, int klen, const void* val, int vlen, long long ttl_ms) {
  if (!c || !key || klen <= 0 || vlen < 0 || (!val && vlen > 0)) return -1;
  try {
    std::string k((const char*)key, (size_t)klen);
    Shard& s = c->shardFor(key, klen);
    std::lock_guard<std::mutex> lk(s.mu);
    long long now = nowMs();
    Entry e;
    e.val.assign(val ? (const char*)val : "", (size_t)vlen);
    long long ttl = clampTTL(ttl_ms);
    e.expireAt = ttl > 0 ? now + ttl : 0;
    e.lastUse = nowNs();
    storeEntry(s, k, std::move(e));
    evictOverflow(s, c->capPerShard);
    return 0;
  } catch (...) {
    return -1;
  }
}

int qzcache_get(qzcache* c, const void* key, int klen, void** out, int* outlen) {
  // 先清零有效输出指针：参数错误等任何失败路径，调用方都能安全 free(NULL)
  if (out) *out = nullptr;
  if (outlen) *outlen = 0;
  if (!c || !key || klen <= 0 || !out || !outlen) return -1;
  try {
    Shard& s = c->shardFor(key, klen);
    std::string k((const char*)key, (size_t)klen);
    std::lock_guard<std::mutex> lk(s.mu);
    long long now = nowMs();
    auto it = s.kv.find(k);
    if (it == s.kv.end() || expired(it->second, now)) {
      if (it != s.kv.end()) removeKey(s, k);
      c->misses.fetch_add(1, std::memory_order_relaxed);
      return 0;
    }
    touch(s, k, it->second);
    const std::string& v = it->second.val;
    if (v.size() > (size_t)INT32_MAX) return -1;
    void* mem = malloc(v.size() ? v.size() : 1);
    if (!mem) return -1;
    if (!v.empty()) memcpy(mem, v.data(), v.size());
    *out = mem;
    *outlen = (int)v.size();
    c->hits.fetch_add(1, std::memory_order_relaxed);
    return 1;
  } catch (...) {
    return -1;
  }
}

int qzcache_del(qzcache* c, const void* key, int klen) {
  if (!c || !key || klen <= 0) return -1;
  try {
    Shard& s = c->shardFor(key, klen);
    std::string k((const char*)key, (size_t)klen);
    std::lock_guard<std::mutex> lk(s.mu);
    removeKey(s, k);
    return 0;
  } catch (...) {
    return -1;
  }
}

int qzcache_touch(qzcache* c, const void* key, int klen, long long ttl_ms) {
  if (!c || !key || klen <= 0) return -1;
  try {
    Shard& s = c->shardFor(key, klen);
    std::string k((const char*)key, (size_t)klen);
    std::lock_guard<std::mutex> lk(s.mu);
    long long now = nowMs();
    auto it = s.kv.find(k);
    if (it == s.kv.end()) return 0;
    if (expired(it->second, now)) {
      removeKey(s, k);
      return 0;
    }
    touch(s, k, it->second);
    long long ttl = clampTTL(ttl_ms);
    it->second.expireAt = ttl > 0 ? now + ttl : 0;
    return 1;
  } catch (...) {
    return -1;
  }
}

long long qzcache_incr(qzcache* c, const void* key, int klen, long long ttl_ms) {
  if (!c || !key || klen <= 0) return 0;
  try {
    Shard& s = c->shardFor(key, klen);
    std::string k((const char*)key, (size_t)klen);
    std::lock_guard<std::mutex> lk(s.mu);
    long long now = nowMs();
    uint64_t u = 0;
    auto it = s.kv.find(k);
    bool fresh = (it == s.kv.end() || expired(it->second, now));
    long long keepExp = 0;
    if (!fresh) {
      keepExp = it->second.expireAt;
      if (it->second.val.size() >= 8) {
        const uint8_t* p = (const uint8_t*)it->second.val.data();
        for (size_t i = 0; i < 8; i++) u |= (uint64_t)p[i] << (8 * i);
      }
    }
    long long n = 0;
    memcpy(&n, &u, sizeof(n)); // 按位还原有符号计数，避免移位/转换未定义行为
    // 达到 LLONG_MAX 后饱和，避免有符号整数溢出（C++ 未定义行为）
    if (n < std::numeric_limits<long long>::max()) n++;
    uint64_t outU = (uint64_t)n; // 负数按二补码取模转换，位模式确定
    Entry e;
    e.val.resize(8);
    for (size_t i = 0; i < 8; i++) e.val[i] = (char)((outU >> (8 * i)) & 0xFF);
    long long ttl = clampTTL(ttl_ms);
    e.expireAt = fresh ? (ttl > 0 ? now + ttl : 0) : keepExp;
    e.lastUse = nowNs();
    storeEntry(s, k, std::move(e));
    evictOverflow(s, c->capPerShard);
    return n;
  } catch (...) {
    return 0;
  }
}

int qzcache_zadd(qzcache* c, const void* zkey, int zklen, const void* member, int mlen, double score) {
  if (!c || !zkey || zklen <= 0 || !member || mlen <= 0) return -1;
  // NaN / Inf 会破坏排序比较器的严格弱序，必须拒绝
  if (!std::isfinite(score)) return -1;
  try {
    Shard& s = c->shardFor(zkey, zklen);
    std::string zk((const char*)zkey, (size_t)zklen);
    std::string m((const char*)member, (size_t)mlen);
    std::lock_guard<std::mutex> lk(s.mu);
    zsetPut(s, zk, m, score);
    return 0;
  } catch (...) {
    return -1;
  }
}

double qzcache_zincr(qzcache* c, const void* zkey, int zklen, const void* member, int mlen, double delta) {
  if (!c || !zkey || zklen <= 0 || !member || mlen <= 0) return 0;
  if (!std::isfinite(delta)) return 0;
  try {
    Shard& s = c->shardFor(zkey, zklen);
    std::string zk((const char*)zkey, (size_t)zklen);
    std::string m((const char*)member, (size_t)mlen);
    std::lock_guard<std::mutex> lk(s.mu);
    double cur = 0;
    auto it = s.zsets.find(zk);
    if (it != s.zsets.end()) {
      auto mi = it->second.find(m);
      if (mi != it->second.end()) cur = mi->second;
    }
    double v = cur + delta;
    if (!std::isfinite(v)) return 0;
    zsetPut(s, zk, m, v);
    return v;
  } catch (...) {
    return 0;
  }
}

int qzcache_del_zset(qzcache* c, const void* zkey, int zklen) {
  if (!c || !zkey || zklen <= 0) return -1;
  try {
    Shard& s = c->shardFor(zkey, zklen);
    std::string zk((const char*)zkey, (size_t)zklen);
    std::lock_guard<std::mutex> lk(s.mu);
    s.zsets.erase(zk);
    return 0;
  } catch (...) {
    return -1;
  }
}

int qzcache_ztrim(qzcache* c, const void* zkey, int zklen, long long max) {
  if (!c || !zkey || zklen <= 0) return -1;
  if (max <= 0) return 0; // 与 MemCache / Redis 后端一致：max<=0 不裁剪
  try {
    Shard& s = c->shardFor(zkey, zklen);
    std::string zk((const char*)zkey, (size_t)zklen);
    std::lock_guard<std::mutex> lk(s.mu);
    auto it = s.zsets.find(zk);
    if (it == s.zsets.end() || (long long)it->second.size() <= max) return 0;
    std::vector<std::pair<std::string, double>> items(it->second.begin(), it->second.end());
    std::sort(items.begin(), items.end(), [](const auto& a, const auto& b2) { return a.second > b2.second; });
    std::unordered_map<std::string, double> keep;
    keep.reserve((size_t)max);
    for (size_t i = 0; i < (size_t)max && i < items.size(); i++) keep.emplace(items[i].first, items[i].second);
    it->second.swap(keep);
    return 0;
  } catch (...) {
    return -1;
  }
}

int qzcache_zrevall(qzcache* c, const void* zkey, int zklen, int n, void** out, int* outlen) {
  if (out) *out = nullptr;
  if (outlen) *outlen = 0;
  if (!c || !zkey || zklen <= 0 || !out || !outlen) return -1;
  try {
    Shard& s = c->shardFor(zkey, zklen);
    std::string zk((const char*)zkey, (size_t)zklen);
    std::vector<std::pair<std::string, double>> items;
    {
      std::lock_guard<std::mutex> lk(s.mu);
      auto it = s.zsets.find(zk);
      if (it == s.zsets.end()) return 0;
      items.assign(it->second.begin(), it->second.end());
    }
    std::sort(items.begin(), items.end(), [](const auto& a, const auto& b2) {
      if (a.second != b2.second) return a.second > b2.second;
      return a.first < b2.first;
    });
    if (n > 0 && (size_t)n < items.size()) items.resize((size_t)n);
    if (items.empty()) return 0;
    std::string buf;
    uint64_t total = 0;
    for (const auto& kv : items) {
      if (kv.first.size() > 0xFFFFFFFFULL) return -1;
      total += 12 + kv.first.size();
      if (total > 0x7FFFFFFFULL) return -1;
    }
    buf.reserve((size_t)total);
    for (const auto& kv : items) {
      putF64(buf, kv.second);
      putU32(buf, (uint32_t)kv.first.size());
      buf.append(kv.first);
    }
    void* mem = malloc(buf.size());
    if (!mem) return -1;
    memcpy(mem, buf.data(), buf.size());
    *out = mem;
    *outlen = (int)buf.size();
    return (int)items.size();
  } catch (...) {
    return -1;
  }
}

void qzcache_clear(qzcache* c) {
  if (!c) return;
  for (int i = 0; i < c->shards; i++) {
    Shard& s = c->sh[i];
    std::lock_guard<std::mutex> lk(s.mu);
    s.kv.clear();
    s.lru.clear();
    s.pos.clear();
    s.zsets.clear();
  }
}

long long qzcache_entries(qzcache* c) {
  if (!c) return 0;
  long long n = 0;
  long long now = nowMs();
  for (int i = 0; i < c->shards; i++) {
    Shard& s = c->sh[i];
    std::lock_guard<std::mutex> lk(s.mu);
    for (const auto& kv : s.kv) {
      if (!expired(kv.second, now)) n++;
    }
    for (auto& z : s.zsets) n += (long long)z.second.size();
  }
  return n;
}

long long qzcache_evict_prefix(qzcache* c, const void* prefix, int plen, long long max) {
  if (!c || !prefix || plen <= 0 || max <= 0) return 0;
  try {
  std::string p((const char*)prefix, (size_t)plen);
  long long now = nowMs();
  struct Cand {
    std::string k;
    long long lastUse;
    int shard;
  };
  std::vector<Cand> cands;
  std::vector<std::string> dead;
  for (int i = 0; i < c->shards; i++) {
    Shard& s = c->sh[i];
    std::lock_guard<std::mutex> lk(s.mu);
    for (auto it = s.kv.begin(); it != s.kv.end();) {
      if (it->first.size() >= p.size() && it->first.compare(0, p.size(), p) == 0) {
        if (expired(it->second, now)) {
          dead.push_back(it->first);
          ++it;
          continue;
        }
        cands.push_back(Cand{it->first, it->second.lastUse, i});
      }
      ++it;
    }
    for (const auto& d : dead) removeKey(s, d);
    dead.clear();
  }
  if ((long long)cands.size() <= max) return (long long)cands.size();
  std::sort(cands.begin(), cands.end(), [](const Cand& a, const Cand& b) { return a.lastUse < b.lastUse; });
  long long over = (long long)cands.size() - max;
  long long removed = 0;
  for (size_t i = 0; i < cands.size() && removed < over; i++) {
    Shard& s = c->sh[cands[i].shard];
    std::lock_guard<std::mutex> lk(s.mu);
    auto it = s.kv.find(cands[i].k);
    if (it == s.kv.end()) continue;
    // 快照后被其他线程访问/续保过的键不再淘汰，避免误删刚写入的热点条目
    if (expired(it->second, now) || it->second.lastUse == cands[i].lastUse) {
      removeKey(s, cands[i].k);
      removed++;
    }
  }
  if (removed >= over) return max;
  // 有被并发刷新的键被跳过：重新统计剩余有效条目，返回值保持真实
  long long remain = 0;
  long long now2 = nowMs();
  for (int i = 0; i < c->shards; i++) {
    Shard& s = c->sh[i];
    std::lock_guard<std::mutex> lk(s.mu);
    for (auto it = s.kv.begin(); it != s.kv.end(); ++it) {
      if (it->first.size() >= p.size() && it->first.compare(0, p.size(), p) == 0 &&
          !expired(it->second, now2))
        remain++;
    }
  }
  return remain;
  } catch (...) {
    return 0;
  }
}

long long qzcache_count_prefix(qzcache* c, const void* prefix, int plen) {
  if (!c || !prefix || plen <= 0) return 0;
  try {
  std::string p((const char*)prefix, (size_t)plen);
  long long now = nowMs();
  long long n = 0;
  for (int i = 0; i < c->shards; i++) {
    Shard& s = c->sh[i];
    std::lock_guard<std::mutex> lk(s.mu);
    for (auto it = s.kv.begin(); it != s.kv.end(); ++it) {
      if (it->first.size() >= p.size() && it->first.compare(0, p.size(), p) == 0 && !expired(it->second, now)) n++;
    }
  }
  return n;
  } catch (...) {
    return 0;
  }
}

void qzcache_stats(qzcache* c, long long* hits, long long* misses) {
  if (hits) *hits = 0;
  if (misses) *misses = 0;
  if (!c) return;
  if (hits) *hits = c->hits.load(std::memory_order_relaxed);
  if (misses) *misses = c->misses.load(std::memory_order_relaxed);
}

void qzcache_freebuf(void* p) { free(p); }

} // extern "C"
