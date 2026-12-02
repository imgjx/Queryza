# 免责声明 / Disclaimer

> 本文件说明作者的**责任范围**，是 [LICENSE](LICENSE) 中免责条款的展开，**不是许可条件**。
> Queryza 按 MIT 许可发布（见 [LICENSE](LICENSE)），使用本软件不需要同意本文件；不同意其中任何一条，
> 也不影响你依 MIT 许可使用、修改、分发本软件。
> 与「这个工具打算用来做什么」相关的说明见 [USAGE-POLICY.md](USAGE-POLICY.md)。
>
> This file explains the **scope of the authors' liability**; it expands the warranty disclaimer in
> [LICENSE](LICENSE) and is **not a license condition**. No acceptance is required to use this software.
> See [USAGE-POLICY.md](USAGE-POLICY.md) for the author's statement of intended use.

---

## 1. 软件按「现状」提供

Queryza 以 MIT 许可「按现状」（AS IS）提供，不附带任何明示或默示担保，包括但不限于适销性、特定用途适用性、不侵权，以及**抓取结果在合法性、准确性、完整性、时效性方面的任何担保**。

作者与贡献者不对使用或无法使用本软件造成的任何直接、间接、附带、特殊、惩罚性或后果性损失承担责任，包括但不限于利润损失、数据丢失、业务中断、第三方索赔、行政处罚。

## 2. 使用者的全部责任

部署、配置、运行本软件的人（下称「使用者」）**自行承担全部责任**，包括但不限于：

1. **抓取对象的选择**：抓哪些站点、抓多少、抓多深，由使用者决定；
2. **抓取行为的合规**：是否符合目标站点的服务条款、robots.txt、所在国家或地区的法律；
3. **抓取内容的处置**：存储、索引、展示、分发的方式与范围；
4. **第三方权利**：著作权、商标权、商业秘密、个人信息、数据库权利等；
5. **对目标站点的实际影响**：请求频率、带宽消耗、服务可用性。

软件提供参数（并发、间隔、代理、UA），是为了适配不同规模的合法用途，**不构成对任何特定使用方式的建议、许可或背书**。

## 3. 关于第三方内容

本软件是**索引工具**，不是内容提供者：

- 抓取到的网页内容著作权归原作者或原站点所有，Queryza 不主张任何权利；
- 检索结果以「标题 + 摘要 + 原文链接」形式呈现，目的是指向来源，**不替代原站点**；
- 仓库与作者**不附带、不分发任何抓取数据**；数据只存在于使用者自己的数据库中；
- 如使用者需要进一步降低复制与传播风险，可开启 `crawler.snippet_only`（只存标题与正文前缀，不落全文），或直接关闭抓取功能，只使用自建数据。

**权利人移除请求**：若你是权利人，认为某个由使用者部署的 Queryza 实例侵犯了你的权益，请直接联系该实例的运营者（本项目的作者无法访问、也无权删除他人实例中的数据）。若认为本项目文档或代码本身侵权，可通过仓库 Issue 提出，我们会在核实后处理。

## 4. robots.txt 与站点意愿

本软件**强制**遵循 robots.txt：不存在「关闭跟随」的开关，站点点名 `QueryzaBot` 的规则同样生效，站点声明的 `Crawl-delay` 优先于全局抓取间隔（取两者较大值）。

但请注意：**遵循 robots.txt 不等于合法**。robots.txt 只是站点对爬虫的技术性告知，不能替代著作权法、数据库权利、反不正当竞争、个人信息保护等法律要求，也不能替代你与站点之间的合同（服务条款）。使用者仍需自行判断并承担后果。

## 5. 无官方实例

本项目**不运营任何公开抓取服务或公开检索端点**。你在网上看到的任何 Queryza 实例，均由第三方自行部署，与本项目作者无关，作者不对其内容、行为或合规性负责。

## 6. 出口与地域合规

使用者应自行确保使用行为符合其所在地及目标站点所在地的法律法规。因违反当地法律导致的后果由使用者承担。

## 7. 声明变更

本声明可能随版本更新调整，最新版本以仓库中的本文件为准。调整不追溯改变 MIT 许可已授予你的权利。

---

## English Summary

Queryza is provided "AS IS", without warranty of any kind. **You are solely responsible** for what you crawl, how often you crawl it, how you store and display the results, and whether your use complies with the target site's terms, `robots.txt`, copyright and personal-data laws.

The software strictly honors `robots.txt` (there is no off switch) and lets the site's `Crawl-delay` override the global interval, but **honoring robots.txt is not a legal safe harbor**.

This project ships **no data** and runs **no public instance**. Copyright in crawled content remains with its owners; search results are pointers to the original sources. Enable `crawler.snippet_only` to store only a short prefix instead of full text.

The authors accept no liability for any damages or third-party claims arising from use of this software.
