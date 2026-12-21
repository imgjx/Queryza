// QZPACK：Queryza 自研超大文件 KV 数据格式（见 qzpack.h 说明）。
// 纯 C++17，无第三方依赖；写端流式追加，读端 mmap + 索引二分 + Bloom。
#include "qzpack.h"

#include <sys/mman.h>
#include <sys/stat.h>
#include <fcntl.h>
#include <unistd.h>

#include <algorithm>
#include <cstdio>
#include <cstring>
#include <limits>
#include <new>
#include <string>
#include <utility>
#include <vector>

#if defined(__x86_64__)
#include <nmmintrin.h>
#endif

namespace {

const char kMagic[8] = {'Q', 'Z', 'P', 'A', 'C', 'K', '1', '\0'};
const uint32_t kVersion = 1;
const size_t kFooterSize = 68;
const int kBloomBitsPerKey = 10;
const int kBloomHashes = 7;
// 单块记录数上限：写端每块最多 512 条（超过即刷块），这里留 8 倍余量。
// 限制恶意 block payload 用极小记录堆出海量 std::string 造成内存放大。
const uint64_t kMaxBlockRecords = 4096;
// 单条 key/value 长度上限与 C/Go API 的 int 上限一致（2GiB-1）：
// 超限数据不可能由写端产生，读端提前拒绝，避免为不可返回的字段分配巨量内存。
const uint64_t kMaxFieldLen = (uint64_t)std::numeric_limits<int>::max();

// ---------- CRC32C（Castagnoli，软件表；局部静态变量线程安全初始化） ----------
struct Crc32cTable {
  uint32_t t[256];
  Crc32cTable() {
    for (uint32_t i = 0; i < 256; i++) {
      uint32_t c = i;
      for (int k = 0; k < 8; k++) c = (c & 1) ? (0x82F63B78u ^ (c >> 1)) : (c >> 1);
      t[i] = c;
    }
  }
};

uint32_t crc32c_sw(const void* data, size_t n) {
  static const Crc32cTable tab;
  const uint8_t* p = (const uint8_t*)data;
  uint32_t c = 0xFFFFFFFFu;
  for (size_t i = 0; i < n; i++) c = tab.t[(c ^ p[i]) & 0xFF] ^ (c >> 8);
  return c ^ 0xFFFFFFFFu;
}

#if defined(__x86_64__) && (defined(__GNUC__) || defined(__clang__))
// 硬件 SSE4.2 CRC32C（Castagnoli）指令，结果与软件表完全一致；
// 运行期探测，以便在无该指令的 CPU / 其他架构上回退到软件实现。
__attribute__((target("sse4.2")))
uint32_t crc32c_hw(const uint8_t* p, size_t n) {
  uint64_t crc = 0xFFFFFFFFu;
  while (n >= 8) {
    uint64_t v;
    memcpy(&v, p, 8);
    crc = _mm_crc32_u64(crc, v);
    p += 8;
    n -= 8;
  }
  while (n > 0) {
    crc = _mm_crc32_u8((uint32_t)crc, *p++);
    n--;
  }
  return (uint32_t)crc ^ 0xFFFFFFFFu;
}
#endif

uint32_t crc32c(const void* data, size_t n) {
#if defined(__x86_64__) && (defined(__GNUC__) || defined(__clang__))
  static const bool hw = __builtin_cpu_supports("sse4.2");
  if (hw) return crc32c_hw((const uint8_t*)data, n);
#endif
  return crc32c_sw(data, n);
}

void putU32(std::string& out, uint32_t v) {
  out.push_back((char)(v & 0xFF));
  out.push_back((char)((v >> 8) & 0xFF));
  out.push_back((char)((v >> 16) & 0xFF));
  out.push_back((char)((v >> 24) & 0xFF));
}
void putU64(std::string& out, uint64_t v) {
  for (int i = 0; i < 8; i++) out.push_back((char)((v >> (8 * i)) & 0xFF));
}
uint32_t getU32(const uint8_t* p) {
  return (uint32_t)p[0] | ((uint32_t)p[1] << 8) | ((uint32_t)p[2] << 16) | ((uint32_t)p[3] << 24);
}
uint64_t getU64(const uint8_t* p) {
  uint64_t v = 0;
  for (int i = 0; i < 8; i++) v |= (uint64_t)p[i] << (8 * i);
  return v;
}
void putVarint(std::string& out, uint64_t v) {
  while (v >= 0x80) {
    out.push_back((char)((v & 0x7F) | 0x80));
    v >>= 7;
  }
  out.push_back((char)v);
}
// 最多 10 字节（64 位），拒绝任何截断、超长或溢出的编码。
bool getVarint(const uint8_t* p, size_t n, size_t& pos, uint64_t& out) {
  out = 0;
  int shift = 0;
  while (pos < n) {
    if (shift > 63) return false;
    uint8_t b = p[pos++];
    if (shift == 63 && (b & 0x7E) != 0) return false; // 第 10 字节只能带 1 位有效位
    out |= (uint64_t)(b & 0x7F) << shift;
    if ((b & 0x80) == 0) return true;
    if (shift == 63) return false; // 第 10 字节仍续位 -> 溢出
    shift += 7;
  }
  return false;
}

// ---------- Bloom ----------
uint64_t fnv1a64(const void* data, size_t n) {
  const uint8_t* p = (const uint8_t*)data;
  uint64_t h = 1469598103934665603ULL;
  for (size_t i = 0; i < n; i++) {
    h ^= p[i];
    h *= 1099511628211ULL;
  }
  return h;
}
uint64_t mix64(uint64_t x) {
  x ^= x >> 30;
  x *= 0xbf58476d1ce4e5b9ULL;
  x ^= x >> 27;
  x *= 0x94d049bb133111ebULL;
  x ^= x >> 31;
  return x;
}
struct HashPair {
  uint64_t h1, h2;
};
inline HashPair keyHashes(const char* k, size_t n) {
  uint64_t h1 = fnv1a64(k, n);
  return {h1, mix64(h1 ^ 0x9e3779b97f4a7c15ULL) | 1ULL};
}

struct BlockRef {
  std::string firstKey;
  uint64_t off;
  uint32_t len; // 整个块帧长度（len+crc+payload）
};

// 块编码：payload 记录 key 相对上一条的公共前缀，减少 key 冗余。
void encodeBlock(const std::vector<std::pair<std::string, std::string>>& recs, std::string& payload) {
  payload.clear();
  putVarint(payload, recs.size());
  std::string prev;
  for (const auto& kv : recs) {
    size_t shared = 0;
    size_t lim = std::min(prev.size(), kv.first.size());
    while (shared < lim && prev[shared] == kv.first[shared]) shared++;
    putVarint(payload, shared);
    putVarint(payload, kv.first.size() - shared);
    putVarint(payload, kv.second.size());
    payload.append(kv.first.data() + shared, kv.first.size() - shared);
    payload.append(kv.second);
    prev = kv.first;
  }
}

// 解码并严格校验：边界（无整数回绕）、块内 key 严格递增、末尾无多余字节。
bool decodeBlock(const uint8_t* p, size_t n, std::vector<std::pair<std::string, std::string>>& out) {
  size_t pos = 0;
  uint64_t cnt = 0;
  if (!getVarint(p, n, pos, cnt)) return false;
  // 每条记录至少 3 个 varint 字节（shared/slen/vlen），先按剩余字节收紧上限，
  // 防伪造巨量 count 空转与内存放大
  if (cnt > (uint64_t)(n - pos) / 3) return false;
  if (cnt > kMaxBlockRecords) return false;
  out.clear();
  out.reserve((size_t)std::min<uint64_t>(cnt, 512));
  std::string prev;
  for (uint64_t i = 0; i < cnt; i++) {
    uint64_t shared = 0, slen = 0, vlen = 0;
    if (!getVarint(p, n, pos, shared) || !getVarint(p, n, pos, slen) || !getVarint(p, n, pos, vlen))
      return false;
    if (shared > (uint64_t)prev.size()) return false;
    if (slen > kMaxFieldLen || shared > kMaxFieldLen - slen) return false;
    if (slen > (uint64_t)(n - pos)) return false;
    std::string k = prev.substr(0, (size_t)shared);
    k.append((const char*)p + pos, (size_t)slen);
    pos += (size_t)slen;
    if (vlen > kMaxFieldLen) return false;
    if (vlen > (uint64_t)(n - pos)) return false;
    std::string v((const char*)p + pos, (size_t)vlen);
    pos += (size_t)vlen;
    if (i > 0 && !(out.back().first < k)) return false; // 块内 key 必须严格递增
    out.emplace_back(std::move(k), std::move(v));
    prev = out.back().first;
  }
  return pos == n;
}

// 帧区域 [off, off + 8 + payloadLen) 必须完整落在 [0, limit] 内（调用前 off 已 <= limit）。
bool frameFits(uint64_t off, uint32_t payloadLen, uint64_t limit) {
  if (off > limit) return false;
  uint64_t avail = limit - off;
  return (uint64_t)payloadLen + 8 <= avail;
}

} // namespace

struct qzpack_writer {
  std::string path;
  FILE* fp = nullptr;
  int blockTarget = 4096;
  uint64_t off = 0;

  std::vector<std::pair<std::string, std::string>> cur;
  uint64_t curBytes = 0;
  std::string lastKey;
  bool hasLast = false;

  std::vector<BlockRef> blocks;
  std::vector<HashPair> hashes;
  uint64_t keyCount = 0;
  bool finished = false;
  bool failed = false;

  bool flushBlock() {
    if (cur.empty()) return true;
    std::string payload;
    encodeBlock(cur, payload);
    if ((uint64_t)payload.size() + 8 > 0xFFFFFFFFULL) return false; // 单块超过 4GB 帧上限
    std::string frame;
    putU32(frame, (uint32_t)payload.size());
    putU32(frame, crc32c(payload.data(), payload.size()));
    frame.append(payload);
    if (fwrite(frame.data(), 1, frame.size(), fp) != frame.size()) return false;
    BlockRef ref;
    ref.firstKey = cur.front().first;
    ref.off = off;
    ref.len = (uint32_t)frame.size();
    blocks.push_back(std::move(ref));
    off += frame.size();
    cur.clear();
    curBytes = 0;
    return true;
  }
};

struct qzpack_reader {
  int fd = -1;
  const uint8_t* map = nullptr;
  uint64_t fileSize = 0;

  std::vector<BlockRef> index;
  uint64_t keyCount = 0;

  const uint8_t* bloom = nullptr;
  uint32_t bloomLen = 0;
  const uint8_t* bloomBits = nullptr; // 指向位图（跳过 8 字节帧头）
  uint32_t bloomBitsLen = 0;

  // 最近一次访问块的缓存（含校验后的解码结果），加速相邻点查/顺序扫描
  bool blockCached = false;
  size_t cachedBlockIdx = 0;
  std::vector<std::pair<std::string, std::string>> cachedRecs;

  bool bloomMaybe(const char* k, size_t n) const {
    if (!bloomBits || bloomBitsLen == 0) return true;
    uint64_t bits = (uint64_t)bloomBitsLen * 8;
    HashPair hp = keyHashes(k, n);
    for (int i = 0; i < kBloomHashes; i++) {
      uint64_t h = (hp.h1 + (uint64_t)i * hp.h2) % bits;
      if (!(bloomBits[h >> 3] & (1u << (h & 7)))) return false;
    }
    return true;
  }

  bool loadBlock(size_t idx) {
    if (idx >= index.size()) return false;
    if (blockCached && cachedBlockIdx == idx) return true;
    const BlockRef& ref = index[idx];
    if (ref.len < 8 || ref.off > fileSize || (uint64_t)ref.len > fileSize - ref.off) return false;
    const uint8_t* p = map + ref.off;
    uint32_t payloadLen = getU32(p);
    uint32_t crc = getU32(p + 4);
    if ((uint64_t)payloadLen + 8 != (uint64_t)ref.len) return false;
    const uint8_t* payload = p + 8;
    if (crc32c(payload, payloadLen) != crc) return false;
    std::vector<std::pair<std::string, std::string>> recs;
    if (!decodeBlock(payload, payloadLen, recs)) return false;
    if (recs.empty() || recs.front().first != ref.firstKey) return false; // 与索引不一致视为损坏
    // 块间边界：本块最大 key 必须严格小于下一块首 key，保证全文件有序
    if (idx + 1 < index.size() && !(recs.back().first < index[idx + 1].firstKey)) return false;
    cachedRecs.swap(recs);
    cachedBlockIdx = idx;
    blockCached = true;
    return true;
  }
};

extern "C" {

qzpack_writer* qzpack_writer_open(const char* path, int block_target) {
  if (!path || !*path) return nullptr;
  qzpack_writer* w = nullptr;
  try {
    w = new (std::nothrow) qzpack_writer();
    if (!w) return nullptr;
    w->path = path;
    w->blockTarget = block_target > 0 ? block_target : 4096;
    // 临时文件独占创建 + 不跟随符号链接 + CLOEXEC：防止符号链接攻击与 fd 泄漏给子进程
    int flags = O_WRONLY | O_CREAT | O_EXCL;
#ifdef O_CLOEXEC
    flags |= O_CLOEXEC;
#endif
#ifdef O_NOFOLLOW
    flags |= O_NOFOLLOW;
#endif
    int fd = ::open(path, flags, 0644);
    if (fd < 0) {
      delete w;
      return nullptr;
    }
    w->fp = fdopen(fd, "wb");
    if (!w->fp) {
      // fdopen 失败时 fd 仍归调用方，需要关闭；刚创建的空临时文件也要删掉避免残留
      ::close(fd);
      ::unlink(path);
      delete w;
      return nullptr;
    }
    return w;
  } catch (...) {
    if (w) {
      if (w->fp) fclose(w->fp);
      delete w;
    }
    return nullptr;
  }
}

int qzpack_writer_add(qzpack_writer* w, const void* key, int klen, const void* val, int vlen) {
  if (!w || !w->fp || w->finished || w->failed) return -1;
  if (!key || klen <= 0 || vlen < 0 || (vlen > 0 && !val)) return -1;
  if (w->keyCount >= (1ULL << 30)) return -1; // 与 footer/打开校验上限一致，避免写完再失败
  try {
    std::string k((const char*)key, (size_t)klen);
    std::string v;
    if (vlen > 0) v.assign((const char*)val, (size_t)vlen);
    if (w->hasLast && k <= w->lastKey) return -2; // 必须严格递增
    w->lastKey = k;
    w->hasLast = true;
    w->hashes.push_back(keyHashes(k.data(), k.size()));
    w->keyCount++;
    w->curBytes += (uint64_t)k.size() + (uint64_t)v.size() + 8;
    w->cur.emplace_back(std::move(k), std::move(v));
    if (w->curBytes >= (uint64_t)w->blockTarget || w->cur.size() >= 512) {
      if (!w->flushBlock()) {
        w->failed = true;
        return -1;
      }
    }
    return 0;
  } catch (...) {
    w->failed = true;
    return -1;
  }
}

int qzpack_writer_finish(qzpack_writer* w) {
  if (!w || !w->fp || w->finished || w->failed) return -1;
  try {
    if (!w->flushBlock()) {
      w->failed = true;
      return -1;
    }

    // 索引块
    std::string idx;
    idx.reserve(w->blocks.size() * 24 + 8);
    putVarint(idx, w->blocks.size());
    uint64_t prevOff = 0;
    for (const auto& b : w->blocks) {
      putVarint(idx, b.firstKey.size());
      idx.append(b.firstKey);
      putVarint(idx, b.off - prevOff);
      putVarint(idx, b.len);
      prevOff = b.off;
    }
    if ((uint64_t)idx.size() + 8 > 0xFFFFFFFFULL) {
      w->failed = true;
      return -1;
    }
    uint64_t indexOff = w->off;
    {
      std::string frame;
      putU32(frame, (uint32_t)idx.size());
      putU32(frame, crc32c(idx.data(), idx.size()));
      frame.append(idx);
      if (fwrite(frame.data(), 1, frame.size(), w->fp) != frame.size()) {
        w->failed = true;
        return -1;
      }
      w->off += frame.size();
    }

    // Bloom 位图：每 key 10 bit，至少 64 bit
    uint64_t nkeys = w->keyCount;
    if (nkeys > (1ULL << 30)) { // 10G bits 上限，避免位图长度溢出 u32
      w->failed = true;
      return -1;
    }
    uint64_t nbits = std::max<uint64_t>(64, nkeys * kBloomBitsPerKey);
    nbits = ((nbits + 7) / 8) * 8; // 对齐到字节：读端只能从位图字节数反推总位数，必须一致
    uint64_t nbytes64 = nbits / 8;
    if (nbytes64 + 8 > 0xFFFFFFFFULL) {
      w->failed = true;
      return -1;
    }
    uint32_t nbytes = (uint32_t)nbytes64;
    std::string bits((size_t)nbytes, '\0');
    for (const auto& hp : w->hashes) {
      for (int i = 0; i < kBloomHashes; i++) {
        uint64_t h = (hp.h1 + (uint64_t)i * hp.h2) % nbits;
        bits[(size_t)(h >> 3)] |= (char)(1u << (h & 7));
      }
    }
    uint64_t bloomOff = w->off;
    {
      std::string frame;
      putU32(frame, (uint32_t)bits.size());
      putU32(frame, crc32c(bits.data(), bits.size()));
      frame.append(bits);
      if (fwrite(frame.data(), 1, frame.size(), w->fp) != frame.size()) {
        w->failed = true;
        return -1;
      }
      w->off += frame.size();
    }

    // Footer 68 字节
    std::string ft;
    ft.reserve(kFooterSize);
    ft.append(kMagic, 8);
    putU32(ft, kVersion);
    putU32(ft, 0); // flags
    putU64(ft, w->keyCount);
    putU64(ft, w->blocks.size());
    putU64(ft, indexOff);
    putU32(ft, (uint32_t)idx.size());
    putU32(ft, crc32c(idx.data(), idx.size()));
    putU64(ft, bloomOff);
    putU32(ft, (uint32_t)bits.size());
    putU32(ft, crc32c(bits.data(), bits.size()));
    uint32_t bodyCrc = crc32c(ft.data(), ft.size()); // 覆盖前 64 字节
    putU32(ft, bodyCrc);
    if (fwrite(ft.data(), 1, ft.size(), w->fp) != ft.size()) {
      w->failed = true;
      return -1;
    }
    // 落盘检查：fflush / fsync 失败（如磁盘满）必须报错，不能当成功
    if (fflush(w->fp) != 0 || ferror(w->fp)) {
      w->failed = true;
      return -1;
    }
    if (fsync(fileno(w->fp)) != 0) {
      w->failed = true;
      return -1;
    }
    w->off += ft.size();
    w->finished = true;
    return 0;
  } catch (...) {
    w->failed = true;
    return -1;
  }
}

void qzpack_writer_close(qzpack_writer* w) {
  if (!w) return;
  if (w->fp) fclose(w->fp);
  delete w;
}

qzpack_reader* qzpack_open(const char* path, char* errbuf, int errlen) {
  auto setErr = [&](const char* msg) {
    if (errbuf && errlen > 0) snprintf(errbuf, (size_t)errlen, "%s", msg);
  };
  if (!path || !*path) {
    setErr("empty path");
    return nullptr;
  }
  int oflags = O_RDONLY;
#ifdef O_CLOEXEC
  oflags |= O_CLOEXEC;
#endif
#ifdef O_NONBLOCK
  oflags |= O_NONBLOCK; // 防 FIFO 等特殊文件阻塞 open；普通文件无影响
#endif
  int fd = ::open(path, oflags);
  if (fd < 0) {
    setErr("open failed");
    return nullptr;
  }
  struct stat st;
  if (fstat(fd, &st) != 0) {
    ::close(fd);
    setErr("stat failed");
    return nullptr;
  }
  if (!S_ISREG(st.st_mode)) { // 只接受普通文件：拒绝目录/FIFO/设备等
    ::close(fd);
    setErr("not a regular file");
    return nullptr;
  }
  if (st.st_size < 0 || (uint64_t)st.st_size < (uint64_t)kFooterSize) {
    ::close(fd);
    setErr("file too small");
    return nullptr;
  }
  uint64_t fsize = (uint64_t)st.st_size;
  if (fsize > (uint64_t)std::numeric_limits<size_t>::max()) {
    ::close(fd);
    setErr("file too large");
    return nullptr;
  }
  void* m = mmap(nullptr, (size_t)fsize, PROT_READ, MAP_PRIVATE, fd, 0);
  if (m == MAP_FAILED) {
    ::close(fd);
    setErr("mmap failed");
    return nullptr;
  }
  qzpack_reader* r = nullptr;
  try {
    r = new qzpack_reader();
    r->fd = fd;
    r->map = (const uint8_t*)m;
    r->fileSize = fsize;
    auto bad = [&](const char* msg) -> qzpack_reader* {
      setErr(msg);
      qzpack_close(r);
      return nullptr;
    };

    const uint64_t limit = fsize - (uint64_t)kFooterSize; // 数据区上界（footer 之前）
    const uint8_t* ft = r->map + limit;
    if (memcmp(ft, kMagic, 8) != 0) return bad("bad magic");
    uint32_t version = getU32(ft + 8);
    if (version != kVersion) return bad("unsupported version");
    if (getU32(ft + 12) != 0) return bad("unsupported flags");
    uint32_t bodyCrc = getU32(ft + kFooterSize - 4);
    if (crc32c(ft, kFooterSize - 4) != bodyCrc) return bad("footer crc mismatch");
    r->keyCount = getU64(ft + 16);
    uint64_t blockCount = getU64(ft + 24);
    uint64_t indexOff = getU64(ft + 32);
    uint32_t indexLen = getU32(ft + 40);
    uint32_t indexCrc = getU32(ft + 44);
    uint64_t bloomOff = getU64(ft + 48);
    uint32_t bloomLen = getU32(ft + 56);
    uint32_t bloomCrc = getU32(ft + 60);

    // 计数与写端上限、块数关系一致性（防伪造 footer 统计）
    if (r->keyCount > (1ULL << 30)) return bad("bad key count"); // 写端上限 2^30 keys
    // 每个数据块帧至少 13 字节（8 字节帧头 + count 1 + 空前缀/1 字节 key/空值 3 个 varint + 1 字节 key），
    // 先按数据区大小限制块数，避免伪造巨量 blockCount 驱动索引解析与内存分配。
    if (blockCount > limit / 13 + 1) return bad("bad block count");
    if (blockCount == 0) {
      if (r->keyCount != 0) return bad("bad key count");
    } else if (r->keyCount < blockCount) {
      return bad("bad key count"); // 每块至少 1 条记录
    }

    if (!frameFits(indexOff, indexLen, limit)) return bad("index out of range");
    const uint8_t* idxp = r->map + indexOff;
    if (getU32(idxp) != indexLen || crc32c(idxp + 8, indexLen) != indexCrc)
      return bad("index crc mismatch");
    const uint64_t indexEnd = indexOff + 8 + (uint64_t)indexLen;

    const uint8_t* payload = idxp + 8;
    size_t pos = 0;
    uint64_t cnt = 0;
    if (!getVarint(payload, indexLen, pos, cnt) || cnt != blockCount)
      return bad("bad index count");
    // 每条索引至少 4 字节（klen≥1 + key≥1 + dOff≥1 + blen≥1）：先挡住巨量计数防 OOM / 白跑
    if (cnt > (uint64_t)indexLen / 4 + 1) return bad("bad index count");
    r->index.reserve((size_t)std::min<uint64_t>(cnt, 4096));
    uint64_t off = 0, prevEnd = 0;
    std::string prevKey;
    for (uint64_t i = 0; i < cnt; i++) {
      uint64_t klen = 0, dOff = 0, blen = 0;
      if (!getVarint(payload, indexLen, pos, klen) || klen == 0 || klen > kMaxFieldLen)
        return bad("bad index entry");
      if (klen > (uint64_t)(indexLen - pos)) return bad("bad index entry");
      std::string key((const char*)payload + pos, (size_t)klen);
      pos += (size_t)klen;
      // 注意：key 字节之后才是 dOff / blen
      if (!getVarint(payload, indexLen, pos, dOff) || !getVarint(payload, indexLen, pos, blen))
        return bad("bad index entry");
      if (dOff > std::numeric_limits<uint64_t>::max() - off) return bad("bad index entry");
      off += dOff;
      if (blen < 8 || blen > 0xFFFFFFFFULL) return bad("bad index entry");
      if (i == 0) {
        if (off != 0) return bad("bad block layout");
      } else {
        if (off != prevEnd) return bad("bad block layout");
        if (!(prevKey < key)) return bad("bad index order");
      }
      if (off > indexOff || blen > indexOff - off) return bad("bad block layout");
      r->index.push_back(BlockRef{std::move(key), off, (uint32_t)blen});
      prevEnd = off + blen;
      prevKey = r->index.back().firstKey;
    }
    if (pos != indexLen) return bad("index trailing bytes");
    if (prevEnd != indexOff) return bad("bad block layout");

    // v1 布局固定：数据块 | 索引块 | Bloom | Footer，且紧密排列无空洞。
    // Bloom 位图长度由 keyCount 唯一决定（每 key 10 bit，至少 64 bit，对齐字节），
    // 不符即拒绝：否则伪造/损坏的位图会造成点查静默漏数据（假阴性）。
    uint64_t expectNbits = std::max<uint64_t>(64, r->keyCount * (uint64_t)kBloomBitsPerKey);
    expectNbits = ((expectNbits + 7) / 8) * 8;
    uint64_t expectBloomLen = expectNbits / 8;
    if ((uint64_t)bloomLen != expectBloomLen) return bad("bad bloom length");
    if (!frameFits(bloomOff, bloomLen, limit)) return bad("bloom out of range");
    if (bloomOff != indexEnd) return bad("bad bloom layout");
    if (indexEnd + 8 + (uint64_t)bloomLen != limit) return bad("bad bloom layout");
    const uint8_t* bp = r->map + bloomOff;
    if (getU32(bp) != bloomLen || crc32c(bp + 8, bloomLen) != bloomCrc)
      return bad("bloom crc mismatch");
    r->bloom = bp;
    r->bloomLen = bloomLen;
    r->bloomBits = bp + 8;
    r->bloomBitsLen = bloomLen;
    return r;
  } catch (...) {
    if (r) {
      qzpack_close(r);
    } else {
      munmap(m, (size_t)fsize);
      ::close(fd);
    }
    setErr("out of memory");
    return nullptr;
  }
}

void qzpack_close(qzpack_reader* r) {
  if (!r) return;
  if (r->map) munmap((void*)r->map, (size_t)r->fileSize);
  if (r->fd >= 0) ::close(r->fd);
  delete r;
}

long long qzpack_count(qzpack_reader* r) { return r ? (long long)r->keyCount : 0; }
long long qzpack_file_size(qzpack_reader* r) { return r ? (long long)r->fileSize : 0; }

int qzpack_bloom_maybe(qzpack_reader* r, const void* key, int klen) {
  if (!r || !key || klen <= 0) return 0;
  try {
    return r->bloomMaybe((const char*)key, (size_t)klen) ? 1 : 0;
  } catch (...) {
    return 0;
  }
}

int qzpack_get(qzpack_reader* r, const void* key, int klen, void** val, int* vlen) {
  // 只要输出指针有效就先清零：任何错误路径调用方都能安全 free(NULL)
  if (val) *val = nullptr;
  if (vlen) *vlen = 0;
  if (!r || !key || klen <= 0 || !val || !vlen) return -1;
  try {
    const char* k = (const char*)key;
    if (!r->bloomMaybe(k, (size_t)klen)) return 0;
    if (r->index.empty()) return 0;
    // 二分找最后一个 firstKey <= k 的块
    size_t lo = 0, hi = r->index.size();
    std::string lookup(k, (size_t)klen);
    while (lo < hi) {
      size_t mid = (lo + hi) / 2;
      if (r->index[mid].firstKey <= lookup)
        lo = mid + 1;
      else
        hi = mid;
    }
    if (lo == 0) return 0;
    size_t bi = lo - 1;
    if (!r->loadBlock(bi)) return -1;
    const auto& recs = r->cachedRecs;
    // 块内有序，二分
    size_t l = 0, h = recs.size();
    while (l < h) {
      size_t mid = (l + h) / 2;
      if (recs[mid].first < lookup)
        l = mid + 1;
      else
        h = mid;
    }
    if (l >= recs.size() || recs[l].first != lookup) return 0;
    const std::string& v = recs[l].second;
    if (v.size() > (size_t)std::numeric_limits<int>::max()) return -1;
    void* out = malloc(v.size() ? v.size() : 1);
    if (!out) return -1;
    if (!v.empty()) memcpy(out, v.data(), v.size());
    *val = out;
    *vlen = (int)v.size();
    return 1;
  } catch (...) {
    return -1;
  }
}

int qzpack_scan(qzpack_reader* r, const void* start, int startlen, const void* end, int endlen,
                int limit, void** out, int* outlen) {
  if (out) *out = nullptr;
  if (outlen) *outlen = 0;
  if (!r || !out || !outlen) return -1;
  if (startlen < 0 || endlen < 0) return -1;
  if ((!start && startlen > 0) || (!end && endlen > 0)) return -1;
  try {
    std::string s = (start && startlen > 0) ? std::string((const char*)start, (size_t)startlen) : std::string();
    bool hasEnd = (end != nullptr);
    std::string e = hasEnd ? std::string((const char*)end, (size_t)endlen) : std::string();

    size_t bi = 0;
    if (start && startlen > 0 && !r->index.empty()) {
      size_t lo = 0, hi = r->index.size();
      while (lo < hi) {
        size_t mid = (lo + hi) / 2;
        if (r->index[mid].firstKey <= s)
          lo = mid + 1;
        else
          hi = mid;
      }
      bi = lo > 0 ? lo - 1 : 0;
    }
    std::string buf;
    int n = 0;
    bool stopped = false;
    for (; bi < r->index.size() && !stopped; bi++) {
      // 下一块首 key 已到上界，整块都不在区间内，无需加载/校验该块
      if (hasEnd && r->index[bi].firstKey >= e) break;
      if (!r->loadBlock(bi)) return -1; // fail-closed：不返回静默截断的结果
      const auto& recs = r->cachedRecs; // 指向当前块缓存，下一次 loadBlock 前有效
      for (const auto& kv : recs) {
        if (start && startlen > 0 && kv.first < s) continue;
        if (hasEnd && kv.first >= e) {
          stopped = true;
          break;
        }
        if (limit > 0 && n >= limit) {
          stopped = true;
          break;
        }
        if (kv.first.size() > 0xFFFFFFFFULL || kv.second.size() > 0xFFFFFFFFULL) return -1;
        if ((uint64_t)buf.size() + 8 + kv.first.size() + kv.second.size() > 0x7FFFFFFFULL) return -1;
        putU32(buf, (uint32_t)kv.first.size());
        buf.append(kv.first);
        putU32(buf, (uint32_t)kv.second.size());
        buf.append(kv.second);
        n++;
        if (limit > 0 && n >= limit) {
          stopped = true;
          break;
        }
      }
    }
    if (n == 0) return 0; // 无命中：不分配缓冲区
    void* mem = malloc(buf.size());
    if (!mem) return -1; // 失败路径保持 *out/*outlen 为清零状态
    memcpy(mem, buf.data(), buf.size());
    *out = mem;
    *outlen = (int)buf.size();
    return n;
  } catch (...) {
    return -1;
  }
}

void qzpack_free(void* p) { free(p); }

} // extern "C"
