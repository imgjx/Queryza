#ifndef QZPACK_H
#define QZPACK_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/*
 * QZPACK：Queryza 自研只读 KV 数据格式（超大文件友好）。
 *
 * 文件布局：
 *   [数据块]*  每块 = uint32 len | uint32 crc32c | payload
 *              payload = varint count + 逐条 (varint sharedPrefix, varint suffixLen,
 *                        varint vlen, key suffix, value)
 *              块内 key 按字典序，前缀压缩；块目标大小默认 4KB。
 *   [索引块]   = uint32 len | uint32 crc32c | payload
 *              payload = varint count + 逐块 (varint klen, 首 key, varint offDelta, varint len)
 *   [Bloom]    = uint32 len | uint32 crc32c | 位图（每 key 10 bit / 7 路）
 *   [Footer]   68 字节固定尾：magic "QZPACK1\0" + 版本 + 计数 + 各段偏移/长度/校验 + 尾部 crc
 *
 * 读取端 mmap 整个文件：footer 校验 → 索引常驻内存 → 点查先过 Bloom，
 * 再在索引上二分，定位唯一数据块；范围扫描按索引顺序顺序读块。
 *
 * 契约与限制：
 *   - 文件不可变。读端 mmap 期间不要原地改写/截断文件；更新请写新文件后
 *     rename 原子替换（Go 封装 OpenWriter/Finish 已如此实现）。
 *   - 线程安全：qzpack_open/close 与读端 reader 的 get/scan 会更新内部块缓存，
 *     同一个 reader 多线程并发调用需调用方加锁（Go 的 Reader 已内置锁）；
 *     bloom_maybe 只读。写端 writer 非线程安全。
 *   - 所有外部输入（footer/索引/块 payload）按不可信数据校验：边界、
 *     严格递增、CRC32C、布局连续性；读端任何函数失败返回负值/0，不抛异常。
 */

typedef struct qzpack_writer qzpack_writer;
typedef struct qzpack_reader qzpack_reader;

/* 写端：key 必须按字典序严格递增（调用方排序）。block_target 目标块字节数，<=0 取 4096。 */
qzpack_writer* qzpack_writer_open(const char* path, int block_target);
int qzpack_writer_add(qzpack_writer* w, const void* key, int klen, const void* val, int vlen);
/* 写完数据块、索引、Bloom 与 footer 并落盘。成功返回 0，失败非 0。 */
int qzpack_writer_finish(qzpack_writer* w);
void qzpack_writer_close(qzpack_writer* w);

/* 读端：打开并校验整个文件结构（不逐块校验，块在首次读取时校验）。失败返回 NULL 并写 errbuf。 */
qzpack_reader* qzpack_open(const char* path, char* errbuf, int errlen);
void qzpack_close(qzpack_reader* r);
long long qzpack_count(qzpack_reader* r);
long long qzpack_file_size(qzpack_reader* r);

/*
 * 点查：命中返回 1，未命中 0，错误 -1。
 * 命中时 *val 为 malloc 分配的拷贝，调用方用 qzpack_free 释放；*vlen 为字节数。
 */
int qzpack_get(qzpack_reader* r, const void* key, int klen, void** val, int* vlen);

/*
 * 范围扫描：[start, end) 字典序区间，start/end 可为 NULL 表示无界；limit<=0 表示不限。
 * 结果打包为单个 malloc 缓冲区：连续 [uint32 klen][key][uint32 vlen][val]（小端）。
 * *out 返回缓冲区（用 qzpack_free 释放），*outlen 返回字节数。
 * 成功返回命中条数，失败 -1。
 */
int qzpack_scan(qzpack_reader* r, const void* start, int startlen, const void* end, int endlen,
                int limit, void** out, int* outlen);

/* 统计：Bloom 命中率等（调试用）。命中返回 1 表示 Bloom 判断可能存在。 */
int qzpack_bloom_maybe(qzpack_reader* r, const void* key, int klen);

void qzpack_free(void* p);

#ifdef __cplusplus
}
#endif

#endif
