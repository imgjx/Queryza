# Queryza

A distributed full-text search engine that exposes a single HTTP API. Go for the service and orchestration, C++ for the ranking algorithms **and the transformer inference kernels**, MySQL + Redis for storage, Vue 3 for the admin console.

Current version **v0.1.4**. Focused on **text search** (keyword + optional vector hybrid), a single public port, running standalone or as a cluster. The admin console ships in **English and Chinese** and picks the language automatically from the browser.

[简体中文](README.zh-CN.md)

---

## Screenshots

| Overview | Documents |
|---|---|
| ![](docs/screenshots/02-overview.jpg) | ![](docs/screenshots/03-docs.jpg) |

| Nodes | Vector models |
|---|---|
| ![](docs/screenshots/06-nodes.jpg) | ![](docs/screenshots/12-embedding.jpg) |

| Domain assignment (primary / replica) | Search test |
|---|---|
| ![](docs/screenshots/11-assign.jpg) | ![](docs/screenshots/09-search.jpg) |

| Node settings (model + quantization) | API reference (scopes & examples) |
|---|---|
| ![](docs/screenshots/13-node-config.jpg) | ![](docs/screenshots/14-api-docs.jpg) |

---

## Architecture

```
                    ┌──────────────────────────────┐
   HTTP, one port ─▶│  master / standalone         │
   /api/v1/search   │  · API gateway + auth + quota│
   {admin_path}     │  · node register / heartbeat │
                    │  · domain shard assignment   │
                    │  · fan-out search + merge    │
                    └───────────┬──────────────────┘
                                │ /internal/search (HMAC signed)
                 ┌──────────────┼──────────────┐
                 ▼              ▼              ▼
             ┌────────┐    ┌────────┐    ┌────────┐
             │ Node A │    │ Node B │    │ Node C │
             │ crawl  │    │ crawl  │    │ crawl  │
             │ index  │    │ index  │    │ index  │
             │ search │    │ search │    │ search │
             └───┬────┘    └───┬────┘    └───┬────┘
                 └─────────────┼─────────────┘
                        MySQL (documents / inverted / metadata / shard ownership)
                        Redis (hot data / query cache / QPS / quota)

domain → node is many-to-many: a domain can live on N nodes (replica_factor),
but search only asks the primary replica. Replicas stay idle and take over on failure.
```

- **Single port**: admin console, public API and internal endpoints all share `server.addr`; the admin path is randomly generated at startup (configurable).
- **Domain replicas**: every domain is assigned `replica_factor` nodes (default 1). One of them is the **primary replica** and owns crawling and indexing; search only queries the primary so the same document is never returned twice.
- **Failover**: when the primary is offline the master transparently queries a replica holding the same domain; after a heartbeat timeout the replica is promoted.
- **Rebalancing**: when a node joins, part of the primary load moves from the busiest node to the idlest one, and the replica count is topped up.
- **Hot / cold split**: cold data in MySQL; Redis holds only temporary data — trending terms, short-lived query results and a **hot-query cache** (results of queries searched ≥3 times in a day are passively promoted into a keep-alive cache, LRU-evicted past `limits.max_hot_cache`, configurable per node). Redis is never a database substitute; the full corpus lives in MySQL only.
- **Resident crawler**: crawling starts on boot and never stops (`crawler.auto_start`, on by default). When the frontier runs dry the crawler re-seeds, re-scans sitemaps (every 10 min) and starts a new round; `max_pages_per_run` is a per-round cap with a 30 s cooldown between rounds.
- **Node authentication**: all `/internal/*` calls between nodes use HMAC-SHA256 with one key per node; unregistered or disabled nodes get 403.
- **Single scheduler**: the master handles registration, heartbeats, shard assignment and search fan-out. Without it the cluster cannot schedule (by design; active/standby is future work).

## Retrieval pipeline

```
query → normalize → C++ tokenizer → parallel recall (inverted BM25 / vector ANN)
      → normalize + fuse → business weights (site / dynamic / trust / freshness / spam) → TopK → snippet
```

- Tokenization, BM25, cosine similarity and RRF live in `algo/` (C++) and are called through cgo; the algorithm layer is compiled into a static library and linked into the binary.
- A single node (standalone, or only the local node online) returns raw local scores; with several nodes, each node's results are min-max normalized, then merged and deduplicated by node weight.
- Vector recall: documents are embedded asynchronously through an OpenAI-compatible `embeddings` endpoint or a local model, vectors are stored as MySQL BLOBs **and** kept in an in-memory HNSW graph (hnswlib, C++ via cgo). Queries walk the graph instead of scanning the table: ~0.6 ms for 500 neighbours over 3.5 k vectors, and it stays sub-linear as the corpus grows. While the graph is being built (or right after a model dimension change) search transparently falls back to the SQL scan.

## Vector models

Five built-in models in a fixed order — the first is the default and the recommended one for most deployments:

| # | Model | Dim | Size | Pooling | Languages | Open-source |
|---|---|---|---|---|---|---|
| 1 | `awaembedding-v1-flash` | 256 | 48 MB | mean | zh | [huggingface.co/imgjx/awaembedding-v1-flash](https://huggingface.co/imgjx/awaembedding-v1-flash) |
| 2 | `bge-small-zh-v1.5` | 512 | 95 MB | cls | zh / en | [huggingface.co/BAAI/bge-small-zh-v1.5](https://huggingface.co/BAAI/bge-small-zh-v1.5) |
| 3 | `bge-base-zh-v1.5` | 768 | 400 MB | cls | zh / en | [huggingface.co/BAAI/bge-base-zh-v1.5](https://huggingface.co/BAAI/bge-base-zh-v1.5) |
| 4 | `m3e-small` | 512 | 100 MB | mean | zh | [huggingface.co/moka-ai/m3e-small](https://huggingface.co/moka-ai/m3e-small) |
| 5 | `m3e-base` | 768 | 400 MB | mean | zh | [huggingface.co/moka-ai/m3e-base](https://huggingface.co/moka-ai/m3e-base) |

Two deployment modes:

- **Local (`provider: local`)** — pure-Go CPU inference, no Python, no ONNX Runtime, no `libtorch`. The binary parses `model.pt` / `pytorch_model.bin` / `model.safetensors` and runs the transformer itself. Models are downloaded on demand: the hub probes **Hugging Face official first, falls back to `hf-mirror.com`** based on the detected network, retries with the other source on failure, and writes files atomically (`.part` → rename). Downloads include everything the model needs — weights, `tokenizer.json`, `config.json`, pooling config.
- **OpenAI-compatible (`provider: openai`)** — any `/v1/embeddings` service: OpenAI, SiliconFlow, DashScope, vLLM, Ollama, Xinference…

### Node-level configuration

The vector configuration can be **shared** or **per node**:

- **Shared (inherit global)** — the node `embedding` block is absent, so the node uses the global configuration. This is the default and is intended for an OpenAI-compatible service that every node can reach.
- **Node-specific** — the `embedding` block exists on that node and overrides the global one, field by field. **Only a node-specific block can switch that node to `local` inference**, because model files and CPU budget belong to one machine.

```yaml
embedding:                     # global (shared) configuration
  enabled: true
  provider: openai
  base_url: "https://api.siliconflow.cn/v1"
  model: "BAAI/bge-m3"
  dim: 1024

nodes:
  node-2:
    embedding:                 # this node opts out of the shared config
      provider: local
      model: awaembedding-v1-flash
      models_dir: data/models
      endpoint: auto           # auto | official | mirror
      auto_download: true
      threads: 8
```

Assignments pushed from the admin console reach child nodes through the heartbeat response, so a node never needs to read the master's database. The active provider is swapped atomically: while a model downloads or loads, the previous provider keeps serving.

### Quantization

Quantization is a **deploy-time setting of each node** (`quantize` in the node's own embedding config), because weights and memory are machine-bound. The shared config only covers OpenAI-compatible endpoints. Three tiers:

| Tier | Weight memory | Cosine vs fp32 | Use when |
|---|---|---|---|
| `int8` (default) | ~1/4 of fp32 | > 0.9998 | most deployments |
| `int4` | ~1/5 of fp32 | ~0.97 | small-memory nodes, many models per host |
| `off` (fp32) | 4× int8 | exact | quality first, short texts |

On `int8`, weights shipped by the model repo (`model.int8.safetensors` plus `.scale`) are used as-is; otherwise the node blocks-quantizes on load — no extra files, no Python, no re-download. `int4` always converts locally (32 values per block, two nibbles per byte).

Quantization does not change the vector dimension, but vectors produced with different tiers are not comparable at the margin, so re-run the backfill after switching.

Details, model notes and benchmarks: [`docs/vector-models.md`](docs/vector-models.md).

## Content extraction rule library

Body extraction is not a single generic heuristic — it is a **rule library plus a generic fallback**:

1. Match by **domain suffix** first (`cnblogs.com`, `zhihu.com` …), most specific wins;
2. If no domain matches, detect the CMS by **page fingerprint** (`wp-content`, `Powered by Discuz`, `typecho` …);
3. Only then fall back to **generic rules**: semantic tags → common body class names → paragraph density scoring.

Each rule carries body selectors, block selectors to strip, id/class keywords, title selectors and a minimum length.
If a matched body is too short the generic rules take over, so a page is never washed blank. There are **121 built-in rules** covering Chinese tech communities, news portals, forum/CMS engines and common overseas sites. Crawl logs record the matched rule ID and the admin **Extraction rules** page lists them all.

Adding a site is one entry in `internal/crawler/ruleset.go`:

```go
{ID: "example", Name: "Example", Priority: 100, Domains: []string{"example.com"},
    Content: []string{".article-body", "article"},
    Strip:   []string{".comment", ".sidebar"},
    Title:   []string{"h1"}, MinLen: 150},
```

## Sitemap discovery

A seed usually gives you one homepage. A sitemap gives you every article at once, so the crawler looks for one before it starts following links:

1. read `robots.txt` and take every `Sitemap:` line (relative URLs resolved);
2. if there is none, try `/sitemap.xml`;
3. follow `<sitemapindex>` children (up to `sitemap_max_files`, `.xml.gz` handled);
4. keep same-site, HTML-looking URLs, cap each domain at `sitemap_max_urls`, and enqueue them above ordinary discovered links.

The scan runs when a crawl starts (`crawler.sitemap: true`) and is re-run automatically every 10 minutes while the crawler is resident, so newly published articles keep flowing in; it can also be triggered by hand from **Crawl → Scan sitemaps**. That panel also shows the last result: domains, files, URLs found, queued, skipped, errors and elapsed time.

## Discovered domain pool

`seeds.json` is only the starting point. Every new domain found while following links is recorded in `discovered_domains` (domain, source site, discovering node, doc count, status, first/last seen), so a restart continues from what has already been discovered instead of re-crawling the original seeds from scratch.

- `LoadSeeds` enqueues **only newly inserted seeds**; existing seeds are not re-queued on every start or re-seed cycle.
- On startup, `LoadDiscovered` re-seeds from the pool: it scans each domain's sitemap first and falls back to the site root, so crawling resumes where it left off.
- The pool is scheduler metadata held by the master and is visible per node in **Seed sites → Discovered domains**.

## Layout

```
cmd/queryza/          entry point (role, flags, dependency wiring)
internal/config/      config loading + node overrides + runtime hot reload
internal/store/       MySQL schema / connections, Redis wrapper
internal/algo/        cgo bindings for the C++ algorithms
internal/embedding/   model catalog, hub download, tokenizer, weights, inference, provider manager
internal/crawler/     fetcher (headers / proxy groups / robots), HTML parsing, frontier, main loop
internal/index/       index writer, embedding queue, auto backfill
internal/search/      local retrieval and ranking
internal/cluster/     scheduler, node agent, fan-out merge
internal/api/         single-port routing, admin API, internal API
internal/auth/        API keys and admin sessions
algo/                 C++ algorithm sources
frontend/admin/       Vue 3 admin console (embedded)
seeds/seeds.json      seed sites
configs/config.yaml   system configuration
```

## Requirements

- Go 1.21+
- g++ (C++17)
- MySQL / MariaDB
- Redis
- For `provider: local`: nothing extra — inference is pure Go. Roughly 200 MB of disk per model.

## Install (prebuilt package)

Download `queryza-<version>-linux-amd64.tar.gz` from [Releases](https://github.com/imgjx/Queryza/releases):

```bash
tar -xzf queryza-0.1.4-linux-amd64.tar.gz
cd queryza-0.1.4-linux-amd64

# prepare dependencies: MySQL/MariaDB + Redis
mysql -uroot -e "CREATE DATABASE queryza CHARACTER SET utf8mb4;
  CREATE USER 'queryza'@'localhost' IDENTIFIED BY 'queryza';
  GRANT ALL ON queryza.* TO 'queryza'@'localhost';"

./start.sh                      # starts with configs/config.yaml
# or specify port and admin path
./queryza -config configs/config.yaml -addr :8080 -admin-path /qz-admin
```

The prebuilt binary statically links the C++ layer — no `libqzalgo.so` needed, only glibc / libstdc++ (present on every mainstream distribution).

## Build from source

```bash
# 1. build the C++ algorithm layer (static library)
make algo          # produces algo/libqzalgo.a

# 2. initialize the database
mysql -uroot -e "CREATE DATABASE queryza CHARACTER SET utf8mb4;
  CREATE USER 'queryza'@'localhost' IDENTIFIED BY 'queryza';
  GRANT ALL ON queryza.* TO 'queryza'@'localhost';"

# 3. build the service
make build         # produces bin/queryza, version injected from VERSION

# 4. run
make run

# 5. package a release artifact (optional)
make dist          # produces dist/queryza-<version>-linux-amd64.tar.gz
```

On startup the terminal prints the random admin path and the login account (default `admin / admin123`, override with `QZ_ADMIN_USER` / `QZ_ADMIN_PASS`).

## Usage

### 1. Admin console

Open the `http://127.0.0.1:8080/qz-xxxxxxxx` path printed by the terminal. From there you can:

- watch index size, crawl progress and node status
- enqueue URLs manually (crawling itself is resident and starts automatically)
- manage seed sites
- run search tests (tokens, BM25, vector score, source, keyword highlight, pagination, suggestions)
- browse the document library, grouped by node, paginated server-side
- assign domains (weight-balanced, big-domain sharding, manual shard re-assignment)
- create API keys (quota / QPS / result limit)
- inspect, download and switch vector models
- edit ranking weights and crawler settings

The console speaks **English and Chinese**: the switcher sits in the top-left of the sidebar (and top-right of the login page), and the initial language follows the browser — anything that is not Chinese opens in English.

### 2. Call the search API

Create a key in the console first, then:

```bash
# page 1, 10 results per page
curl -H "X-API-Key: qz_xxx" \
  "http://127.0.0.1:8080/api/v1/search?q=search+engine&page=1&size=10"

# offset also works
curl -H "X-API-Key: qz_xxx" \
  "http://127.0.0.1:8080/api/v1/search?q=search+engine&size=10&offset=20"

# POST
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"query":"search engine","page":2,"size":10}' \
  http://127.0.0.1:8080/api/v1/search

# suggestions
curl -H "X-API-Key: qz_xxx" "http://127.0.0.1:8080/api/v1/suggest?q=data"
```

Response:

```json
{
  "query": "search engine",
  "tokens": ["search", "engine"],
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

`total` is the real number of documents recalled from the inverted index; `pages` is precomputed from `size`, ready to render a pager.
`top_k` is still accepted as an alias of `size` for older clients.

### 3. Automation API (scoped keys)

API keys carry scopes. `search` is granted by default; the write endpoints need their own scope, and `admin` covers everything.

| Scope | Endpoint | Purpose |
|---|---|---|
| `search` | `GET/POST /api/v1/search`, `/api/v1/suggest` | retrieval |
| `doc:weight` | `POST /api/v1/manage/weight/doc` | set `site_weight` for one page, by `id` or `url` |
| `domain:weight` | `POST /api/v1/manage/weight/domain` | set `site_weight` for every page of a domain |
| `crawl:submit` | `POST /api/v1/manage/crawl` | enqueue up to 500 URLs (priority 80 by default) |

```bash
# what can this key do?
curl -H "X-API-Key: qz_xxx" http://127.0.0.1:8080/api/v1/manage/whoami

# page weight (0.1–5.0, 1.0 is neutral)
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"url":"https://example.com/post/1","weight":2.0}' \
  http://127.0.0.1:8080/api/v1/manage/weight/doc

# site weight: every document of that domain
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"domain":"example.com","weight":1.5}' \
  http://127.0.0.1:8080/api/v1/manage/weight/domain

# submit pages for crawling
curl -X POST -H "X-API-Key: qz_xxx" -H "Content-Type: application/json" \
  -d '{"urls":["https://example.com/post/2"]}' \
  http://127.0.0.1:8080/api/v1/manage/crawl
```

Weight changes take effect immediately: the SQL path reads `site_weight` from the row, and the in-memory index is updated in place.

### 4. Cluster deployment

Master:

```bash
./bin/queryza -config configs/config.yaml -role master -node-id master \
  -addr :8080 -advertise http://10.0.0.1:8080 -admin-path /my-admin -replica 2
```

Child nodes no longer need a hand-written secret — the console issues a **one-time join token**:

1. Console → Cluster / Nodes → add node, fill in node ID and public address;
2. Copy the generated command to the target machine:

```bash
./queryza -config configs/config.yaml -role node -node-id node-2 \
  -addr :8081 -advertise http://10.0.0.2:8081 \
  -master "https://cdn-a.example.com,https://cdn-b.example.com,http://10.0.0.1:8080" \
  -token <one-time-token>
```

The first start exchanges the token for a key and writes it to `data/node_identity.json`; later starts need no token.

> Nodes **have no admin UI**: they only listen on `/internal/*`, every other path returns 404.
> The crawl switch is pushed from the master, and each node only claims the domains it owns.

**Master address list** is tried in order: CDN entry points first, direct IP last; the next entry is used when one fails, and the list is retried from the top every minute (so traffic returns to the CDN once it recovers).

**Weight-based assignment**: a node's weight says how much content it can hold. Assignment picks the node with the smallest `assigned shards / weight`, so a node with weight 2 gets roughly twice the shards. The console's **Domain assignment → Balance by weight** recomputes immediately, and every 6 heartbeats afterwards.

**Big-domain sharding**: when a single domain grows too large (forums, aggregators) it can be split into 1/2/4/8 shards, each with its own primary node, URLs landing on a shard by hash. Search fans out as usual and deduplicates by URL, fully transparent to callers. `cluster.shard_docs_per_node` (default 20000) sets the automatic split threshold, and the console can adjust a single domain by hand. Note: raising the shard count does not migrate existing documents — crawl the domain again to rebalance.

**Replicas**: `-replica 2` keeps one copy of every domain on two nodes. Crawling is done by the primary, search only asks the primary; when it dies a replica answers, and after the heartbeat timeout it is promoted.

**Node authentication**: `/internal/register|heartbeat|search` all require signature headers (`X-QZ-Node` / `X-QZ-Ts` / `X-QZ-Sign`), one key per node, with timestamps more than 5 minutes off rejected outright.

### Shard growth

A domain starts with one shard. Every node reports the document count of the domains it holds (once a minute); when a domain exceeds that node's `shard_docs` capacity, the master raises the shard count to `ceil(docs / shard_docs)` (capped at 16) and hands the new shards to other nodes. Documents already stored stay where they are — new URLs are routed by `hash(url) % shards` at enqueue time. Capacity is per node: `nodes.<id>.shard_docs` overrides `cluster.shard_docs_per_node`.

### Node capacity and draining

`limits.max_docs_per_node` (default 10000, overridable per node) is the per-node document ceiling. Once a node's reported doc count reaches it, the node is marked full:

- `pickNode` stops assigning new domains/shards to it, and `Rebalance` never moves shards onto it;
- `DrainFullNodes` (in the maintenance loop) moves every primary route it owns to other online, non-full nodes, weighted evenly; the old node is demoted to a read-only replica and stops taking new work.

Content lists (documents, crawl logs) are pulled from the owning node on demand via `/internal/docs` and `/internal/logs` — the master stores no document or log copies, it only schedules.

## Configuration highlights

| Key | Meaning |
|---|---|
| `server.admin_path_random` | generate a random admin path on startup |
| `crawler.mode` | `targeted` crawls seed sites only, no domain discovery; `full` spreads across the web |
| `crawler.default_headers` | global default request headers; `nodes.<id>.headers` overrides per node |
| `crawler.proxy_group` | proxy group name; the list lives in `system_config.proxy_groups` (JSON) |
| `crawler.block_domains` | blacklist, applies in both modes |
| `crawler.sitemap` | discover sitemaps when a crawl starts |
| `crawler.sitemap_max_urls` | per-domain URL cap for sitemap imports (default 3000) |
| `search.*` | BM25 parameters, per-channel weights, freshness and spam penalties |
| `embedding.provider` | `local` (built-in model, this node) or `openai` (compatible endpoint, shareable) |
| `embedding.models_dir` | where local models are stored (default `data/models`) |
| `embedding.endpoint` | `auto` probes the official hub then the mirror; or force `official` / `mirror` |
| `embedding.auto_download` | download a missing local model automatically |
| `embedding.auto_backfill` | embed historical documents once the model is ready |
| `embedding.batch_size` | documents per embedding batch (default 8) |
| `limits.max_db_docs_per_node` | maximum documents per node |
| `limits.max_docs_per_node` | per-node document ceiling; reaching it drains the node onto others (default 10000) |
| `limits.max_redis_docs` | Redis hot data cap |
| `cluster.replica_factor` | replicas per domain, 1 means single copy |
| `cluster.master_addrs` | master address list, failover in order |
| `cluster.require_auth` | enforce internal request signing, default true |

### Proxy groups

Proxy groups live in the `system_config` table (key=`proxy_groups`):

```json
{
  "default": ["http://user:pass@1.1.1.1:8080", "socks5://2.2.2.2:1080"],
  "cn": ["http://3.3.3.3:3128"]
}
```

Then set `crawler.proxy_group: "default"` or override it per node. Proxies are picked round-robin per request.

### Node-level overrides

The `nodes` block in `configs/config.yaml`:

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

Fields that are not set inherit the global configuration.

## Known limitations

- The vector index is in-memory and capped (100 k vectors by default, plus a 768 MB budget); beyond that only the newest documents are indexed and the stats flag it as truncated.
- HNSW is approximate: recall is ~99 % at `ef=96` on built-in models, not exact.
- The scheduler is a single point with no automatic failover.
- The inverted index lives in MySQL; at large scale move it to dedicated index files or a column store.
- Some sites (e.g. 52pojie) sit behind Cloudflare and return 403 with default headers — configure cookies or a proxy.
- Chinese tokenization is bigram-based with no dictionary or POS tags. Good for general recall; swap in a dictionary tokenizer for specialised domains.
- Local inference is CPU-only and runs on the node that owns the documents, so each such node downloads its own copy of the model.

## Measurements

Local two-node setup (MariaDB + Redis, master + node-1, `replica_factor=2`):

| Item | Result |
|---|---|
| Crawling | 4000+ requests, 2600+ pages fetched; 17 sites hit their own rule |
| Indexing | 2200+ documents, split evenly across the two nodes (~1100 each) |
| Search | cluster fan-out merge in 7 ms, no duplicate across nodes |
| Replicas | one primary and one replica per domain; search keeps working when the primary dies |
| Auth | unsigned / forged / unregistered node all return 401 |
| Rule hits | cnblogs, ithome, infoq, jianshu, douban, sspai extracted by their own rules |
| Vector | `awaembedding-v1-flash` local, 256-dim int8, all 3,467 documents embedded; HNSW built in 0.6 s, 0.57 ms per 500-candidate recall; ~7 ms end-to-end on cache hit |

### Performance (after the 0.1.1 optimisation pass)

2900 documents / 1.8 M postings, single-host MariaDB + Redis:

| Stage | Before | After |
|---|---|---|
| Search (internal) | 123 ms | **2–3 ms** (in-memory inverted index, bodies fetched for a few dozen hits) |
| Search (HTTP end to end) | 130 ms | **14–34 ms** |
| Single document index | 32.8 ms | **1.7 ms** concurrent / 11.6 ms serial |
| Index throughput | ~30 docs/s | **~370 docs/s** |
| Chinese tokenization | 26 MB/s | **64 MB/s** |
| Page parsing | 5.6 ms | 4.7 ms |
| Crawl throughput | 4–5 pages/s | **37 pages/s** |

Crawl throughput ≈ active domains × (1000 / `per_domain_interval_ms`). With the default 400 ms per-domain interval that is 2.5 pages/s per site — the hard ceiling of the whole pipeline. Go faster by adding domains, or lower the interval per node in the console (429 risk).

The in-memory index loads in the background (2900 documents take about 8 s); until it is ready search falls back to SQL. Above `limits.max_mem_docs` (default 200 k) the in-memory index is abandoned, so the box never runs out of memory.

## Third-party

- [`hnswlib`](https://github.com/nmslib/hnswlib) (Apache-2.0) — HNSW graph used by the vector index; vendored under `algo/hnswlib/`.

## License

[MIT](LICENSE)
