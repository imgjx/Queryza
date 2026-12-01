# 使用条款 / Terms of Use

> 本条款与 [LICENSE](LICENSE)、[DISCLAIMER.md](DISCLAIMER.md) 共同构成使用 Queryza 的完整约定。
> 下载、安装、运行、修改或分发本项目，即视为已阅读并接受本条款。

---

## 1. 定义

- **本软件**：本仓库中的 Queryza 源代码、二进制、配置与文档。
- **使用者**：部署、运行或以任何方式使用本软件的自然人或组织。
- **目标站点**：被本软件访问、抓取的第三方网站。
- **抓取内容**：通过本软件获取的网页正文、标题、链接、元数据等。

## 2. 许可授予

在遵守 MIT 许可与本条款的前提下，你可以自由使用、修改、分发本软件，包括商业使用。分发时须保留版权声明与许可文本，并**一并附上本条款与免责声明**。

## 3. 禁止行为

以下行为**明确禁止**，无论是否在技术上可行：

### 3.1 侵权转载

不得使用本软件抓取、复制、存储、索引或传播受著作权保护的作品，超出法律允许的范围（如合理引用、法定许可、权利人授权）。包括但不限于：

- 将抓取到的整篇作品以「镜像站」「聚合阅读」「内容农场」等形式对外提供；
- 绕过或破坏付费墙、登录墙、反爬技术措施后抓取本无权访问的内容；
- 删除、篡改抓取内容中的权利管理信息（作者署名、版权声明、来源水印）；
- 将抓取内容用于训练商用模型、制作语料库对外销售，而未取得权利人授权。

### 3.2 规避站点意愿

不得：

- 修改或绕过本软件的 robots.txt 强制遵循逻辑（包括打补丁、劫持请求、替换解析器）；
- 无视站点声明的 `Crawl-delay` 或以更高频率冲击目标站点；
- 通过代理池、UA 伪装等手段规避站点的封禁、限流或访问控制决策。

> 说明：本软件保留代理池与 UA 覆盖能力，仅为满足测试、跨境访问、企业内网等正当场景，**默认关闭**。开启即意味着你确认该使用场景合法，并自行承担全部后果。

### 3.3 违反法律与第三方权利

不得将本软件用于：

- 违反目标站点服务条款、`robots.txt` 或所在地法律的行为；
- 批量收集个人信息（姓名、联系方式、身份证件、位置、生物特征等）而未取得合法性基础；
- 侵犯商业秘密、数据库权利，或实施不正当竞争；
- 构建针对个人的画像、跟踪、骚扰；
- 传播违法和不良信息，或规避内容监管。

### 3.4 损害公共利益

不得利用本软件对目标站点实施拒绝服务性质的请求压力，或干扰其正常运营。

## 4. 使用者的合规义务

使用者应当：

1. **事前评估**：确认抓取目的、范围、频率合法，必要时取得授权；
2. **尊重站点**：保持合理的抓取间隔，遵守 robots.txt 与 `Crawl-delay`；
3. **最小必要**：仅抓取实现目的所必需的内容；对敏感场景启用 `crawler.snippet_only` 只存摘要；
4. **可追溯**：保留默认的 `QueryzaBot` 标识与联系方式，便于站点联系；如站点要求，应能及时停止抓取；
5. **响应请求**：收到权利人或站点的停止/删除请求时，及时处理；
6. **留存记录**：按当地法律要求保留抓取与处理记录。

## 5. 内容责任与移除机制

1. 抓取内容的所有权与责任均归使用者，本项目作者不接触、不存储、不控制任何使用者实例的数据；
2. 使用者应在自己的实例上提供便捷的联系方式，以便权利人提出移除请求；
3. 使用者应在收到有效移除通知后，及时删除相关内容与索引；
4. 本项目作者无法代为删除第三方实例中的数据；针对本项目代码或文档本身的侵权主张，可通过仓库 Issue 提出。

## 6. 终止

**自动终止**：你违反本条款任一条款（尤其是第 3 条）时，本条款授予你的许可**立即自动终止**，无需另行通知。

**终止后果**：

1. 立即停止使用本软件的一切行为；
2. 删除你持有或控制的全部本软件副本（含修改版、衍生物、容器镜像、二进制）；
3. 停止对外提供基于本软件的任何服务；
4. 删除依本软件抓取且无权保留的内容与索引；
5. 已向其分发本软件的第三方，你应尽合理努力通知其停止使用。

**作者的附加措施**：对严重或反复违规的使用者，作者可公开说明情况、拒绝为其提供支持、或在后续版本中加入针对性的技术限制。终止不影响作者就已发生的侵权行为追究责任。

## 7. 免责与责任限制

见 [DISCLAIMER.md](DISCLAIMER.md)。本软件按「现状」提供，作者不承担任何担保与赔偿责任；使用者对使用行为承担全部责任，并应就因其使用导致的第三方索赔、行政处罚、损失对作者进行**补偿并使其免受损害**（indemnify and hold harmless）。

## 8. 适用法律与争议解决

本条款适用中华人民共和国法律（不含冲突规范）。因本条款产生的争议，双方应友好协商；协商不成的，提交作者所在地有管辖权的人民法院解决。

## 9. 条款更新

作者可随版本更新修订本条款，修订后的条款自发布之日起生效。若你不同意修订内容，应停止使用本软件；继续使用视为接受。

---

## English Summary

You may use, modify and distribute Queryza under the MIT license **provided you comply with these Terms**.

**Prohibited**, regardless of technical feasibility: reproducing or redistributing copyrighted works beyond legal limits (mirror sites, content farms, paywall circumvention, stripping rights-management info, unauthorized commercial corpus building); bypassing this software's mandatory `robots.txt` enforcement or a site's `Crawl-delay`; using proxy pools or UA spoofing to evade a site's access-control decisions; unlawful personal-data harvesting; or any use that violates applicable law or third-party rights.

**Compliance duties**: assess legality beforehand, keep reasonable request rates, honor `robots.txt` and `Crawl-delay`, collect only what is necessary (enable `crawler.snippet_only` where appropriate), keep the identifiable `QueryzaBot` user agent, and act on takedown requests.

**Termination is automatic** upon violation. You must then stop all use, delete all copies (including modified versions and containers), stop serving, and delete unlawfully retained content.

The software is provided "AS IS"; you indemnify the authors against third-party claims arising from your use. Governed by the laws of the People's Republic of China.
