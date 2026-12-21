#ifndef QZCACHE_H
#define QZCACHE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/*
 * QZCACHE：Queryza 自研进程内缓存（cgo）。
 * 分片哈希表 + 每分片 LRU + 每键 TTL，另带整数计数器与 zset（热词榜）。
 * 不持久化：缓存数据都能从存储层重算，语义与 memory / redis 后端一致。
 *
 * 线程安全：new 之后除 free 外所有函数均可多线程并发调用（分片锁 + 原子统计）。
 * qzcache_free 前调用方必须保证没有并发在途调用。
 */

typedef struct qzcache qzcache;

/* shards：分片数（<=0 取 64）；capacity_per_shard：每分片最大条数（<=0 不限）。 */
qzcache* qzcache_new(int shards, int capacity_per_shard);
void qzcache_free(qzcache* c);

/* 写入/覆盖键值；ttl_ms<=0 表示不过期。成功 0，失败 -1。 */
int qzcache_set(qzcache* c, const void* key, int klen, const void* val, int vlen, long long ttl_ms);
/* 读取：命中返回 1（*out 为 malloc 拷贝，调用方 qzcache_freebuf），未命中 0，错误 -1。
 * 任何失败路径都会把有效的 *out 与 *outlen 清零，调用方可安全 qzcache_freebuf(*out)。 */
int qzcache_get(qzcache* c, const void* key, int klen, void** out, int* outlen);
int qzcache_del(qzcache* c, const void* key, int klen);
/*
 * 刷新已存在键的过期时间与最近访问时间，不读取/不覆盖值；ttl_ms<=0 表示改为永不过期。
 * 存在且有效返回 1，不存在或已过期返回 0（过期条目惰性清理），参数非法/错误 -1。
 */
int qzcache_touch(qzcache* c, const void* key, int klen, long long ttl_ms);

/*
 * 固定窗口计数器：返回自增后的值。若键不存在或已过期则从 1 开始，并按 ttl_ms 设定过期。
 * 计数以 8 字节小端整数存入缓存，可与 GetJSON + decodeCount 互通（与内存后端同构）。
 */
long long qzcache_incr(qzcache* c, const void* key, int klen, long long ttl_ms);

/* zset：zadd 设置成员分数（覆盖），zincr 原子 +1 并返回新分数。 */
int qzcache_zadd(qzcache* c, const void* zkey, int zklen, const void* member, int mlen, double score);
double qzcache_zincr(qzcache* c, const void* zkey, int zklen, const void* member, int mlen, double delta);
/* 删除整个 zset（按天热词桶过期清理）；不存在也返回 0，参数非法 -1。 */
int qzcache_del_zset(qzcache* c, const void* zkey, int zklen);
/* 只保留分数最高的 max 个成员；max<=0 不裁剪（与 MemCache / Redis 后端一致）。 */
int qzcache_ztrim(qzcache* c, const void* zkey, int zklen, long long max);
/*
 * 按分数降序返回前 n 个成员（n<=0 全部）。打包格式：
 * 连续 [double score(8 字节小端)][uint32 mlen][member]，按 score 降序。
 * 空集合返回 0 且不分配；命中条数返回 >=0，错误 -1。
 * 失败路径同样会把有效的 *out 与 *outlen 清零。
 */
int qzcache_zrevall(qzcache* c, const void* zkey, int zklen, int n, void** out, int* outlen);

/* 清空所有数据。 */
void qzcache_clear(qzcache* c);

/* 统计与容量：当前有效条目数（已过期但未惰性清理的 kv 不计入；zset 成员各按 1 计）。 */
long long qzcache_entries(qzcache* c);

/*
 * 前缀裁剪：统计以 prefix 开头的 kv 条目，若超过 max 则按「最久未访问」淘汰到 max。
 * 返回剩余条数。用于热门查询缓存按节点容量裁剪（与 MemCache 同语义）。
 */
long long qzcache_evict_prefix(qzcache* c, const void* prefix, int plen, long long max);
long long qzcache_count_prefix(qzcache* c, const void* prefix, int plen);

/* 命中/未命中计数（查询缓存调优用）；c 为 NULL 时输出清零。 */
void qzcache_stats(qzcache* c, long long* hits, long long* misses);

void qzcache_freebuf(void* p);

#ifdef __cplusplus
}
#endif

#endif
