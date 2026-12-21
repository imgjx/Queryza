# Queryza

分布式全文搜索引擎，对外以 HTTP API 提供服务。主程序与编排 Go，排序算法与 **Transformer 推理内核** C++（cgo 静态链接 `libqzalgo.a`），存储 **MySQL 或 PostgreSQL**，内置数据格式与默认缓存为 **QZPACK / QZCACHE**（memory / Redis 可选），管理后台 Vue 3。

当前版本 **v0.1.7**，聚焦**文本搜索**（关键词 + 可选向量混合），单端口对外，支持单机与集群部署（节点类型：`master` / `node` / `db`）。管理后台提供**中英文**界面，按浏览器语言自动选择。

> ⚠️ **先把话说清楚**：本项目按 [MIT 许可](LICENSE)发布，使用、修改、分发都**不需要先同意什么**，也不需要读完任何文档。[使用政策](USAGE-POLICY.md) 是作者对预期用途的声明，**不是许可条件**；[免责声明](DISCLAIMER.md) 展开许可证里的免责条款。本项目**不提供任何抓取数据、不运营任何公开实例**，抓什么、抓多少、抓到的内容怎么用，责任全部在使用者。

[English](README.md) | 简体中文

---

## 合规与使用边界

这套默认值是**故意收紧**的：把「规避」从开箱能力改成使用者的主动决策。

| 行为 | 默认 | 说明 |
|---|---|---|
| 遵循 robots.txt | **强制** | 没有关闭开关。抓不到（404/超时）视为放行；站点点名 `QueryzaBot` 的段落同样生效 |
| 抓取间隔 | 取较大值 | `max(per_domain_interval_ms, 站点 Crawl-delay)`，全局 400ms 不会盖掉站点声明的 5s |
| 代理池 | **关闭** | 配了 `proxies` / `proxy_groups` 也不生效，必须显式 `proxy_enabled: true` |
| UA 覆盖 | **关闭** | 默认固定 `QueryzaBot/0.1.7 (+仓库地址)`；要伪装必须显式 `ua_override: true` 并给出 UA 池 |
| 正文入库 | **存摘要** | `store_mode: auto`：站点用 meta 声明了摘要就原样存站点给的，没有才存正文前缀（480 字）；要存全文必须显式 `full_text_ack: true` |
| 瞬时并发 | **64** | `max_inflight` 是硬天花板，实际生效 `min(concurrency, max_inflight)`；后台把并发调到 500 也不会突破 |

存摘要（`auto` / `snippet`）是最省硬盘、也最直接降低「向公众传播作品」争议的一招：倒排仍按整页分词建立，召回不受影响，但库里没有全文，读者只能看到摘要并回源站点。代价是部分长文检索精度下降。

**作者不支持的用法**（完整说明见 [USAGE-POLICY.md](USAGE-POLICY.md)）：侵权转载（镜像站、内容农场、绕过付费墙、抹除权利管理信息）、修改 robots 强制逻辑、用代理/UA 绕过站点的访问控制决策、批量收集个人信息。这些都**不在本项目的设计意图内**，作者不为它们提供支持——但它们**不会**导致你的 MIT 许可失效（许可一旦授予就收不回来），只是其中不少行为本身可能违法或违约，后果由运营该实例的人承担。

**移除渠道**：若你是权利人，请联系**部署该实例的运营者**——本项目作者无法访问、也无权删除他人实例中的数据。针对本项目代码或文档本身的主张，可通过仓库 Issue 提出。

---

## 界面预览

| 系统概览 | 文档库 |
|---|---|
| ![](docs/screenshots/02-overview.jpg) | ![](docs/screenshots/03-docs.jpg) |

| 节点管理 | 向量模型 |
|---|---|
| ![](docs/screenshots/06-nodes.jpg) | ![](docs/screenshots/12-embedding.jpg) |

| 域名分配（主副本 / 副本） | 搜索测试 |
|---|---|
| ![](docs/screenshots/11-assign.jpg) | ![](docs/screenshots/09-search.jpg) |

| 节点独立配置（模型 + 量化） | API 文档（权限与示例） |
|---|---|
| ![](docs/screenshots/13-node-config.jpg) | ![](docs/screenshots/14-api-docs.jpg) |

---

## 架构

```
                    ┌──────────────────────────────┐
   HTTP 单端口 ───▶ │  主节点 / standalone          │
   /api/v1/search   │  · API 网关 + 鉴权 + 配额      │
   {admin_path}     │  · 节点注册 / 心跳 / 密钥校验   │
                    │  · 域名多副本分配 + 再均衡      │
                    │  · fan-out 检索 + 归一化合并    │
                    └───────────┬──────────────────┘
                                │ /internal/search（HMAC 签名）
                 ┌──────────────┼──────────────┐
                 ▼              ▼              ▼
             ┌────────┐    ┌────────┐    ┌────────┐
             │ 节点 A │    │ 节点 B │    │ 节点 C │
             │ 抓取   │    │ 抓取   │    │ 抓取   │
             │ 索引   │    │ 索引   │    │ 索引   │
             │ 本地检索│   │ 本地检索│   │ 本地检索│
             └───┬────┘    └───┬────┘    └───┬────┘
                 └─────────────┼─────────────┘
                        MySQL（正排/倒排/元数据/副本归属）
                        缓存：QZCACHE（默认）/ memory / Redis（可选）

域名 → 节点 是多对多：一个域名可在 N 个节点各存一份（replica_factor），
但检索只向「主副本」要结果，副本平时不参与召回，仅用于故障接管。
```

- **单端口**：管理后台、公开 API、内部接口共用 `server.addr` 一个端口；admin 路径启动时随机生成（可配置）。
- **域名多副本**：每个域名分配 `replica_factor` 个节点（默认 1），其中一个为**主副本**，负责抓取与入库；检索只向主副本要结果，避免同一文档被多节点重复召回。
- **故障接管**：主副本离线时，主节点先到持有该域名副本的节点代查（对调用方无感），心跳超时后自动把副本提为主副本。
- **再均衡**：新节点加入后，把主副本从最忙的节点挪一部分给最闲的节点，同时补齐副本数。
- **冷热分离**：冷数据落数据库；缓存只放临时数据——热搜词、短 TTL 查询结果与**热门查询缓存**（一天内被搜到 ≥3 次的查询结果被动转入保活缓存，超过 `limits.max_hot_cache` 按「最久没人查」淘汰，支持节点独立配置）。缓存永远不做数据库的替代，全量数据只在数据库里。默认使用 QZCACHE（自研 cgo 嵌入式缓存：分片锁、条目 TTL、前缀 LRU），单机不需要额外运维 Redis；可选 `memory` 简单 map，多节点共享热缓存时才切 `cache.engine: redis`。
- **自研数据层（默认 QZPACK & QZCACHE）**：QZPACK 是超大文件只读 KV 数据格式（前缀压缩块、块索引、Bloom 过滤器、CRC32C 校验、mmap 读取，写入走临时文件原子替换）；QZCACHE 是默认缓存引擎（cgo，分片哈希 + 每分片 LRU + 条目 TTL + 前缀淘汰 + 热词 zset）。两者均为 C++17 并静态链接进主程序。
- **常驻抓取**：服务启动即抓、永不自停（`crawler.auto_start` 默认开）。队列耗尽后自动补种、重扫 sitemap（每 10 分钟）并开下一轮；`max_pages_per_run` 是「每轮上限」，轮间冷却 30 秒。
- **节点鉴权**：节点与主节点之间的 `/internal/*` 接口全部走 HMAC-SHA256 签名，密钥一节点一把，未注册或已禁用的节点直接 403。
- **中心调度单点**：主节点负责节点注册、心跳、域名分配与检索 fan-out；主节点不可用时集群无法调度（设计如此，后续可加主备）。

## 检索链路

```
query → 规范化 → C++ 分词 → 并行召回（倒排 BM25 / 向量 ANN）
      → 归一化融合 → 业务权重（站点/动态/信任/时效/作弊惩罚）→ TopK → 摘要
```

- 分词、BM25、余弦相似度、RRF 由 `algo/`（C++）提供，Go 通过 cgo 调用；算法层编为静态库并链入二进制。
- 单节点（standalone / 仅本机在线）直接返回本地原始分数；多节点时各节点结果 min-max 归一化后按节点权重合并去重。
- 向量检索：文档入库时异步向量化（本地模型或 OpenAI 兼容接口），向量存 MySQL BLOB，同时常驻一份 **内存 HNSW 图**（hnswlib，C++ 经 cgo 调用）。查询走图而不是扫表：3467 条向量取 500 个近邻约 0.6 ms，规模上来仍是亚线性。建图期间（或模型维度刚切换时）自动回退 SQL 扫描，不需要人工干预。

## 向量模型

推理内核走 **cgo → C++** 静态链接：`algo/qztfm.cpp` 提供线性层、LayerNorm、Attention、FFN 等算子，
Go 侧只做编排与并行调度，没有 ONNX / PyTorch 运行时依赖，也没有 Python 进程。同一份二进制在
`linux-amd64` 上开箱即用，交叉编译时记得带上 `CGO_ENABLED=1` 与 g++。

内置五个模型，顺序固定，第一个是默认、也是多数场景的推荐：

| # | 模型 | 维度 | 体积 | 池化 | 语言 | 开源地址 |
|---|---|---|---|---|---|---|
| 1 | `awaembedding-v1-flash` | 256 | 48 MB | mean | 中文 | [huggingface.co/imgjx/awaembedding-v1-flash](https://huggingface.co/imgjx/awaembedding-v1-flash) |
| 2 | `bge-small-zh-v1.5` | 512 | 95 MB | cls | 中 / 英 | [huggingface.co/BAAI/bge-small-zh-v1.5](https://huggingface.co/BAAI/bge-small-zh-v1.5) |
| 3 | `bge-base-zh-v1.5` | 768 | 400 MB | cls | 中 / 英 | [huggingface.co/BAAI/bge-base-zh-v1.5](https://huggingface.co/BAAI/bge-base-zh-v1.5) |
| 4 | `m3e-small` | 512 | 100 MB | mean | 中文 | [huggingface.co/moka-ai/m3e-small](https://huggingface.co/moka-ai/m3e-small) |
| 5 | `m3e-base` | 768 | 400 MB | mean | 中文 | [huggingface.co/moka-ai/m3e-base](https://huggingface.co/moka-ai/m3e-base) |

两种部署形态：

- **本地部署（`provider: local`）**：cgo → C++ 内核 CPU 推理（`internal/embedding/tfm_cgo.go` 调 `algo/qztfm.cpp`），不需要 Python、ONNX Runtime 或 libtorch。二进制自己解析 `model.pt` / `pytorch_model.bin` / `model.safetensors`，直接跑 Transformer 前向。模型**动态下载**：先探测 **Hugging Face 官方**，不可达则自动切 `hf-mirror.com`，下载中途失败也会换源重试，文件按 `.part` 原子改名落盘。模型所需文件（权重、`tokenizer.json`、`config.json`、pooling 配置）一并下载。
- **OpenAI 兼容（`provider: openai`）**：任何 `/v1/embeddings` 服务都能接，OpenAI、硅基流动、DashScope、vLLM、Ollama、Xinference 等。

### 节点级配置

向量配置分**共用**与**独立**两种：

- **共用（继承全局）**：节点不写 `embedding` 段，直接使用全局配置。默认即此模式，面向各节点都能访问的 OpenAI 兼容服务。
- **独立**：该节点写了 `embedding` 段，逐字段覆盖全局配置。**只有节点独立配置才能把该节点切成本地部署**——模型文件和 CPU 都属于单机资源。

```yaml
embedding:                     # 全局（共用）配置
  enabled: true
  provider: openai
  base_url: "https://api.siliconflow.cn/v1"
  model: "BAAI/bge-m3"
  dim: 1024

nodes:
  node-2:
    embedding:                 # 该节点不共用，独立配置
      provider: local
      model: awaembedding-v1-flash
      models_dir: data/models
      endpoint: auto           # auto | official | mirror
      auto_download: true
      threads: 8
```

后台改完的配置通过心跳响应下发给子节点，子节点不需要读主节点数据库。Provider 原子热切换：模型下载或加载期间，旧 Provider 继续对外服务。

### 量化

量化是**节点部署时的选择**（写在节点独立配置的 `quantize` 里），因为权重与内存都跟机器绑定；系统共用配置只承载 OpenAI 兼容接口，不含量化。三档：

| 档位 | 权重内存 | 相对 fp32 余弦 | 适用场景 |
|---|---|---|---|
| `int8`（默认） | 约 1/4 | > 0.9998 | 绝大多数部署 |
| `int4` | 约 1/5 | 约 0.97 | 小内存机器、单机多模型 |
| `off`（fp32） | 4 倍于 int8 | 完全一致 | 精度优先、短文本 |

`int8` 有两条路径：模型仓库自带量化权重（`model.int8.safetensors` 与对应 `.scale` 张量）时直接使用；否则在节点加载时按 64 个元素一块本地量化，不需要额外文件、不需要 Python、也不用重新下载。`int4` 一律本地转换（32 个元素一块，两个值打包进一个字节）。

量化不改变向量维度，但不同档位产出的向量在边际上不可直接比较，切换后建议重新补齐。

模型说明、精度验证与性能数据见 [`docs/vector-models.zh-CN.md`](docs/vector-models.zh-CN.md)。

## 内容清洗规则库

正文抽取不是一套通用启发式，而是**规则库 + 通用兜底**：

1. 先按**域名后缀**匹配（`cnblogs.com`、`zhihu.com` …），最具体的优先；
2. 域名没命中时按**页面指纹**识别 CMS（`wp-content`、`Powered by Discuz`、`typecho` …）；
3. 都没命中才走**通用规则**：语义标签 → 常见正文类名 → 段落密度打分。

每条规则包含：正文选择器、需要剔除的区块选择器、id/class 关键词、标题选择器、最小长度。
规则命中的正文过短时自动回落通用规则，不会把页面洗成空。内置 **121 条**规则，覆盖
国内技术社区、新闻门户、论坛/CMS 引擎与常见海外站点；抓取日志里会记录命中的规则 ID，
后台「清洗规则」页可直接查看。

新增站点只需在 `internal/crawler/ruleset.go` 里加一条：

```go
{ID: "example", Name: "示例站", Priority: 100, Domains: []string{"example.com"},
    Content: []string{".article-body", "article"},
    Strip:   []string{".comment", ".sidebar"},
    Title:   []string{"h1"}, MinLen: 150},
```

## Sitemap 自动发现

种子站点通常只给了首页，而 sitemap 能一次拿到全站文章。抓取开始前会先找站点地图：

1. 读 `robots.txt`，取所有 `Sitemap:` 声明（相对地址会补全）；
2. 没有声明就试 `/sitemap.xml`；
3. 遇到 `<sitemapindex>` 递归取子地图（最多 `sitemap_max_files` 个，支持 `.xml.gz`）；
4. 只收同站点、像正文页的 URL，每域名上限 `sitemap_max_urls`，入队优先级高于普通扩散链接。

`crawler.sitemap: true` 时抓取启动会自动扫一遍；常驻模式下每 10 分钟自动重扫，新发布的文章会持续进库；也可以在后台「任务控制 → 扫描 sitemap」手动触发。
同一块面板会显示最近一次结果：域名、文件数、发现 URL、已入队、跳过、失败与耗时。

## 发现域名池

`seeds.json` 只是起点。抓取时从页面链接里发现的新域名会自动登记到 `discovered_domains`（域名、来源站点、发现节点、文档数、状态、首见/末见时间），重启后从已发现的站点继续，而不是回到原始种子重爬。

- `LoadSeeds` **只对本次新插入的种子入队**，已存在的种子不再每次启动/补种都重排。
- 启动时 `LoadDiscovered` 从池里补种：优先扫这些域名的 sitemap 找内容页，兜底入队站点根地址。
- 池是调度元数据，由主节点持有，后台「种子站点 → 发现域名池」按节点展示。

## 目录

```
cmd/queryza/          程序入口（角色、参数、依赖装配）
internal/config/      配置加载 + 节点级覆盖 + 运行时热更新
internal/store/       逻辑表结构（唯一定义）+ 多方言 DDL、SQL 方言重写、连接、缓存（QZCACHE/memory/Redis）
internal/backup/      节点间数据备份：导出/导入、策略与自动调度
internal/algo/        cgo 封装 C++ 算法
internal/embedding/   模型目录、Hub 下载、分词器、权重解析、推理、Provider 管理
internal/crawler/     抓取器（请求头/代理组/robots）、HTML 解析、Frontier、主循环
internal/index/       索引写入、向量化队列、自动补齐
internal/search/      本地检索与排序
internal/cluster/     中心调度、节点 Agent、fan-out 合并
internal/api/         单端口路由、管理 API、内部 API
internal/auth/        API Key 与管理员登录态
algo/                 C++ 算法源码
frontend/admin/       Vue 3 管理后台（内嵌）
seeds/seeds.json      种子站点表
configs/config.yaml   系统配置
configs/config.pgsql.yaml  PostgreSQL 示例配置
```

## 依赖

- Go 1.21+
- **g++（C++17）**：Transformer 前向内核是 C++ 实现（`algo/qztfm.cpp`），通过 **cgo 静态链接**进 `algo/libqzalgo.a`，再链进主程序。构建机必须有 g++，产出的二进制运行时不依赖 C++ 动态库。
- 存储：**MySQL 8 / MariaDB 10.5+** 或 **PostgreSQL 13+**（`database.engine: mysql | pgsql`）
- Redis（**可选**；默认 QZCACHE 已内置，无需额外服务，只有配 `cache.engine: redis` 才需要）
- 本地向量模型不需要额外运行时（推理内核已静态链接进二进制），每个模型约 200 MB 磁盘

## 安装（预编译包）

从 [Releases](https://github.com/imgjx/Queryza/releases) 下载 `queryza-<version>-linux-amd64.tar.gz`：

```bash
tar -xzf queryza-0.1.7-linux-amd64.tar.gz
cd queryza-0.1.7-linux-amd64

# 准备依赖：MySQL/MariaDB（或 PostgreSQL）；Redis 仅在 cache.engine=redis 时需要
mysql -uroot -e "CREATE DATABASE queryza CHARACTER SET utf8mb4;
  CREATE USER 'queryza'@'localhost' IDENTIFIED BY 'queryza';
  GRANT ALL ON queryza.* TO 'queryza'@'localhost';"

./start.sh                      # 读取 configs/config.yaml 启动
# 或指定端口与后台路径
./queryza -config configs/config.yaml -addr :8080 -admin-path /qz-admin
```

预编译二进制已静态链接 C++ 算法层，不依赖 `libqzalgo.so`，只需系统具备
glibc / libstdc++（主流发行版默认自带）。

用 PostgreSQL 时只建空库（`CREATE DATABASE queryza;`），把 `database.engine` 设为 `pgsql`
并给出 `postgres://` DSN，表由程序自己创建。`configs/config.pgsql.yaml` 是现成的样例。

## 从源码构建

```bash
# 1. 编译 C++ 算法层（静态库）
make algo          # 生成 algo/libqzalgo.a

# 2. 初始化数据库
mysql -uroot -e "CREATE DATABASE queryza CHARACTER SET utf8mb4;
  CREATE USER 'queryza'@'localhost' IDENTIFIED BY 'queryza';
  GRANT ALL ON queryza.* TO 'queryza'@'localhost';"

# 3. 编译主程序
make build         # 生成 bin/queryza，版本号由 VERSION 注入

# 4. 运行
make run

# 5. 打包发布产物（可选）
make dist          # 生成 dist/queryza-<version>-linux-amd64.tar.gz
```

启动后终端会打印随机管理后台路径与登录账号（默认 `admin / admin123`，可用环境变量
`QZ_ADMIN_USER` / `QZ_ADMIN_PASS` 覆盖）。

## 使用

### 0. 首次启动：看一段提示，回车继续

第一次启动会打印一段使用提示——作者把「这个工具是为哪些用法做的」写清楚，然后**回车继续**：

```
 使用提示（作者对预期用途的声明，不是许可条件）
────────────────────────────────────────────────────────────────
 回车继续（想先读文档就 Ctrl+C 退出，读完再启动）：
```

- **不需要同意任何东西**。这是 MIT 许可的软件，用、改、分发本来就不需要谁的许可；
  提示只是把作者的立场摆在你面前，看完回车就走。
- 非交互环境（systemd / Docker / CI）不等待输入，打印后直接启动；也可以加 `-skip-notice` 显式跳过等待。
- 展示记录写入 `system_config`（key=`usage_notice`），同一版本只打印一次；内容改版会再打印一次。
- 完整的预期用途说明见 [USAGE-POLICY.md](USAGE-POLICY.md)，责任范围见 [DISCLAIMER.md](DISCLAIMER.md)。

### 1. 管理后台

浏览器打开终端打印的 `http://127.0.0.1:8080/qz-xxxxxxxx`，登录后可：

- 查看索引规模、抓取进度、节点状态
- 手动入队 URL（抓取本身常驻自动运行）
- 管理种子站点
- 搜索测试（分词、BM25、向量分、来源、关键词高亮、分页、联想）
- 文档库（按节点分组查看，服务端分页，不会一次拉全量）
- 域名分配（按权重均衡、大域名分片、手动改派分片主副本）
- 创建 API 密钥（配额/QPS/结果上限）
- 查看与调整向量模型（下载、切换、补齐历史文档）
- 修改检索权重与抓取配置

后台是中英双语：切换按钮在侧栏左上角（登录页在右上角），首次打开按浏览器语言自动选择，非中文一律英文。

### 2. 调用检索 API

先在后台创建密钥，然后：

```bash
# 第 1 页，每页 10 条
curl -H "X-API-Key: qz_xxx" \
  "http://127.0.0.1:8080/api/v1/search?q=搜索引擎&page=1&size=10"

# 也可以直接给 offset
curl -H "X-API-Key: qz_xxx" \
  "http://127.0.0.1:8080/api/v1/search?q=搜索引擎&size=10&offset=20"

# POST 写法
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"query":"搜索引擎","page":2,"size":10}' \
  http://127.0.0.1:8080/api/v1/search

# 联想
curl -H "X-API-Key: qz_xxx" "http://127.0.0.1:8080/api/v1/suggest?q=数据"
```

响应：

```json
{
  "query": "搜索引擎",
  "tokens": ["搜索", "索引", "引擎"],
  "mode": "keyword",
  "total": 913,
  "page": 1,
  "size": 10,
  "pages": 92,
  "took_ms": 3,
  "hits": [
    {"doc_id":1,"url":"...","title":"...","domain":"...","snippet":"...",
     "score":2.1,"bm25":0.8,"vector":0,"site_weight":1.3,"source":"keyword"}
  ]
}
```

`total` 是倒排真实召回量；`pages` 按 `size` 算好，直接拿来渲染分页条即可。
`top_k` 仍作为 `size` 的别名兼容旧调用。

### 3. 自动化 API（按权限授权）

API 密钥带权限位，默认只有 `search`；写操作各自需要单独授权，`admin` 表示全部。

| 权限 | 接口 | 用途 |
|---|---|---|
| `search` | `GET/POST /api/v1/search`、`/api/v1/suggest` | 检索 |
| `doc:weight` | `POST /api/v1/manage/weight/doc` | 按 `id` 或 `url` 调整单个页面的 `site_weight` |
| `domain:weight` | `POST /api/v1/manage/weight/domain` | 调整某站点全部页面的 `site_weight` |
| `crawl:submit` | `POST /api/v1/manage/crawl` | 手动提交抓取，单次最多 500 条（默认优先级 80） |

```bash
# 查看密钥权限
curl -H "X-API-Key: qz_xxx" http://127.0.0.1:8080/api/v1/manage/whoami

# 页面权重（0.1–5.0，1.0 为中性）
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"url":"https://example.com/post/1","weight":2.0}' \
  http://127.0.0.1:8080/api/v1/manage/weight/doc

# 站点权重：该域名下所有文档
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"domain":"example.com","weight":1.5}' \
  http://127.0.0.1:8080/api/v1/manage/weight/domain

# 提交页面抓取
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"urls":["https://example.com/post/2"]}' \
  http://127.0.0.1:8080/api/v1/manage/crawl
```

权重改完立即生效：SQL 路径直接读行上的 `site_weight`，内存索引同步更新。

### 4. 集群部署

主节点：

```bash
./bin/queryza -config configs/config.yaml -role master -node-id master \
  -addr :8080 -advertise http://10.0.0.1:8080 -admin-path /my-admin -replica 2
```

子节点不再手写密钥，改由后台发放**一次性加入令牌**：

1. 后台「集群 / 节点」→ 添加节点，填节点 ID 与对外地址；
2. 复制生成的命令到目标机器执行：

```bash
./queryza -config configs/config.yaml -role node -node-id node-2 \
  -addr :8081 -advertise http://10.0.0.2:8081 \
  -master "https://cdn-a.example.com,https://cdn-b.example.com,http://10.0.0.1:8080" \
  -token <一次性令牌>
```

节点首次启动用令牌换取密钥，写入 `data/node_identity.json`，之后启动不再需要 token。

> 节点**不带管理界面**：它只监听 `/internal/*` 内部接口，其余路径一律 404。
> 抓取开关由主节点后台统一下发到各节点，各节点只领取自己负责的域名。

**主地址表**按顺序尝试：前面的是 CDN 入口，最后可以放直连 IP；某个入口不通就自动切下一个，
每分钟回到表首重试（CDN 套餐恢复后会自动切回去）。

**按权重分配**：节点权重表示它能承载多少内容。分配时选「已承载分片数 / 权重」最小的节点，
所以权重 2 的节点会分到大约两倍的分片。后台「域名分配 → 按权重均衡」可立刻重算，
之后每 6 个心跳也会自动校正一次。

**大域名分片**：单个域名文档量太大时（例如论坛、聚合站），可以把它拆成 1/2/4/8 个分片，
每个分片独立选主副本节点，URL 按哈希落到其中一个。检索照常 fan-out，结果按 URL 去重，
对调用方完全透明。`cluster.shard_docs_per_node`（默认 20000）控制自动拆片的阈值，
后台也能对单个域名手动调整。注意：调大分片后已入库的文档不会迁移，需要重新抓一轮才会均匀。

**多副本**：`-replica 2` 表示每个域名在两个节点各存一份。抓取由主副本负责，
检索只问主副本；主副本挂掉时先由副本代查，心跳超时后副本自动提为主副本。

**节点鉴权**：`/internal/register|heartbeat|search` 全部要求签名头
（`X-QZ-Node` / `X-QZ-Ts` / `X-QZ-Sign`），密钥一节点一把，时间戳偏移超过 5 分钟直接拒绝。

### 分片增长

每个域名默认一个分片。各节点每分钟上报一次本库各域名的文档量；某域名超过该节点的 `shard_docs` 容量时，主节点把分片数提到 `ceil(文档数 / 容量)`（上限 16），并把新分片分给其它节点。已入库的文档不迁移，新 URL 在入队时按 `hash(url) % 分片数` 落位。容量按节点生效：`nodes.<id>.shard_docs` 覆盖 `cluster.shard_docs_per_node`。

### 单节点上限与整节点卸载

`limits.max_docs_per_node`（默认 10000，可按节点覆盖）是单节点文档总数上限。节点上报的文档数达到即判「满」：

- `pickNode` 不再给它派新域名/分片，`Rebalance` 也不会把分片往满节点上搬；
- 维护循环里的 `DrainFullNodes` 把它名下全部主副本按其他在线未满节点的权重均分迁走，原节点降为只读副本，不再接新活。

内容型列表（文档、抓取日志）由主节点按需通过 `/internal/docs`、`/internal/logs` 向对应节点实时拉取，主节点不存文档/日志副本，只做调度。

## db 节点（数据库节点）

除 `master` / `node` 外，节点类型还支持 **`db`**：专门承载数据库的节点，可以跑 MySQL 也可以跑 PostgreSQL。

| 角色 | 职责 |
|---|---|
| `master` | 调度、分配分片、生成 DDL、提供管理后台 |
| `node` | 抓取 + 建索引 + 检索计算 |
| `db` | **承载数据库**；表由主节点生成、**在本节点执行**；默认也承担归属给它的算法 |

设计上把「表结构」和「建表动作」分开：

1. **表结构只在主节点定义**（`internal/store/schema.go`），是唯一事实来源；
2. 主节点按目标引擎渲染成 DDL，通过 `POST /internal/ddl {"engine":"pgsql"}` 下发；
3. **db 节点拿到语句后自己执行建表**——节点连的是它自己的库，主节点不代跑。

```yaml
# db 节点配置
database:
  engine: pgsql                      # mysql | pgsql
  dsn: "postgres://user:pass@127.0.0.1:5432/queryza?sslmode=disable"
cluster:
  role: db
  node_id: db-pg-1
  master_addrs: ["http://10.0.0.1:8080"]
```

启动日志会明确打印取到了多少条 DDL：

```
db 节点已按主节点下发的 42 条 DDL 完成初始化（引擎=pgsql，共 16 张表）
```

主节点取不到（还没起来 / 尚未领密钥）时自动回退本地 schema，节点不会起不来。

### 把库分给某个节点

一个集群可以挂多个库（例如 MySQL 热库 + PG 归档库）。在后台或通过 API 指定归属：

```bash
# 查看现有节点与库归属
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/api/v1/admin/databases

# 把 queryza_main 这个库交给 db-pg-1，算法也在它上面跑
curl -X POST http://127.0.0.1:8080/api/v1/admin/databases \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"queryza_main","engine":"pgsql","owner_node_id":"db-pg-1","role":"primary","algo":true}'
```

**归属节点就是跑算法的节点**：主节点在做分片分配时只把该节点作为候选
（`availableNodes` → `DatabaseOwner`），建表、索引、检索都落在它身上；
`algo: false` 表示这个节点只存数据、不参与计算。归属变更后分片会在下次同步时按新归属调整。

## 节点间数据备份

备份是**节点 A 把自己已有的数据推给节点 B**，不是让 B 去重新抓。抓取只发生在域名的主副本上，
副本节点通过这条通道拿到一份可用数据——主副本失联时可以直接接手，不用祈祷站点还愿意被重新抓一遍。

### 双向地址

每个节点要知道主节点在哪（`master_addrs`），也要让别的节点找得到自己（`peer_addr`）：

```yaml
cluster:
  master_addrs: ["https://master.example.com"]
  advertise_addr: "http://10.0.0.2:8080"   # 集群内部地址
  peer_addr: "https://node2.example.com"   # 对外域名，节点间备份推到这里
```

`peer_addr` 为空时回退 `advertise_addr`。节点注册时上报的就是这个地址，
所以副本节点能从 `nodes` 表里查到推送目标。

### 默认关闭，手动始终可用

```yaml
backup:
  auto: false              # 默认关；打开才定时互备
  interval_sec: 3600       # 每轮间隔
  target_node: ""          # 空：按 domain_replicas 自动选副本
  domains: []              # 空：本节点作为主副本的全部域名
  max_docs: 50000          # 单次推送文档上限
```

后台「数据备份」页可随时手动触发，不依赖自动开关：

```bash
# 触发一次（域名省略表示本节点全部主副本域名）
curl -X POST http://master:8080/api/v1/admin/backup \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"domains":["www.example.com"],"dst_node":"node-2"}'

# 看策略与最近任务
curl http://master:8080/api/v1/admin/backup -H "Authorization: Bearer $TOKEN"
```

### 传什么、不传什么

- **传**：文档（标题、正文、权重、抓取时间）、倒排 `postings`、词项 `terms`。
- **不传**：文档 ID（接收方按 `url_hash` 重新分配）、向量（各节点模型可能不同，跨模型搬运没有意义，接收方按自己的模型重算）。

传输走 `POST /internal/backup/import`，gzip 压缩的 JSON Lines，HMAC 签名校验。
读写超时在这个接口上单独放开——一个域名几十万条倒排，普通 API 的 15 秒读超时根本不够。

### 幂等

同一个域名重复推不会让数据膨胀：接收方先回退该文档旧倒排的词频（`df-1`）、删除旧行，再写入新数据。
实测同一域名推两次，`documents` / `postings` / `terms.df` 三项完全不变。

### 复制不是抓取

副本节点不做抓取：它只从主副本接收数据。这既避免重复打站点，也让「多副本」这件事
不变成「多爬几遍」。主副本失联后副本接手，下一个周期再由新的主副本对外提供数据。

## 配置要点

| 配置 | 说明 |
|---|---|
| `server.admin_path_random` | 为 true 时启动随机生成 admin 路径 |
| `database.engine` | `mysql` 或 `pgsql`，决定方言与建表语句；db 节点据此声明承载哪种库 |
| `cache.engine` | `qzcache`（默认，自研嵌入式 QZCACHE）、`memory`（简单 map）或 `redis`；Redis 不可用或初始化失败会依次降级到 QZCACHE / memory，而不是退出 |
| `cluster.peer_addr` | 本节点对外可直连的地址/域名，节点间备份用它当推送目标；空则回退 `advertise_addr` |
| `backup.auto` | **默认 false**。打开后按 `interval_sec` 自动互备；手动触发始终可用 |
| `backup.target_node` / `domains` / `max_docs` | 固定目标节点 / 限定域名 / 单次推送文档上限（默认 50000） |
| `crawler.mode` | `targeted` 只抓种子站点、关闭域名自发现；`full` 全网扩散 |
| `crawler.default_headers` | 全局默认请求头；`nodes.<id>.headers` 可按节点覆盖。UA 不在此处设置 |
| `crawler.ua_override` | **默认 false**。开启后才轮询 `user_agents`，否则一律用 `QueryzaBot/0.1.7` |
| `crawler.proxy_enabled` | **默认 false**。代理池总开关，关闭时配了代理也不用 |
| `crawler.proxy_group` | 代理组名；代理列表存 `system_config.proxy_groups`（JSON），仅在 `proxy_enabled: true` 时生效 |
| `crawler.store_mode` | 正文入库策略：`auto`（默认，站点 meta 摘要优先）/ `snippet`（只存前缀）/ `full`（存全文） |
| `crawler.full_text_ack` | **默认 false**。`store_mode: full` 必须同时置 true，否则后台直接 400 拒绝而不是静默降级 |
| `crawler.snippet_only_len` | `auto` / `snippet` 保留的正文字数，默认 480 |
| `crawler.concurrency` | 抓取 worker 数（想跑多快），默认 8；可在后台按节点覆盖并热生效 |
| `crawler.max_inflight` | **瞬时并发上限**（同时在途的请求数），默认 64，取 `min(concurrency, max_inflight)` |
| `crawler.queue_max_pending` | 瞬时待抓队列上限（pending 行数），默认 200000，到顶暂停入队 |
| `crawler.per_domain_interval_ms` | 同域最小间隔；站点 `Crawl-delay` 更大时自动取站点值 |
| `crawler.block_domains` | 黑名单，两种模式均生效 |
| `crawler.sitemap` | 启动抓取时自动扫描 sitemap |
| `crawler.sitemap_max_urls` | 站点地图导入的每域名条数上限，默认 3000 |
| `search.*` | BM25 参数、各路权重、时效与作弊惩罚 |
| `embedding.provider` | `local`（本节点内置模型）或 `openai`（兼容接口，可多节点共用） |
| `embedding.models_dir` | 本地模型存放目录，默认 `data/models` |
| `embedding.endpoint` | `auto` 先官方后镜像；也可强制 `official` / `mirror` |
| `embedding.auto_download` | 本地模型缺失时自动下载 |
| `embedding.auto_backfill` | 模型就绪后自动补齐历史文档向量 |
| `embedding.batch_size` | 向量化批大小，默认 8 |
| `limits.max_db_docs_per_node` | 单节点最大文档数 |
| `limits.max_docs_per_node` | 单节点文档总数上限，达到即整节点卸载（默认 10000） |
| `limits.max_redis_docs` | Redis 热数据上限 |
| `cluster.replica_factor` | 每个域名的副本数，1 为单副本 |
| `cluster.master_addrs` | 主节点地址表，按顺序故障切换 |
| `cluster.require_auth` | 是否强制内部接口签名，默认 true |

### 代理组配置

> 代理池**默认关闭**。只有 `crawler.proxy_enabled: true` 时下面的配置才会生效；
> 开关在后台「配置」里也能改，保存后抓取器立刻热替换。

代理组存在数据库 `system_config` 表（key=`proxy_groups`），格式：

```json
{
  "default": ["http://user:pass@1.1.1.1:8080", "socks5://2.2.2.2:1080"],
  "cn": ["http://3.3.3.3:3128"]
}
```

然后 `crawler.proxy_group: "default"` 或节点级覆盖。开启后抓取时按轮询选取代理。

> 提醒：用代理隐藏来源、绕过站点的封禁或限流决策，不在 [USAGE-POLICY.md](USAGE-POLICY.md) 说明的预期用途内。
> 该能力只为测试、跨境访问、企业内网等场景保留，开启即表示你确认场景合法并自行承担后果。

### 节点级配置

`configs/config.yaml` 的 `nodes` 段：

```yaml
nodes:
  node-1:
    weight: 2
    crawler_enabled: true
    proxy_group: "cn"
    headers:
      User-Agent: "CustomBot/1.0"
    max_db_docs: 500000
```

未配置的字段继承系统总配置。

## 已知限制

- **PostgreSQL 支持范围**：建表、文档写入、倒排、队列租约、检索这些核心链路已双引擎跑通（`go test -tags pgintegration` 可验证）。`information_schema` 增量迁移与列补齐只对 MySQL 生效；从旧 MySQL 库迁到 PG 需要重新抓取或自行导数。
- **被站点拒绝就停下**：部分站点对任何非浏览器 UA 直接 403，或整段拦截数据中心 IP。这是站点明确的拒绝意愿，本系统的处理是记录并跳过该域名——不换 UA、不挂代理去硬闯。要拿某个站点的内容，正当途径是联系站点取得许可。
- 向量索引是内存索引，有条数上限（默认 10 万条，另受 768 MB 预算约束）；超出后只索引最新文档，统计里会标记为截断。
- HNSW 是近似检索：`ef=96` 时召回约 99%，不是精确解。
- 中心调度为单点，无自动主备切换。
- 倒排索引存 MySQL，大规模下建议改为专用索引文件或列存。
- 部分站点（如 52pojie）有 Cloudflare 防护，默认请求头返回 403 即视为站点拒绝收录，直接跳过，不尝试绕过。
- 中文分词为 bigram 方案，无词典与词性，适合通用召回，专业领域可替换为词典分词。
- 本地推理是 CPU 单机方案，模型跑在持有文档的节点上，每个这类节点都要各自下载一份模型。

## 实测

本机双节点（MariaDB + Redis，master + node-1，`replica_factor=2`）：

| 项目 | 结果 |
|---|---|
| 抓取 | 4000+ 次请求，2600+ 页面成功；17 个站点命中各自的专属规则 |
| 入库 | 2200+ 篇，两个节点分片各占一半（约 1100 / 1100） |
| 检索 | 集群 fan-out 合并 7ms，跨节点结果无重复 |
| 副本 | 每个域名 1 主 1 副；主副本宕机后由副本代查，结果不中断 |
| 鉴权 | 无签名 / 伪造签名 / 未注册节点均返回 401 |
| 规则命中 | cnblogs、ithome、infoq、jianshu、douban、sspai 等按各自规则抽取 |
| 向量 | `awaembedding-v1-flash` 本地推理，256 维 int8，3467 篇全部完成向量化；HNSW 建图 0.6 s，500 候选召回 0.57 ms，缓存命中端到端约 7ms |

### 0.1.5：抓取质量与双引擎（实测）

| 项目 | 结果 |
|---|---|
| 抓取质量（对比 0.1.4） | 索引 10,271 → **32,051 篇**（26 个域名）；关键词命中 73 → **625**；列表类 URL 9 → 37；短页占比 22.2% → **14.7%**；导航文案污染 2.33% → **0.47%** |
| 摘要起点 | 622 条结果里 349 条（56%）关键词首现在 160 字之后；旧逻辑必然跳离正文开头，新逻辑 100% 从首句开始 |
| 检索延迟 | 冷查询 84–139 ms，热缓存 3–30 ms |
| PostgreSQL | 同一实例抓取入库 **330 篇 / 201,676 条倒排 / 74,014 个词项**；检索「DeepSeek」4 命中、「教程」72 命中 |
| db 节点 | 主节点下发 42 条 DDL，节点侧建出 16 张表；`queryza_main` 归属 `db-pg-1`，算法同节点执行 |
| 合规默认值 | robots 强制、Crawl-delay 取大、代理与 UA 默认关闭，均有单测覆盖 |

### 性能（0.1.1 优化后）

2900 篇文档 / 180 万条倒排、单机 MariaDB + Redis：

| 环节 | 优化前 | 优化后 |
|---|---|---|
| 检索（内部耗时） | 123 ms | **2–3 ms**（内存倒排，正文只回表几十条） |
| 检索（HTTP 端到端） | 130 ms | **14–34 ms** |
| 单篇索引 | 32.8 ms | **1.7 ms** 并发 / 11.6 ms 串行 |
| 索引吞吐 | ~30 篇/秒 | **~370 篇/秒** |
| 中文分词 | 26 MB/s | **64 MB/s** |
| 页面解析 | 5.6 ms | 4.7 ms |
| 抓取吞吐 | 4–5 页/秒 | **37 页/秒** |

抓取吞吐 ≈ 活跃域名数 × (1000 / `per_domain_interval_ms`)。默认 400ms 同域间隔下每个站点 2.5 页/秒，
是整个链路的硬上限；要更快就加域名，或在后台按节点把间隔调小（有 429 风险）。

内存索引在后台加载（2900 篇约 8 秒），就绪前检索自动走 SQL；文档数超过 `limits.max_mem_docs`
（默认 20 万）时自动放弃内存索引，不会把机器撑爆。

## 第三方组件

- [`hnswlib`](https://github.com/nmslib/hnswlib)（Apache-2.0）—— 向量索引使用的 HNSW 图实现，源码位于 `algo/hnswlib/`，静态编入 `libqzalgo.a`。

## 许可

[MIT](LICENSE)
