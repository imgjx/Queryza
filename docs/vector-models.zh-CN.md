# 向量模型

Queryza 用两种 Provider 之一把文档转成向量，向量以 `BLOB` 存在文档行旁边，检索时把 BM25 与余弦相似度融合。本页说明内置模型、下载机制、节点级配置与实测数据。

[English](vector-models.md) | 简体中文

---

## 内置模型

模型目录固定且有序，第一个是默认模型。

| # | 模型 ID | 展示名 | 维度 | 池化 | 体积 | 语言 | 开源地址 |
|---|---|---|---|---|---|---|---|
| 1 | `awaembedding-v1-flash` | awaembedding-v1-flash | 256 | mean | 48 MB | 中文 | <https://huggingface.co/imgjx/awaembedding-v1-flash> |
| 2 | `bge-zh-small` | bge-small-zh-v1.5 | 512 | cls | 95 MB | 中 / 英 | <https://huggingface.co/BAAI/bge-small-zh-v1.5> |
| 3 | `bge-zh-base` | bge-base-zh-v1.5 | 768 | cls | 400 MB | 中 / 英 | <https://huggingface.co/BAAI/bge-base-zh-v1.5> |
| 4 | `m3e` | m3e-small | 512 | mean | 100 MB | 中文 | <https://huggingface.co/moka-ai/m3e-small> |
| 5 | `m3e-base` | m3e-base | 768 | mean | 400 MB | 中文 | <https://huggingface.co/moka-ai/m3e-base> |

### 1. awaembedding-v1-flash

12M 参数、256 维，CPU 上最快，本地部署的默认选择。

- 开源地址：<https://huggingface.co/imgjx/awaembedding-v1-flash>
- 结构：Pre-LN 双向 Transformer、融合 QKV、masked mean 池化、线性 head + 去均值 + whitening。
- 规模：8 层、隐层 256、8 头、FFN 1664、词表 10,992（BPE）、最长 384 token。
- 语言：**中文优先**。tokenizer 与训练数据让它带有一定多语言能力，但模型卡明确说明非中文效果**明显偏弱**，不要依赖。
- 权重：`model.pt`（PyTorch pickle），由自研读取器解析，运行时不需要 `torch`。
- 分词：byte-level BPE（`tokenizer.json`），GPT-2 风格。
- 32 核机器上单条短文本约 38 ms；256 维意味着向量存储只有 768 维模型的三分之一。

### 2. bge-small-zh-v1.5

- 开源地址：<https://huggingface.co/BAAI/bge-small-zh-v1.5>
- 结构：BERT，4 层，CLS 池化，post-LN。
- 分词：WordPiece + `BertNormalizer`。
- 自带查询指令（`为这个句子生成表示以用于检索相关文章：`），Queryza **只在 `EmbedQuery` 时添加**，文档侧不加——这是 BGE 系列的推荐用法。
- 中文通用语义强，512 维。

### 3. bge-base-zh-v1.5

- 开源地址：<https://huggingface.co/BAAI/bge-base-zh-v1.5>
- 结构：BERT，12 层，768 维，CLS 池化；查询指令与 bge-small 相同。
- 长中文文本的召回明显好于 small，代价是内存约 4 倍、单条编码更慢。

### 4. m3e-small

- 开源地址：<https://huggingface.co/moka-ai/m3e-small>
- 结构：BERT（`chinese_roberta_L-4_H-512`），4 层，均值池化。
- 长句、口语化文本比 CLS 池化更稳；512 维。
- 无查询指令。

### 5. m3e-base

- 开源地址：<https://huggingface.co/moka-ai/m3e-base>
- 结构：BERT，12 层，768 维，均值池化；无查询指令。
- 长文档语义更丰富；与 m3e-small 一样存在各向异性，固定阈值需要重新标定。

## 部署形态

### 本地部署（`provider: local`）

纯 Go 推理。二进制里包含：

- pickle 解释器，直接读 PyTorch `.pt` / `.bin` state dict（含 `BINPERSID` 外部 storage 与 stride 视图）；
- safetensors 解析；
- 两套分词器（byte-level BPE 与 WordPiece + `BertNormalizer`），支持 `added_tokens` 与 `TemplateProcessing`；
- Transformer 前向（attention、LayerNorm、GELU FFN），矩阵乘按行/按输出维度并行，attention 按 head 并行。

推理**不依赖** Python、ONNX Runtime、libtorch 或 CGO。一个模型就是一个目录：

```
data/models/awaembedding-v1-flash/
├── model.pt
├── tokenizer.json
├── README.md
└── manifest.json      # 下载成功后写入
```

#### 下载与镜像选择

`embedding.endpoint` 控制文件来源：

| 取值 | 行为 |
|---|---|
| `auto`（默认） | 先探测 Hugging Face 官方（2.5s 超时），失败则用 `hf-mirror.com`（4s）。判断结果缓存 10 分钟。 |
| `official` | 始终走 `huggingface.co` |
| `mirror` | 始终走 `hf-mirror.com` |

下载中途失败会自动换源重试；文件先写 `<name>.part`，完成后改名，中断不会留下半残模型。模型规格里列出的每个文件都会下载——权重、tokenizer、config、pooling 配置。

`embedding.auto_download: true` 让节点启动时自动补齐缺失模型。后台在「向量模型 → 配置」里选好模型、勾选「缺失时自动下载」即可，页面会显示逐文件进度条。

#### 线程

`embedding.threads`（0 = `GOMAXPROCS`）。矩阵乘按行或按输出维度切分，attention 按 head 切分。32 核机器上 8 线程通常是甜点，再高会卡在内存带宽上。

### 量化

量化在**节点部署时选择**（节点独立配置里的 `quantize`）——系统共用配置只承载 OpenAI 兼容接口，不含量化。三档：

| 档位 | 权重内存 | 相对 fp32 余弦 | 适用场景 |
|---|---|---|---|
| `int8`（默认） | 约 1/4 | > 0.9998 | 绝大多数部署 |
| `int4` | 约 1/5 | 0.96–0.99 | 小内存机器、单机多模型 |
| `off` | 4 倍于 int8 | 完全一致 | 精度优先 |

`int8` 的顺序是：

1. 模型仓库自带量化权重（`model.int8.safetensors` 与配套 `.scale` 张量）时，先套用；
2. 剩下的在节点加载时本地量化——对称量化，**每 64 个元素一块**（每块 `scale = max|x| / 127`），768 维模型的余弦误差也在 0.02% 以内。

`int4` 一律本地转换：对称量化，**每 32 个元素一块**（`scale = max|x| / 7`），两个值打包进一个字节。实测相对 fp32 的余弦：awa 0.978、bge-small 0.967、m3e 0.989——召回够用，精排会看出差距。

只有元素数超过 1.6 万的二维矩阵会被量化；词向量与 whitening 矩阵保持 fp32——它们是按行直读，不走矩阵乘内核。

推理时每层在矩阵乘之前还原到一个复用缓冲，稳态内存是「一层 + int8 权重」，额外开销只有这次还原，实测 **延迟 +8–20%**：

| 模型 | 维度 | fp32 | int8 | cos(fp32, int8) |
|---|---|---|---|---|
| awaembedding-v1-flash | 256 | 24.9 ms | 30.6 ms | 0.99991 |
| bge-small-zh-v1.5 | 512 | 42.4 ms | 48.8 ms | 0.99981 |
| bge-base-zh-v1.5 | 768 | 233 ms | 262 ms | 0.99987 |
| m3e-small | 512 | 42.9 ms | 49.9 ms | 0.99993 |

维度在不同档位之间不会变，但不同设置的向量在边际上不可直接比较，切换后建议重新补齐。

### OpenAI 兼容（`provider: openai`）

任何提供 `POST /v1/embeddings` 的服务：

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

请求按批发送（`input` 数组），响应按 `index` 回填，服务端乱序返回也不会错位。

## 共用与节点独立配置

全局 `embedding` 段就是**共用**配置——通常是各节点都能访问的 OpenAI 兼容服务。

节点要么继承，要么带自己的段：

| 节点段 | 含义 |
|---|---|
| 不存在（`null`） | 继承全局，即「共用」 |
| 存在 | 节点独立配置，逐字段覆盖；未写字段仍继承 |

解析在 `config.EmbeddingFrom(base, override)` 里完成，两条路径产出同一个结构体，后续代码不需要分支。

**只有节点独立配置才能设 `provider: local`。** 本地推理需要那台机器的模型文件和 CPU，共用配置里指向 `local` 对其他节点没有意义。所以后台节点配置弹窗里有 `继承全局 / 本节点独立` 开关，`local` 选项只出现在独立分支里。

```yaml
embedding:                     # 共用
  enabled: true
  provider: openai
  base_url: "https://api.openai.com/v1"
  model: "text-embedding-3-small"
  dim: 1536

nodes:
  node-2:
    embedding:                 # 这个节点跑自己的模型
      provider: local
      model: awaembedding-v1-flash
      models_dir: data/models
      endpoint: auto
      auto_download: true
      threads: 8
      auto_backfill: true
```

子节点在**心跳响应**里同时拿到全局配置和自己的 override，不需要读主节点数据库。主节点每隔几秒比对配置文件，向量指纹变化就重新加载。

### 热切换

`embedding.Manager` 用一个代际号管着当前 Provider。改配置时：

1. 代际号 +1；
2. 后台构建新 Provider（下载并加载本地模型可能要几秒）；
3. 原子替换，进行中的请求继续走旧 Provider。

模型下载期间旧 Provider 正常服务，检索接口不会因为切模型而阻塞。状态以 `state / provider / model / dim / threads / progress` 的形式出现在后台心跳上报里。

## 向量化流水线

- 文档入库/更新后进入 `embedQ` 通道，worker 攒批（60ms 窗口、`batch_size` 篇）后一批一个事务写回向量。
- `embedding IS NULL` 的文档自动补齐（`embedding.auto_backfill`，每 20s 一轮、每轮 2000 篇），后台也能手动触发。进度用原子计数器暴露为 `done / total`。
- 参与向量化的文本是「标题 + 正文前 6000 字」。
- 查询侧走 `EmbedQuery`，模型带查询指令时自动添加；文档侧从不添加。

## 精度验证

每个模型都和参考 Python 实现（模型自带的 `encode.py`，BERT 系用 `transformers`）对比过 token id 与归一化向量：

| 模型 | token id | 与参考的余弦 | 最大绝对误差 |
|---|---|---|---|
| awaembedding-v1-flash | 完全一致 | 0.9999+ | ≤ 1.6e-3 |
| bge-small-zh-v1.5 | 完全一致 | 1.0000000 | 0.000000 |
| m3e-small | 完全一致 | 1.0000000 | 0.000000 |

awa 的微小偏差来自 `model.pt` 里的 F16 权重与参考路径的 F32 计算，其余是逐位一致。

## 性能

单条短文本、32 核、本地推理（不含缓存命中）：

| 模型 | 维度 | 层数 | 单条耗时 |
|---|---|---|---|
| awaembedding-v1-flash | 256 | 8 | 37.8 ms |
| bge-small-zh-v1.5 | 512 | 4 | 49.4 ms |
| m3e-small | 512 | 4 | 50.2 ms |

向量化跑在后台队列上，所以这些数字表现为吞吐而不是接口延迟：`batch_size: 8` 时单节点每组线程每秒约 100–150 篇，远高于抓取速率。

## 怎么选

- **默认 / 低配机器 / 查询要最快** → `awaembedding-v1-flash`。256 维让 BLOB 与余弦计算都减半。
- **小体积下中文语义最好** → `bge-small-zh-v1.5`，注意查询指令（已自动处理）。
- **长句、口语化文本** → `m3e-small`，均值池化。
- **已有向量服务**（bge-m3、text-embedding-3、Qwen embedding 等）→ 保持共用的 `openai` 配置，什么都不用下载。

换模型会让已有向量失效：维度不同，即便维度相同向量空间也不兼容。切换后清空 `documents.embedding` 再跑一次补齐，或直接用后台的「补齐」按钮。
