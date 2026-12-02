# 使用政策 / Usage Policy

> **这是作者对预期用途的声明，不是许可条件。**
>
> Queryza 按 [MIT 许可](LICENSE)发布。本文件**不改变、不附加、不限制** MIT 许可授予你的任何权利：
> 你可以不读它、不同意它，直接使用、修改、分发本软件，包括商业使用。
>
> 本文件若与 [LICENSE](LICENSE) 有任何冲突，一律以 LICENSE 为准。

---

## 1. 本文件是什么，不是什么

| | |
|---|---|
| **是** | 作者对自己写这个工具时**想解决什么问题**的说明，帮助使用者判断它适不适合自己的场景 |
| **是** | 作者对「哪些用法我不打算支持、也不认为符合本项目设计意图」的表态 |
| **是** | 一些工程上的建议（怎么标识自己、怎么少存内容），照做通常更省事、更少麻烦 |
| **不是** | 许可条件、附加条款、EULA，或任何形式的授权限制 |
| **不是** | 「同意才能用」的前提。使用本软件不需要任何人的同意，也不需要同意本文件 |
| **不是** | 法律意见。是否合法由使用者所在地法律与目标站点条款决定，跟本文件无关 |

换句话说：**LICENSE 决定你能做什么，法律决定你不能做什么，本文件只说明作者想让它做什么。**

## 2. 作者预期这个工具用来做什么

- 给自己有权的站点做站内搜索或站群检索（自有站点、已获授权的站点、公开许可的内容）；
- 企业内部资料、文档、知识库的检索；
- 学术研究、语料分析等有合法依据的场景；
- 学习搜索引擎实现（倒排索引、BM25、向量召回、分布式分片）。

这些场景的共同点：**抓取范围是清楚的，抓来的东西有人负责。**

## 3. 作者不打算支持的用法

以下用法作者不认为属于本项目的设计意图，**不为它们提供支持或背书**：

- 把抓到的整篇作品对外提供——镜像站、内容农场、聚合阅读、替代原站点；
- 绕过付费墙、登录墙、反爬技术措施去抓本无权访问的内容；
- 抹除抓取内容里的权利管理信息（署名、版权声明、来源水印）；
- 未经授权把抓取内容做成对外销售的语料库，或用于训练商用模型；
- 通过代理池、UA 伪装等手段规避站点的封禁、限流或访问控制决策；
- 批量收集个人信息（联系方式、证件、位置、生物特征）而没有合法性基础；
- 对目标站点制造拒绝服务性质的请求压力。

**注意这里的性质**：以上行为**不会**导致你的 MIT 许可失效——MIT 许可不会因为使用方式被作者收回。
但其中很多行为本身就可能违法或违约，**后果由实施并运营该实例的人承担**，与作者无关。
本软件提供代理池、UA 覆盖等参数，是为了适配测试、跨境访问、企业内网等场景，不构成对任何用法的许可或背书。

## 4. 与法律的关系

这一节讲的是**法律义务**，不是本文件给许可加的附加条件：

1. **robots.txt 不等于合法**。robots.txt 是站点对爬虫的技术性告知，不能替代著作权法、数据库权利、
   反不正当竞争、个人信息保护等法律要求，也不能替代你与站点之间的服务条款。
2. **站点说不，就是不**。站点返回 403、验证码、封禁，是明确的拒绝；本软件不会替你「想办法进去」，
   也建议你不要换 UA、挂代理硬闯——那通常既无效，也把小事变大事。
3. **最小必要**。只需要摘要就够的话，用默认的 `store_mode: auto`（站点 meta 摘要优先）或
   `snippet`（只存正文前缀），不必落全文。
4. **能联系上你**。自定义 UA 建议带可联系的标识，站点要找你的时候找得到，出事时也说得清。

## 5. 内容与移除

- 抓取内容的所有权与责任归使用者；作者不接触、不存储、不控制任何使用者实例的数据。
- 使用者应在自己的实例上提供联系方式，以便权利人提出移除请求，并在收到有效通知后及时删除相关索引。
- 作者无法代为删除第三方实例中的数据。若认为本项目**代码或文档本身**侵权，可通过仓库 Issue 提出。

## 6. 无担保

软件按「现状」（AS IS）提供，不附带任何明示或默示担保。作者不承担因使用本软件产生的任何责任。
这一条与 [LICENSE](LICENSE) 中的免责条款一致，[DISCLAIMER.md](DISCLAIMER.md) 是它的展开说明。

## 7. 关于本文件的效力

- 本文件**不授予**任何权利，也**不削减**任何权利；
- 违反本文件**不会**导致 MIT 许可终止，作者也不会据此要求你停止使用或删除副本——
  MIT 许可一旦授予，作者无权附加条件收回；
- 作者可能拒绝为特定用法提供支持、或在后续版本中不再优化某些场景，这是作者对**自己工作量**的安排，
  不是对你使用权的限制；
- 本文件随版本更新调整，最新版本以仓库中的本文件为准。更新后的版本同样不追溯改变已授予的许可。

---

## English Summary

**This is a statement of intended use, not a license condition.**

Queryza is released under the [MIT license](LICENSE). This document does not add to, subtract from, or
condition the rights MIT grants you. You do not have to read it, agree to it, or accept anything to use,
modify, or redistribute this software. Where this document and LICENSE differ, LICENSE governs.

**Intended use**: search over sites you own or are authorized to index, internal enterprise search,
research with a lawful basis, and learning how search engines work.

**Uses the author does not support or endorse**: republishing crawled works in full (mirror sites, content
farms, paywall circumvention), stripping rights-management information, unauthorized commercial corpora or
model training, evading a site's access-control decisions with proxies or UA spoofing, unlawful
personal-data harvesting, or generating denial-of-service-level request pressure.

None of the above terminates your MIT license — the author cannot revoke it. Those behaviors may, however,
violate the law or a site's terms, and **the person operating the instance is responsible for them**.

Honoring `robots.txt` is not a legal safe harbor; a site returning 403 is a clear "no". Prefer
`store_mode: auto` (site-declared meta summaries) or `snippet` when a summary is enough, and keep an
identifiable, contactable user agent.

The software is provided "AS IS", without warranty of any kind.
