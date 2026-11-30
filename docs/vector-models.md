# Vector models

Queryza embeds documents with one of two provider families and stores the result as a `BLOB` next to the document row. Retrieval then blends BM25 and cosine similarity. This page covers the built-in models, how they are downloaded, how to configure them per node, and what was measured.

English | [简体中文](vector-models.zh-CN.md)

---

## Built-in models

The catalog is fixed and ordered — the first entry is the default.

| # | Model ID | Display name | Dim | Pooling | Size | Languages | Open source |
|---|---|---|---|---|---|---|---|
| 1 | `awaembedding-v1-flash` | awaembedding-v1-flash | 256 | mean | 48 MB | Chinese | <https://huggingface.co/imgjx/awaembedding-v1-flash> |
| 2 | `bge-zh-small` | bge-small-zh-v1.5 | 512 | cls | 95 MB | Chinese, English | <https://huggingface.co/BAAI/bge-small-zh-v1.5> |
| 3 | `bge-zh-base` | bge-base-zh-v1.5 | 768 | cls | 400 MB | Chinese, English | <https://huggingface.co/BAAI/bge-base-zh-v1.5> |
| 4 | `m3e` | m3e-small | 512 | mean | 100 MB | Chinese | <https://huggingface.co/moka-ai/m3e-small> |
| 5 | `m3e-base` | m3e-base | 768 | mean | 400 MB | Chinese | <https://huggingface.co/moka-ai/m3e-base> |

### 1. awaembedding-v1-flash

12 M parameters, 256 dimensions, fastest on CPU — the default for a local deployment.

- Open source: <https://huggingface.co/imgjx/awaembedding-v1-flash>
- Architecture: Pre-LN bidirectional transformer, fused QKV, masked mean pooling, linear head, mean-centering + whitening.
- Weights: `model.pt` (PyTorch pickle), parsed by our own reader — no `torch` at runtime.
- 8 layers, hidden 256, 8 heads, FFN 1664, vocabulary 10,992 (BPE), max 384 tokens.
- Chinese-first by design: it does carry some multilingual ability through its tokenizer and training data, but the model card is explicit that non-Chinese quality is weak and should not be relied on.
- Tokenizer: byte-level BPE (`tokenizer.json`), GPT-2 style.
- Roughly 38 ms per short paragraph on a 32-core box, 256 dims means a third of the storage of a 768-dim model.

### 2. bge-small-zh-v1.5

- Open source: <https://huggingface.co/BAAI/bge-small-zh-v1.5>
- Architecture: BERT, 4 layers, CLS pooling, post-LN.
- Tokenizer: WordPiece with `BertNormalizer`.
- Ships a query instruction (`为这个句子生成表示以用于检索相关文章：`) that Queryza adds **only** on `EmbedQuery`, never on document embedding — this is how BGE models are meant to be used.
- Strong general Chinese semantics; 512 dims.

### 3. bge-base-zh-v1.5

- Open source: <https://huggingface.co/BAAI/bge-base-zh-v1.5>
- Architecture: BERT, 12 layers, 768 dims, CLS pooling; same query instruction as bge-small.
- Noticeably better recall on longer Chinese text than the small model; roughly 4× the memory and slower per encode.

### 4. m3e-small

- Open source: <https://huggingface.co/moka-ai/m3e-small>
- Architecture: BERT, mean pooling.
- Steadier than CLS pooling on long and colloquial text; 512 dims.
- No query instruction.

### 5. m3e-base

- Open source: <https://huggingface.co/moka-ai/m3e-base>
- Architecture: BERT, 12 layers, 768 dims, mean pooling; no query instruction.
- Richer semantics on long documents; the same anisotropy as m3e-small applies, so recalibrate any fixed threshold.

## Deployment modes

### Local (`provider: local`)

Pure Go inference. The binary contains:

- a pickle interpreter that reads PyTorch `.pt` / `.bin` state dicts (including `BINPERSID` storages and strided views),
- a safetensors parser,
- two tokenizer families (byte-level BPE and WordPiece + `BertNormalizer`) with `added_tokens` and `TemplateProcessing`,
- the transformer forward pass (attention, LayerNorm, GELU FFN), parallelised by rows and by attention head.

There is **no** Python, ONNX Runtime, libtorch or CGO dependency for inference. A model is just a directory:

```
data/models/awaembedding-v1-flash/
├── model.pt
├── tokenizer.json
├── README.md
└── manifest.json      # written after a successful download
```

#### Download and mirror selection

`embedding.endpoint` controls where files come from:

| Value | Behaviour |
|---|---|
| `auto` (default) | probe Hugging Face official with a 2.5 s timeout; if it fails, use `hf-mirror.com` with a 4 s timeout. The decision is cached for 10 minutes. |
| `official` | always `huggingface.co` |
| `mirror` | always `hf-mirror.com` |

A download that fails midway switches to the other source and retries; files are written to `<name>.part` and renamed when complete, so an interrupted download never leaves a half-valid model behind. Every file listed in the model spec is fetched — weights, tokenizer, config, pooling config.

`embedding.auto_download: true` makes the node fetch a missing model when it starts. In the admin console, pick the model in **Vector models → Configure** and tick *Download model if missing*; the model page shows a per-file progress bar.

#### Threads

`embedding.threads` (0 = `GOMAXPROCS`). Matrix multiplication is split by row or by output dimension, attention by head. On a 32-core machine 8 threads is usually the sweet spot — beyond that memory bandwidth becomes the limit.

### Quantization

Quantization is picked **per node at deploy time** (`quantize` in the node's own embedding config) — the shared config only covers OpenAI-compatible endpoints. Three tiers:

| Tier | Weight memory | cos vs fp32 | When |
|---|---|---|---|
| `int8` (default) | ~1/4 of fp32 | > 0.9998 | most deployments |
| `int4` | ~1/5 of fp32 | 0.96–0.99 | small-memory nodes, many models per host |
| `off` | 4× int8 | exact | quality first |

For `int8` the order is:

1. if the repo ships its own quantized weights — `model.int8.safetensors` with a matching `.scale` tensor — they are applied first;
2. whatever is left is quantized on the node at load time — symmetric, in **blocks of 64 values** (`scale = max|x| / 127` per block), which keeps cosine error under 0.02 % even at 768 dims.

`int4` always converts locally: symmetric, **blocks of 32 values** (`scale = max|x| / 7`), two nibbles packed per byte. Measured cosine vs fp32: awa 0.978, bge-small 0.967, m3e 0.989 — fine for recall, visible on fine-grained reranking.

Only 2-D matrices above 16 K elements are quantized; token embeddings and the whitening matrix stay fp32 because they are read row-by-row rather than through the matrix kernel.

At inference each layer is dequantized into a reusable buffer right before the matmul, so the steady-state memory is one layer plus int8 weights, and the extra cost is the dequantization pass — measured at **+8–20 % latency**:

| Model | Dim | fp32 | int8 | cos(fp32, int8) |
|---|---|---|---|---|
| awaembedding-v1-flash | 256 | 24.9 ms | 30.6 ms | 0.99991 |
| bge-small-zh-v1.5 | 512 | 42.4 ms | 48.8 ms | 0.99981 |
| bge-base-zh-v1.5 | 768 | 233 ms | 262 ms | 0.99987 |
| m3e-small | 512 | 42.9 ms | 49.9 ms | 0.99993 |

Dimensions never change across tiers, but vectors from different settings are not comparable at the margin — re-run the backfill after switching.

### OpenAI-compatible (`provider: openai`)

Any service exposing `POST /v1/embeddings`:

```yaml
embedding:
  enabled: true
  provider: openai
  base_url: "https://api.siliconflow.cn/v1"
  api_key: "sk-..."
  model: "BAAI/bge-m3"
  dim: 1024
  timeout_sec: 20
  batch_size: 32
```

Requests are batched (`input` array) and responses are matched back by `index`, so a provider returning results out of order cannot corrupt the mapping.

## Shared vs per-node configuration

The global `embedding` block is the **shared** configuration — normally an OpenAI-compatible endpoint every node can reach.

A node either inherits it or carries its own block:

| Node block | Meaning |
|---|---|
| absent (`null`) | inherit the global configuration — this is "shared" |
| present | per-node override, field by field; unset fields still inherit |

Resolution happens in `config.EmbeddingFrom(base, override)`, so the two paths produce the same struct and the rest of the code never branches.

**Only a per-node block can set `provider: local`.** Local inference needs the model files and the CPU of that specific machine; letting the shared configuration point at `local` would be meaningless for other nodes. In the admin console a node's config dialog therefore shows a `Inherit global / Node-specific` switch, and the `local` option only appears in the node-specific branch.

```yaml
embedding:                     # shared
  enabled: true
  provider: openai
  base_url: "https://api.openai.com/v1"
  model: "text-embedding-3-small"
  dim: 1536

nodes:
  node-2:
    embedding:                 # this node runs its own model
      provider: local
      model: awaembedding-v1-flash
      models_dir: data/models
      endpoint: auto
      auto_download: true
      threads: 8
      auto_backfill: true
```

Child nodes receive both the global configuration and their own override **in the heartbeat response**, so they never read the master's database. The master watches the config file every few seconds and reloads when the embedding fingerprint changes.

### Hot swap

`embedding.Manager` holds the active provider behind a generation counter. Changing the configuration:

1. bumps the generation,
2. builds the new provider in the background (downloading and loading a local model can take seconds),
3. atomically replaces the provider; in-flight requests finish on the old one.

While a model is downloading, the old provider keeps serving — the search API never blocks on a model switch. Status is surfaced as `state / provider / model / dim / threads / progress` in the admin console and in the heartbeat payload.

## Embedding pipeline

- On insert/update, documents go into an `embedQ` channel; a worker batches them (60 ms window, `batch_size` documents) and writes vectors with one transaction per batch.
- Documents whose `embedding IS NULL` are backfilled automatically (`embedding.auto_backfill`, every 20 s, 2000 rows per round) or on demand from the console. Progress is exposed as `done / total` with atomic counters.
- The text that gets embedded is `title + first 6000 characters of content`.
- Query embedding uses `EmbedQuery`, which adds the model's query instruction when it has one; document embedding never does.

## Verification

Each model was checked against the reference Python implementation (`encode.py` shipped with the model, or `transformers` for the BERT pair), comparing token IDs and normalised vectors:

| Model | Token IDs | Cosine vs reference | Max abs diff |
|---|---|---|---|
| awaembedding-v1-flash | identical | 0.9999+ | ≤ 1.6e-3 |
| bge-small-zh-v1.5 | identical | 1.0000000 | 0.000000 |
| m3e-small | identical | 1.0000000 | 0.000000 |

The tiny drift on awa comes from F16 weights in `model.pt` versus F32 in the reference path; everything else is bit-comparable.

## Benchmarks

Single short paragraph, 32 cores, local inference, warm cache excluded:

| Model | Dim | Layers | Time per text |
|---|---|---|---|
| awaembedding-v1-flash | 256 | 8 | 37.8 ms |
| bge-small-zh-v1.5 | 512 | 4 | 49.4 ms |
| m3e-small | 512 | 4 | 50.2 ms |

Indexing runs on a background queue, so these numbers show up as throughput rather than latency: with `batch_size: 8` a single node embeds roughly 100–150 documents per second per thread group, well above the crawl rate.

## Choosing a model

- **Default / low-spec nodes / fastest queries** → `awaembedding-v1-flash`. 256 dims halve the BLOB size and the cosine cost.
- **Best Chinese semantic quality at small size** → `bge-small-zh-v1.5`, mind the query instruction (handled automatically).
- **Long or conversational text** → `m3e-small` with mean pooling.
- **Already have a vector service** (bge-m3, text-embedding-3, Qwen embeddings…) → keep the shared `openai` configuration and don't download anything.

Switching models invalidates existing vectors: dimensions differ, and even at the same dimension the spaces are incompatible. Clear `documents.embedding` and let the backfill run again, or use the console's **Backfill** action after switching.
