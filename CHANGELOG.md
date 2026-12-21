# Changelog

本项目版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## [0.1.7] - 2026-12-21

本轮将自研数据层作为默认：**数据格式 QZPACK、缓存引擎 QZCACHE 开箱即用**，同时补齐抓取 HTTP/HTTPS 策略与安全加固。

### 默认数据层：QZPACK & QZCACHE

- **默认缓存引擎改为 `qzcache`**：`configs/config.yaml`、`configs/config.pgsql.yaml` 与代码默认值统一为 `cache.engine: qzcache`；`memory`（简单进程内 map）与 `redis`（多节点共享热缓存）仍可通过 `cache.engine` 显式选择。配置的后端不可用时按 `qzcache -> memory` 逐级降级并告警，不会因缓存初始化失败退出。
- **QZPACK 超大文件只读 KV 数据格式**（C++17，cgo 静态链接）：前缀压缩数据块、块索引、Bloom 过滤器、CRC32C 校验（支持 SSE4.2 硬件加速并保留软件回退）、mmap 读取与惰性块校验；写入采用临时文件独占创建 + 落盘 + 原子 rename，失败自动清理临时文件。
- **QZCACHE 嵌入式缓存引擎**（C++17，cgo 静态链接）：分片哈希 + 每分片锁 + 每分片 LRU、条目级 TTL 惰性过期、按前缀淘汰、原子计数与 zset（热词榜/热门文档榜）；新增 `Touch` 仅刷新 TTL 与最近访问时间而不覆盖值，避免热门查询续保时回写旧值。
- **健壮性加固**：QZPACK 对负 `blockSize` / 超大参数做 `int -> C.int` 截断保护，输出指针在全部失败路径清零，结构与计数做上限校验；QZCACHE 对计数溢出饱和、拒绝 NaN/Inf 分数、并发 `Close` 等待在途操作、前缀淘汰复核最近访问时间避免误删刚续保的热点条目、热词按天清理旧桶；内存后端修复过期索引清理、计数饱和与并发读取拷贝；Redis 后端 `ZRevAll(n<=0)` 统一返回全部。

### 抓取 HTTP / HTTPS 策略

- 新增 `crawler.allow_http`（默认 `true`）：关闭后只抓 HTTPS，纯 HTTP 地址先确认是否会 301/302 跳转到 HTTPS，会跳转的按 HTTPS 抓取。
- 新增 `crawler.allow_expired_cert`（默认 `false`）：仅放行「证书已过期」这一种情况；证书链、签名、域名匹配、尚未生效及不受信任 CA 仍然严格拒绝。
- 两个开关均支持**节点独立配置覆盖**与后台热更新；节点管理卡片展示当前生效策略。

### 安全与可靠性

- 认证、SSRF 防护、备份导入与权重解析边界加固；抓取遵循 robots.txt 与可识别 UA，默认 UA 标识更新为 `QueryzaBot/0.1.7`。
- 版本号统一更新至 `0.1.7`（Makefile、发布脚本、README 与二进制注入）。

## [0.1.6] - 2026-12-18

- 新增 `awaembedding-v1-flash-1217` 向量模型并设为首选，旧版 `awaembedding-v1-flash` 排在最后。

## [0.1.5] - 2026-12-03

> **版本号说明**：这批改动原先发布为 `0.2.0` 与 `0.2.1`，现合并回 `0.1.5`——功能全在，版本号回调。
> 同时修正了两份文档的性质：LICENSE 保持 MIT 不动，`TERMS.md` 改名 `USAGE-POLICY.md` 并明确
> 「这是作者对预期用途的声明，不是许可条件」，首启也不再要求手打「我同意」。
> 已部署 0.2.x 的实例无需迁移，数据与配置完全兼容。

本轮六块：**站点 meta 摘要优先 + 默认只存摘要**、**缓存默认改用进程内内存**、**节点间数据备份**、
**双引擎与 db 节点**、**合规默认值收紧**、**抓取瞬时并发上限**。

### 站点声明优先，默认不存全文

入库策略从「存不存全文」的二选一，改成按站点意愿分三档（`crawler.store_mode`）：

- **`auto`（默认）**：页面里有 `<meta name="description">` / `og:description` / `twitter:description`，
  就原样存站点自己发布的那段摘要；没有声明才降级存正文前缀（`snippet_only_len`，默认 480 字）。
  站点主动公开、希望被引用的元数据，比我们截取正文更合规，也通常更像人写的摘要。
- **`snippet`**：一律只存正文前缀，忽略 meta。
- **`full`**：存全文，**必须同时 `full_text_ack: true`**。只写 `store_mode: full` 不给确认会被拒绝（API 返回 400），
  而不是静默降级——静默降级会让人以为自己开了全文。

`documents` 新增 `content_kind` 列记录实际存的是什么：`full` / `snippet` / `meta:description`，
审计与排查不用再猜。倒排仍按整页分词建立（`postings` 只有 term/doc_id/tf，不含位置与原文），
召回不受影响，但库里确实没有全文，读者只能看摘要并回源。

### 缓存默认进程内

- 新增 `cache.engine: memory | redis`，**默认 memory**。单机不再需要额外运维一个 Redis，
  只为了一个 60 秒的查询缓存。
- Redis 仍保留：多节点共享热缓存、跨重启保留热词时才需要。连不上时自动降级为内存并打警告，
  而不是让整个服务起不来——缓存里的东西都能重算。
- `store.Cache` 变成接口，内存实现与 Redis 实现同语义：TTL、计数、热词 zset、热门查询 LRU 淘汰、QPS 固定窗口。

### 节点间数据备份

- 新增 `backup_jobs` 表与 `internal/backup`：**节点把自己已有的数据推给副本节点**，不是让副本去重新爬。
- `POST /internal/backup/import` 接收 gzip JSON Lines，HMAC 签名；**导入接口单独放开读写超时**，
  否则一个域名几十万条倒排会被普通 API 的 15 秒读超时切断（实测报 `context canceled`）。
- 幂等：接收方先回退旧倒排的词频再写入。同一域名推两次，`documents` / `postings` / `sum(terms.df)` 完全不变。
- 只传文档与倒排，不传 ID（按 `url_hash` 重分配）与向量（跨模型搬运无意义，各节点自算）。
- 新增 `cluster.peer_addr`（对外域名），与 `master_addrs` 构成双向；节点注册时上报它作为推送目标。
- 新增 `backup.auto`（**默认 false**）、`interval_sec`、`target_node`、`domains`、`max_docs`；
  后台 `GET/PUT/POST /api/v1/admin/backup` 看状态、改策略、立即执行。
- 心跳响应新增 `peers`：节点表随心跳下发，接收方才能验证任意成员的签名；密钥查询支持库回退，新同步的节点无需重启。

### 使用提示与文档口径

原先把 `TERMS.md` 写成「本项目许可的一部分」，并写了「违反即自动终止授权」。这两句都不成立：
MIT 许可一旦授予，作者无权附加条件，也无权收回。已改成：

- **LICENSE 不动**，仍是标准 MIT 全文。
- **`TERMS.md` → `USAGE-POLICY.md`**：开头明写「这是作者对预期用途的声明，不是许可条件」，
  并加一节说明「本文件不授予、也不削减任何权利；违反本文件不会导致 MIT 许可终止」，与 LICENSE 冲突时以 LICENSE 为准。
- 删掉「part of this project's license」和「自动终止授权」两类表述；`DISCLAIMER.md` 顶部同步降级为
  「展开许可证里的免责条款，不是许可条件」；README 的「禁止事项」改为「作者不支持的用法」。
- **首次启动不再要求手打「我同意」**：打印一段使用提示，**回车继续**。让使用者先「签字」才准运行这段代码，
  MIT 下没有正当性——别人没有义务先同意什么才能用。非交互环境（systemd / Docker / CI）打印后直接继续；
  `-accept-terms` 换为 `-skip-notice`（跳过等待），旧参数保留为兼容别名——
  未知参数会让 flag 解析直接退出，不该因为改个名字把在跑的实例停掉。
- 展示记录仍写 `system_config`（key 由 `terms_consent` 改为 `usage_notice`），只是运营留痕，不是授权凭证。

### 抓取瞬时并发上限

队列有 `queue_max_pending`，并发原来只有 `concurrency` 一道口子：后台或节点配置把它调大就直接生效，没有天花板。

- 新增 `crawler.max_inflight`（默认 64，上限 4096），**实际生效取 `min(concurrency, max_inflight)`**。
- 派发与 worker 池两处同时受它约束，`spawnWorkers` 内部再夹一道，绕过调度器也扩不出去。
- 后台配置页与 `/api/v1/admin/config` 暴露 `max_inflight` 与当前 `inflight_now`，改完立即热生效。
- 配套单测：`limit()` 在「并发 200 / 上限 64」「上限 1000 / 并发 200」等组合下的取值。

### 测试

- 新增 `internal/store/zz_cache_test.go`：TTL 过期、热词 zset、热门查询淘汰、ZTrim、引擎归一化。
- 新增 `internal/crawler/zz_meta_test.go`：meta 摘要优先级、`storableText` 三档策略、UA 可识别性告警。
- `internal/config/zz_verify_test.go` 补 `StoreModeResolved` 与 `QueueCap`。

### 同批合并：双引擎、C 链接前向与检索质量

同一版本里并入的另外一批改动：**双数据库引擎（MySQL / PostgreSQL）与 `db` 节点**、
**Transformer 前向改为 C 链接**、**合规默认值收紧（robots 强制 / 代理与 UA 默认关闭）**、
**检索质量修复（位置权重、配置热更新）**。

#### 双引擎与 db 节点

- 新增 `database.engine: mysql | pgsql`。表结构只在 `internal/store/schema.go` 定义一次（逻辑列、主键、索引），再按引擎渲染 DDL，不再维护两份建表脚本。
- 新增 `internal/store/dialect.go`：驱动级 SQL 重写层，MySQL 完全透传，PostgreSQL 自动改写
  `?`→`$n`、`INSERT IGNORE`→`ON CONFLICT DO NOTHING`、`ON DUPLICATE KEY UPDATE`→`ON CONFLICT (cols) DO UPDATE SET ... EXCLUDED.x`、
  `LAST_INSERT_ID(id)`（连逗号一起剔除）、`DATE_SUB/DATE_ADD/UNIX_TIMESTAMP`、`LIMIT o,c`→`LIMIT ? OFFSET ?`。
  业务 SQL 不用写两套。
- 新增节点角色 **`db`**：专门承载数据库，可以跑 MySQL 也可以跑 PostgreSQL。
  **表由主节点生成、在 db 节点自己执行**——主节点按引擎渲染 DDL，通过 `POST /internal/ddl` 下发，节点连自己的库建表，主节点不代跑。
  取不到主节点时回退本地 schema，节点不会起不来。
- 新增 `db_registry` 表与 `/api/v1/admin/databases`：把某个库归属给某个节点。
  **归属节点就是跑算法的节点**（`availableNodes` 先按 `DatabaseOwner` 收窄候选），`algo: false` 表示只存不分算。
- `index` 层适配 PG 无自增返回：插入后 `LastInsertId` 为 0 时按 `url_hash` 回查；`is_hot` 由 bool 改 int 绑定（PG int2 不收 bool）。

#### Transformer 前向改为 C 链接

- `internal/embedding/tfm_cgo.go` 通过 cgo 调 `algo/qztfm.cpp`，线性层、LayerNorm、Attention、FFN 全部在 C++ 侧，
  Go 只做 goroutine 级并行编排。算子随 `libqzalgo.a` 静态链接进二进制，运行时无 C++ 动态库依赖，也没有 Python / ONNX Runtime。
- 权重仍是 fp32 反量化后喂给 C，量化（int8 / int4）行为不变；精度测试保持 awa 余弦 ≥0.9999、BGE / M3E 逐位一致。
- 构建机必须有 g++（C++17）；交叉编译须带 `CGO_ENABLED=1`。README 依赖段与「向量模型」段口径同步更新。

#### 合规默认值收紧

把「规避」从开箱能力改成使用者的主动决策：

- **robots.txt 强制遵循**，删掉 `respect_robots` 开关。抓不到（404 / 超时）视为放行；站点点名 `QueryzaBot` 的段落与 `*` 同权生效。
- **Crawl-delay 取大**：`effectiveGap = max(per_domain_interval_ms, 站点声明)`，全局 400ms 不再盖掉站点写明的 5s。
- **代理池默认关闭**（新增 `crawler.proxy_enabled`，默认 false）：配了 `proxies` / `proxy_groups` 也不生效，必须显式开启。
- **UA 覆盖默认关闭**（新增 `crawler.ua_override`，默认 false）：默认固定 `QueryzaBot/0.2 (+仓库地址)`；`DefaultHeaders` 里的浏览器 UA 已移除。
- **新增 `crawler.snippet_only`（默认 false）与 `snippet_only_len`（默认 480）**：开启后只入库标题 + 正文前缀，
  检索照常用词项统计，但库里没有全文。省硬盘，也直接降低「向公众传播作品」的争议。
- 新增 `DISCLAIMER.md`（免责声明）与使用政策文件（当时名为 `TERMS.md`，0.1.5 起改为 `USAGE-POLICY.md`
  并降级为「作者对预期用途的声明，不是许可条件」），README 顶部加必读引用与「合规与使用边界」表。

#### 检索质量

- **位置权重修复**：原来 `posB = 1 - first/len(content)` 在长文上恒约 0.99，且加性写法被常数淹没，位置权重形同虚设。
  改为分段衰减 `posScore`（≤200 字 1.0，逐段降到 >5000 字 0.2）并**乘性放大相关性分**。A/B 排序重合度从 20/20 降到 4/20，导航文案污染从 2.33% 降到 0.47%。
- **配置热更新修复**：`Searcher.cfg` 由值拷贝改为 `atomic.Pointer[SearchConfig]`，并加 `cfgVer` 参与缓存键，
  改权重后后台立即生效且旧缓存不再命中。
- **运行时配置不再被清零**：`aConfig` 改为透传原始 JSON，配合 `mergeJSONFields` 按字段级合并，
  修掉「只提交部分字段导致 bm25_k1 / b / snippet_len 被写成 0」。
- 抓取侧：列表页识别与短页过滤加强；摘要统一从正文首句起，不再因为关键词首现在 160 字后而跳进「相关推荐」。

#### 其它

- `Makefile` / `scripts/dist.sh` 版本号随发布更新。
- 新增 `configs/config.pgsql.yaml` 示例配置。
- 新增测试：`internal/crawler/zz_compliance_test.go`（robots / Crawl-delay / UA / snippet_only）、
  `internal/store/zz_dialect_test.go`（方言重写 + DDL 悬空逗号）、`internal/store/pg_integration_test.go`（`-tags pgintegration` 真连 PG 跑 upsert / 倒排 / 队列租约）、
  `internal/config/zz_verify_test.go`、`internal/search/zz_verify_test.go`。
- 实测：PostgreSQL 实例抓取入库 330 篇 / 201,676 条倒排 / 74,014 个词项；db 节点按 42 条 DDL 建出 16 张表。
- 已知限制：PG 的 `information_schema` 增量迁移与列补齐仍只对 MySQL 生效；默认可识别 UA 会被部分站点 403（这是不伪装的固有代价）——站点返回 403 就是明确拒绝，记录并跳过，不换 UA 硬闯。

## [0.1.4] - 2026-12-01

本轮三项：**发现域名池（不再每次从种子重跑）**、**列表按节点分组（无「全部」）**、**单节点文档上限与整节点卸载**。

### 发现域名池

- 新增 `discovered_domains` 表：抓取过程中从页面链接发现的新域名自动登记（域名、来源站点、首次发现节点、文档数、状态、首见/末见时间）。
- `LoadSeeds` 改为只对本次新插入的种子入队，已存在的种子不再重复排队——修掉「每次启动/补种都把整个种子表重爬一遍」。
- 服务启动时从发现域名池补种（`LoadDiscovered`）：优先扫这些域名的 sitemap 找内容页，兜底入队站点根地址。重启后从池继续，不再回到 `seeds.json` 原始种子慢慢扩散。

### 列表按节点分组

- 文档库、种子 / 发现域名池、分片策略 / 域名分配、抓取日志统一改为**顶部节点 Tab**，以节点为唯一划分，没有「全部」分组。
- 内容型列表（文档、抓取日志）由主节点**实时向对应节点拉取**（新增 `/internal/logs` 节点接口），主节点不保存各节点的文档与日志副本——主节点只是调度中心，不是数据备份中心。
- 调度型元数据（种子、发现域名池、分片策略、域名分配）由主节点持有并带节点归属，用于分组展示。

### 单节点上限与整节点卸载

- 新增 `limits.max_docs_per_node`（默认 10000，可按节点覆盖）：节点心跳上报的文档数达到上限即判「满」。
- 分配时满节点只出不进：`pickNode` 跳过满节点，`Rebalance` 不再把分片迁到满节点。
- 维护循环新增 `DrainFullNodes`：把满节点名下的全部主副本按其他在线未满节点的权重均分迁走，原节点降为只读副本；迁完该节点不再接新任务。
- 站点级仍按 `shard_docs_per_node` 上报拆片：域名文档超过节点容量就加分片，新分片优先落到未满节点。

## [0.1.3] - 2026-11-29

本轮九块内容：**中英文界面**、**节点级向量模型**（纯 Go 本地推理 / OpenAI 兼容）、**HNSW 向量索引**（hnswlib C++）、**int8 / int4 / fp32 量化**、**sitemap 自动发现**、**按权限分级的自动化 API（含完整文档）**、**分片超限自动拆分**、**常驻抓取 + 热门查询缓存**、**Transformer 前向 C++ 化**。

### 多语言

- 后台全量中英双语。语言切换在**侧栏左上角**（登录页在右上角），只有中文 / 英文。
- **自动选择**：读 `navigator.languages`，命中 `zh` 用中文，其余一律英文；选择存 `localStorage`，之后不再自动改。
- 运行时翻译引擎（gettext 风格，中文原文即 msgid）：遍历文本节点与 `placeholder` / `title` 等属性，
  `MutationObserver` + `rAF` 合并调度，跳过 `SCRIPT` / `STYLE` / `TEXTAREA` / `CODE` / `PRE` / 向量预览等区域。
- 动态文案（`3/5 节点在线`、`运行 2 天 3 小时`、`第 2/9 页`、`副本数 2`）走正则规则，不只靠词典。
- `README.md` 改为英文（默认），新增 `README.zh-CN.md`；新增 `docs/vector-models.md` 与中文版；
  截图统一用英文界面重新采集。

### 向量模型

- 新增 `internal/embedding`：
  - **纯 Go 推理**，不依赖 Python / ONNX Runtime / libtorch。自研 pickle 解释器读 `model.pt` / `pytorch_model.bin`，
    自研 safetensors 解析；两套分词器（byte-level BPE、WordPiece + `BertNormalizer`），支持 `added_tokens` 与 `TemplateProcessing`。
  - **模型目录**五个、顺序不变：`awaembedding-v1-flash`（256 维，主推）→ `bge-small-zh-v1.5`（512 维，CLS）→
    `bge-base-zh-v1.5`（768 维，CLS）→ `m3e-small`（512 维，mean）→ `m3e-base`（768 维，mean）。
    每个模型带开源地址、体积、维度、池化方式与中英文简介。
  - **动态下载**：先探测 Hugging Face 官方，不通则自动切 `hf-mirror.com`，结果缓存 10 分钟；下载失败换源重试，
    文件 `.part` 后原子改名；权重、tokenizer、config、pooling 配置一并下载。
  - **OpenAI 兼容 Provider**：批量 `input`、按 `index` 回填，兼容 OpenAI / 硅基流动 / DashScope / vLLM / Ollama。
  - **热切换**：代际号 + 原子替换，模型下载或加载期间旧 Provider 继续服务。
- 精度与参考实现逐位对齐：awa 余弦 ≥0.9999（F16 权重差异），BGE / M3E 余弦 1.0000000、最大误差 0。
- 索引侧：`embedQ` 队列 + 60ms 攒批 + 批量事务写回；`embedding IS NULL` 自动补齐（每 20s 一轮，可开关）；
  后台可查看覆盖率与补齐进度。
- BGE 系列查询指令只在 `EmbedQuery` 时添加，文档侧不加。

### 节点级配置

- 向量配置支持**共用**与**节点独立**：
  - 节点不写 `embedding` 段即**继承全局**（共用），面向各节点都能访问的 OpenAI 兼容服务；
  - 写了就逐字段覆盖。**只有节点独立配置才能切成本地部署**——模型与 CPU 都是单机资源。
- 解析集中在 `config.EmbeddingFrom(base, override)`，两条路径产出同一结构体。
- 子节点通过**心跳响应**拿到 `override` 与 `embedding_global`，不需要读主节点库；
  主节点再以配置指纹轮询兜底。
- 后台「向量模型」页改为**节点视角**：整体可用率、就绪/在线节点数、已向量化文档、覆盖率，
  下面一张表逐节点显示部署方式、模型、量化、维度、线程、状态，点「配置」直接改该节点。
  不再展示单模型的大卡片——多节点跑不同模型时那张卡片没有意义。
- 节点配置弹窗加 `继承全局 / 本节点独立` 分段控件；系统配置页的向量段改为可编辑（空 `api_key` 不覆盖原值）。

### Sitemap 自动发现

- 新增 `internal/crawler/sitemap.go`：先读 `robots.txt` 的 `Sitemap:` 声明，没有则回落 `/sitemap.xml`。
- 支持 `<sitemapindex>` 递归（`sitemap_max_files` 限制）、`.xml.gz` 自动解压、相对地址补全。
- 只收同站点、像正文页的 URL（过滤图片/样式/脚本/压缩包等扩展名），每域名条数上限 `sitemap_max_urls`（默认 3000）。
- 入队优先级高于普通扩散链接、低于种子，仍走 `prepareTasks` 的分片归属判断，多节点下不会抢别人的分片。
- 启动抓取后自动扫一遍本节点负责的域名；后台「任务控制」新增面板与「扫描 sitemap」按钮，展示域名 / 文件 / 发现 / 入队 / 跳过 / 失败 / 耗时。
- 新增配置：`crawler.sitemap`、`crawler.sitemap_max_urls`、`crawler.sitemap_max_files`、`crawler.sitemap_max_domains`，后台系统配置里可开关。

### 常驻抓取

- 抓取不再「跑完一轮就停」：服务启动即常驻抓取（`auto_start` 默认开），队列耗尽后自动
  补种、按需重扫 sitemap（默认 10 分钟一次）、开下一轮，持续发现新内容，不需要手动点「启动抓取」。
- `max_pages_per_run` 从「总上限」改为「**每轮上限**」：达到后冷却 30 秒自动开新一轮，
  单轮之间留出间隔避免对同一批站点连续施压。
- 续轮时把卡在 `fetching` 超过 5 分钟的任务复位回队列（进程中断遗留），并打印轮次日志。
- 抓取统计新增 `round`（当前轮次）、`round_done`（本轮已抓）、`round_max`（每轮上限）。

### 热门查询缓存（Redis）

- Redis 重新定位为「**临时数据 + 热门查询**」，不是数据库的替代，全量数据永远只在 MySQL：
  - 同一查询当天被搜到第 **3 次**起，结果**被动**写入保活缓存（冷门查询不占空间）；
  - 命中即续保活（刷新访问时间），读取顺序：保活缓存 → 60 秒短缓存 → 真实检索；
  - 容量按「最久没人查」淘汰，不会把缓存撑爆；另有 7 天兜底 TTL 防残留。
- 新配置 `limits.max_hot_cache`（默认 500 条，0 关闭），支持**节点独立配置**逐节点覆盖、热生效；
  节点配置弹窗与系统配置页均可设置，概览页「热门查询」卡片显示当前缓存条数。

### Transformer 前向 C++ 化

- 向量模型的前向内核下沉到 `algo/qztfm.cpp`（随 `libqzalgo.a` 静态链接）：线性层（8 路展开
  点积 + 自动向量化）、LayerNorm、双向 self-attention（QK^T + softmax + 加权 V）、GELU、
  whitening 矩阵乘、int8/int4 反量化全部改走 C++；线程并行仍由 Go 侧编排，C 端无全局状态。
- 精度不变：对参考实现的余弦仍是 awa ≥0.99999、BGE/M3E 1.0000000，int8 ≥0.9998。
- 速度明显提升（32 核 8 线程，单条文本 fp32）：awa 24.9 → **10.5 ms**、bge-small 42.4 → 19.6 ms、
  m3e-small 42.9 → 18.9 ms；int8 编码 awa 30.6 → 13.2 ms。

### 模型改名

- `imgjx/awaembdding-v1-flash` 更名为 **`imgjx/awaembedding-v1-flash`**（修正拼写），代码、
  文档、默认配置、后台界面同步更新；旧名保留为别名，老配置和老模型目录仍可识别。

### 向量索引（HNSW）

- 检索不再「全表拉向量 + 暴力余弦」：新增内存 HNSW 图（`internal/index/vecindex.go`），底层用 **hnswlib**（header-only，Apache-2.0）经 `algo/qzhnsw.cpp` 封装的 C ABI 调用，随 `libqzalgo.a` 静态链接进二进制，分发时不需要额外 `.so`。
- 实测：3467 条 256 维，建图 0.6 s；500 候选召回 **0.57 ms**。原路径每次要从 MySQL 拉数 MB 向量再做全量点积，量级是几十毫秒。
- 召回率 99.3%（6000 条 128 维随机向量，top-10 对比暴力解），自命中 100%。
- 增量写入：文档向量化后同步进图；同一 URL 重复抓取原地替换向量（不动邻居图），图节点不膨胀；删除走 `markDelete`，检索自动跳过。
- 维度隔离：模型切换导致维度变化时自动重建；建图期间或维度不匹配时自动回退 SQL 扫描，检索不中断。
- 节点归属过滤：结果按本节点负责的域名过滤，候选不足自动放大 `ef` 重试（最多 4 轮）。
- 上限：默认 10 万条（`limits.max_vectors`），另受 768 MB 预算约束；超限只索引最新文档，后台标记截断。
- 后台向量页新增「向量索引」面板：状态、向量数 / 上限、维度、平均查询耗时、查询次数、构建耗时。

### 量化（int8 / int4 / fp32）

- 量化改为**部署时选择**：写在节点独立配置里（`quantize`），系统共用配置只承载 OpenAI 兼容接口，不再出现量化项。
- 三档，默认 `int8`：
  - `int8`：64 个元素一块，权重约 fp32 的 1/4，cos ≥0.9998；
  - `int4`：32 个元素一块，两个值打包进一个字节，权重约 fp32 的 1/5，cos 0.96–0.99；
  - `off`：fp32，不量化。
- `int8` 仍是「模型自带量化权重优先，否则本机量化」；`int4` 一律本机转换。
- 节点配置弹窗：选模型的同时选量化档位，切换档位会提示重新补齐向量。
- 精度实测（相对 fp32）：int8 — awa 0.99991 / bge-small 0.99981 / bge-base 0.99987 / m3e 0.99993；int4 — awa 0.978 / bge-small 0.967 / m3e 0.989。

### 自动化 API（按权限）

- `api_keys` 新增 `scopes`，默认 `search`；支持 `doc:weight`、`domain:weight`、`crawl:submit`、`admin`。
- 新增 `/api/v1/manage/*`，用 API Key 鉴权并按 scope 授权：
  - `POST /manage/weight/doc` 调单页 `site_weight`（按 `id` 或 `url`）；
  - `POST /manage/weight/domain` 调整站权重；
  - `POST /manage/crawl` 手动提交抓取（最多 500 条，优先级 80）；
  - `GET /manage/whoami` 查看自己的权限与配额。
- 权重改完立即生效，内存索引同步更新（`MemIndex.SetSiteWeight`）。
- 后台密钥页支持勾选权限，列表展示每个密钥的权限徽标。
- 密钥页重做为**完整 API 文档**：认证方式、接口总表（方法 / 路径 / 所需权限 / 用途）、六个接口的参数表与 curl 示例、返回码与配额说明，中英文各一份。

### 分片超限上报

- 节点每 6 次心跳（约 1 分钟）统计本库各域名文档量，超过自身容量一半即上报主节点。
- 主节点按上报节点给出的容量计算 `ceil(文档数 / 容量)`（上限 16），超出当前分片数才调整。
- 容量支持节点级覆盖：`nodes.<id>.shard_docs`；未配置则用 `cluster.shard_docs_per_node`。
- 已入库文档不迁移；新 URL 在入队时按 `hash(url) % 分片数` 路由，`SyncOwned` 后生效。

### 其他

- 侧栏导航加 `min-height:0` 与细滚动条，菜单变多时不再顶出可视区。

### 调整

- 版本号定为 **0.1.3**（原计划的 0.2.0 未发布，直接并入此版）。
- 去掉模型卡片上的「轻量推荐」红色标识。
- 移除后台「向量测试」面板与 `/admin/embedding/test` 接口，向量页只保留状态、模型下载与补齐。
- 节点配置弹窗默认部署方式改为「继承全局（OpenAI 兼容）」；量化默认 `int8`，另提供 `int4` 与 `fp32`。
- 系统配置页向量区块标题改为「共用 · 仅 OpenAI 兼容」，保存时后端强制 `provider=openai` 并清空 `quantize`。

### 修复

- `SearchConfig` / `LimitsConfig` 补 `json` tag，修后台数字输入框显示为空。
- 修 `Manager.loadLocal` 持锁调用 `RLock` 导致的全站挂死。
- 修 BERT 前向把 awa 的 Pre-LN 结构照搬过去导致的向量偏差（cos 0.67 → 1.0000000）。
- 修模型卡片上「已下载」徽标与模型名挤在一行重叠。
- 修 `/manage/whoami` 的 `scopes` 字段误返回布尔值，改为权限数组，另给 `is_admin`。
- 修向量模型切换时加载期仍显示上一个模型维度的问题。

## [0.1.2] - 2026-11-27

本轮把「能跑」推到「能用」：检索分页、文档库按节点分组、域名按权重均衡分配、大域名跨节点分片。

### 检索

- **分页**：`/api/v1/search` 支持 `page` / `size` / `offset`，响应新增 `page` / `size` / `pages`。
  `total` 为倒排真实召回量（不再等于本页条数）。
- **联想**：新增 `/api/v1/suggest?q=`，优先返回历史真实查询，再用词项前缀兜底。
- **高亮**：后台搜索测试对标题与摘要做关键词高亮（先转义再包 `mark`，不会执行抓取内容里的 HTML）。
- 概览新增「今日平均检索耗时 / 最大耗时 / 零结果查询数」。

### 文档库

- **按节点分组**：顶部下拉选择要看的节点，默认只查当前节点。
  有 1 万个节点时也只发 1 次请求，不会把浏览器拖死。
- **服务端分页**：页码、每页 20/50/100 条、首末页跳转，全部在 SQL 里 `LIMIT/OFFSET`。
- 顶部给出该节点统计：文档总量、域名数、今日新增、平均长度。
- 节点侧新增 `POST /internal/docs`（HMAC 签名），主节点按需转发，取回的是分页结果而不是全量。

### 集群分配

- **按权重均衡**：域名分配从「已分配域名最少优先」改为「负载 / 权重 最小优先」。
  权重即该节点能承载多少内容，权重 2 的节点会分到大约两倍的分片数。
- **再均衡**：每 6 个心跳按权重目标算一次，把超载节点上的分片搬到低载节点，差异不足半个分片就停止，避免来回搬。
- 后台节点卡片直接显示承载分片数；「域名分配」页可一键「按权重均衡」。

### 大域名分片

- 新增 `domain_shards` 策略表与 `domain_replicas.shard`、`documents.shard` 列（启动自动迁移）。
- 一个域名可拆成 1/2/4/8 个分片，每个分片独立选主副本节点，URL 按 `url_hash` 取模落位。
- 抓取队列带 `shard`，各节点只领自己分片的任务——不再出现「领到再释放」的空转。
- 按文档量自动拆片：`cluster.shard_docs_per_node`（默认 2 万），每 5 分钟检查一次。
- 检索仍按节点 fan-out，结果按 URL 去重合并，分片对调用方完全透明。
- 分配明细带分片号，支持手动改派某个分片的主副本。

### 多节点一致性（本轮修的关键问题）

- **子节点同步归属表**：节点库原先没有 `domain_replicas`，`AssignRoute` 会把所有域名都判给自己，
  结果两个节点重复抓同一批站点。现在节点每 10 秒从主节点拉一次自己的 `(域名, 分片)` 归属并写入本地库，
  两侧归属完全一致、零重叠。
- **主节点密钥下发**：enroll 时一并下发主节点 ID 与密钥，子节点才能校验主节点签名的内部请求
  （此前 `/internal/docs`、`/internal/search` 在子节点上一直 401，只是被副本代查静默兜住了）。
- **节点权重以管理端为准**：心跳不再用节点自报值覆盖后台设置的权重，否则一改就被打回去。
- **文档数统计修正**：改为直接统计本库文档数，之前按分配表 JOIN，分配一变动数字就跳。

## [0.1.1] - 2026-11-26

### 性能（本轮重点）

以 2900 篇文档 / 180 万条倒排为基准，逐项压测后重写热点路径：

| 环节 | 优化前 | 优化后 | 做法 |
|---|---|---|---|
| 检索 P50 | 123 ms | **2–3 ms** | 内存倒排索引，正文只对少量候选回表 |
| 单篇索引 | 32.8 ms | **1.7 ms** | 攒批提交 + 多值 INSERT + 倒排表聚簇主键 |
| 中文分词 | 26 MB/s | **64 MB/s** | 分词结果改紧凑二进制协议，去掉 JSON 往返 |
| 页面解析 | 5.6 ms | 4.7 ms | 命中域名规则时跳过整页小写化与指纹扫描 |
| 抓取吞吐 | 4–5 页/秒 | **37 页/秒** | 按域名分桶轮转 + 环形游标领取 + 同域时隙调度 |

- **内存倒排索引**：启动后台加载 `terms/postings/文档元数据`（2900 篇约 8 秒），就绪后检索不再走 MySQL 的
  `postings JOIN documents`；写入成功后增量更新，检索立即可见。文档数超过 `limits.max_mem_docs`（默认 20 万）
  自动放弃并回落 SQL，不会撑爆小内存机器。
- **索引攒批**：40ms 窗口 / 64 篇一个事务，把每篇一次的 redo fsync 摊薄；并发写入 370 篇/秒（原 30 篇/秒）。
- **倒排表主键改造**：`postings` 去掉自增 `id`，改为 `PRIMARY KEY(term,doc_id)` 聚簇，写入变顺序追加，
  少维护一棵二级索引，表体积与写入耗时同时下降（启动时自动迁移，180 万行约 12 秒）。
- **分词零 JSON**：C++ 侧新增 `qz_tokenize_flat`，词项以 `\0` 分隔返回连续缓冲；停用词表改 `string_view`，
  中文 bigram 不再为每个字构造 `std::string`。BM25 / RRF 改为纯 Go，省掉每行一次的 cgo 调用。
- **抓取调度重写**：队列里同一站点的链接往往成百上千连在一起，原先按优先级顺序领取，会把并发退化成 1–2 个域名。
  现在按 `(status, domain)` 索引环形领取 + 按域名分桶轮转派发，同域时隙在派发侧预约，worker 不再空转。
  实际吞吐 ≈ 活跃域名数 × (1000 / 同域间隔)。
- **修复任务永久 pending**：新入队的域名先落副本分配再进白名单，避免「未分配 → 不在白名单 → 永远不抓」。
- **修复旧节点残留 `is_self`**：历史记录里的旧节点会绕过心跳检查被当成永远在线，导致域名分给已下线节点。
- 抓取日志、队列状态更新改为异步批量写；站点权重、内容去重改内存缓存；同域限速、并发数支持运行时热更。

### 节点独立配置（后台可视化）

- 「集群 / 节点」每张节点卡片新增 **独立配置**：抓取并发线程数、同域请求间隔、单次抓取上限、
  最大 DB / Redis 文档数、权重、抓取模式、代理 IP 组、自定义请求头。
- 配置落库 `system_config.node_override`，并发 / 间隔 / 单次上限 / 权重保存即生效（原子变量，无需重启）；
  模式 / 代理组 / 请求头在该节点下一轮轮询（≤20 秒）后生效。
- 节点卡片直接显示当前生效的并发线程数。

### 内容清洗规则库

- 新增规则引擎：按 **域名后缀 → 页面指纹（CMS） → 通用规则** 三级匹配，选择器支持 `#id`、`.class`、`tag`、`[attr=val]` 组合。
- 内置 **121 条**规则：博客园、CSDN、掘金、知乎、豆瓣、贴吧、微博、InfoQ、少数派、36氪、澎湃、果壳、B 站专栏、
  百度百科、起点、晋江、NGA，以及 WordPress / Discuz / phpwind / Xiuno / Flarum / Discourse / NodeBB /
  Typecho / Z-Blog / EMLOG / Halo / Hexo / MediaWiki / Drupal / Joomla / 织梦 / PHPCMS / 帝国 等引擎指纹，
  另有 Medium、DEV、Stack Overflow、GitHub、Wikipedia、MDN、BBC 等海外站点。
- 原解析器里的 `boilerplateHints` / `contentHints` 等硬编码启发式收编为「通用规则」，完成数据化。
- 两次线性遍历预处理（统计子树文字量 + 标记待剔除块），渲染阶段只查表；`body/html` 不再被页面级 class 误杀。
- 规则命中但正文过短时自动回落通用抽取，避免「越洗越空」。
- 抓取日志新增 `rule_id` 列，后台「清洗规则」页可查看全部规则与正文选择器。

### 集群：多副本 + 鉴权 + 故障切换

- **域名多副本**：`domain_replicas` 表支持同一域名分配给多个节点（`replica_factor`），主副本负责抓取入库，副本仅做故障接管。
- **检索只走主副本**：每个节点的本地检索按自己负责的域名过滤，主节点只向主副本 fan-out，同一文档不会再被多个节点重复返回。
- **副本代查**：主副本不可达时，主节点改向持有该域名副本的节点发起检索（请求里携带域名集合），对调用方无感。
- **自动提主**：心跳超时后自动把在线副本提升为主副本；新节点上线后自动再均衡，把主副本从最忙的节点挪给最闲的。
- **通信密钥**：`/internal/*` 全部改为 HMAC-SHA256 签名 + 时间戳窗口校验，一节点一把密钥，禁用的节点直接 403。
- **加入令牌**：后台「添加节点」生成 24 小时有效的一次性 token，节点首次启动换取密钥并写入 `data/node_identity.json`。
- **主地址表**：`master_addrs` 支持多个主节点入口（CDN / 备用 CDN / 直连），按顺序故障切换，每分钟回到表首重试。
- **抓取分片**：前端队列按节点负责的域名过滤，非主副本不会重复抓取同一份数据。

### 其他

- 后台节点页改为可视化增删改：添加节点、重置密钥、改权重、删除，并展示副本数、签名校验状态、分片文档数与来源 IP。
- 节点不再显示统一的「本地节点」名称，未命名时回落到节点 ID。
- `go test ./internal/crawler/` 增加规则引擎单元测试（域名匹配、指纹匹配、选择器解析、通用/站点规则抽取）。

## [0.1.0] - 2026-11-25

首个可运行版本，聚焦文本检索。

### 核心

- **单端口服务**：管理后台、公开 API、集群内部接口共用同一端口；admin 路径支持启动时随机生成、也可固定配置。
- **集群调度**：主节点唯一，负责节点注册（10s 心跳）、域名分配、检索 fan-out 与结果合并；子节点负责抓取、索引与本地检索。
- **域名分片**：`domain_assignments` 表按「域名数最少」把新域名分配给节点，支持配置为多节点共享同一域名。
- **冷热分离**：正排/倒排/元数据落 MySQL；文档快照、查询结果缓存、热词榜、QPS 与日配额落 Redis。
- **部署形态**：standalone / master / node 三种角色；主节点可兼任普通节点，单节点即可抓自己的站点。

### 抓取

- Frontier 优先级队列 + Bloom 去重，支持 `full`（链接扩散 + 域名自发现）与 `targeted`（仅种子）两种模式。
- 全局默认请求头 + 节点级覆盖，支持多代理组轮询（`system_config.proxy_groups`）。
- robots.txt 遵循、超时/重试/退避、域级并发限速、单次抓取页数与深度上限。
- 内置种子索引表（32 个国内常见站点），支持后台增删。

### 检索

- C++ 算法层（`algo/`）提供中文 bigram 分词、BM25、余弦相似度、RRF，Go 通过 cgo 调用，静态链接进二进制。
- 打分：BM25 + 向量余弦 + 站点权重 + 动态权重 + 信任分 + 时效 − 作弊惩罚，权重可后台热改。
- 向量检索：OpenAI 兼容 `embeddings` 接口可配，文档入库异步生成向量，查询时混合召回。
- 支持结果摘要、分词展示、来源标注（关键词/向量/混合）。

### 开放接口

- API Key 鉴权（`X-API-Key`），支持 QPS 限制、日配额、单次结果数上限，计数走 Redis。
- 管理 API：概览统计、文档库、种子管理、抓取控制与日志、节点列表、域名分配、配置热更新、密钥管理。
- 管理后台：Vue 3 单页，侧边栏多级导航，深色侧栏 + 卡片式布局，内嵌进二进制无需单独部署。

### 发布

- 提供 linux/amd64 预编译包（单文件二进制，无外部 .so 依赖），附带配置文件、种子表、启动脚本与 systemd unit。
