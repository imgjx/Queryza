package main

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"strings"

	"queryza/internal/store"
)

// 合规协议闸门：首次初始化必须明确同意才允许启动。
//
// 为什么不是点个按钮、勾个复选框：这类「一直点下一步」的确认没有记忆点。
// 要求手打「我同意」，是让操作者对「抓什么、抓多少、抓到的内容怎么用、责任在谁」
// 这几件事至少过一遍脑。确认结果连同版本号落库，后续启动不再重复问，
// 条款版本一变（store.TermsVersion）会重新要求确认。
const agreeWord = "我同意"

const consentBanner = `
────────────────────────────────────────────────────────────────
 合规确认（首次初始化需要，只需一次）
────────────────────────────────────────────────────────────────
 本软件只提供抓取与检索的能力，不提供任何数据、不运营任何实例。
 启用即表示你确认并承担以下几点：

  1. 抓取行为由你发起、由你控制。抓哪些站点、抓多少、频率多高，
     以及是否符合目标站点的服务条款与当地法律，全部由你负责。
  2. 抓到的内容怎么用也由你负责。用本软件把他人作品复制传播
     （镜像站、内容农场、绕过付费墙、抹除权利管理信息等）是被
     条款明确禁止的，由此产生的侵权、行政处罚或纠纷与作者无关。
  3. 你必须让站方能识别你：自定义 UA 应带可联系的标识，
     不得用代理或 UA 掩盖来源去绕过站点的访问控制决策。
  4. 软件按「现状」提供，不附带任何担保；出现任何后果，
     由部署与运营该实例的一方承担。

 完整条款见 TERMS.md 与 DISCLAIMER.md（随发行包一起分发）。
────────────────────────────────────────────────────────────────
`

// ensureTermsConsent 首次运行时要求确认；已确认过则直接放行。
// stdin 不是终端（systemd / docker / 管道）时无法交互，必须显式传 -accept-terms。
func ensureTermsConsent(db *store.DB, acceptFlag bool, nodeID string) error {
	if c, ok := db.TermsConsent(); ok && c.Version == store.TermsVersion {
		log.Printf("合规协议已确认（v%s，%s，方式=%s，节点=%s）", c.Version, c.At, c.Method, c.Node)
		return nil
	}

	osUser := os.Getenv("USER")
	if osUser == "" {
		osUser = os.Getenv("LOGNAME")
	}
	rec := store.Consent{Version: store.TermsVersion, Node: nodeID, OSUser: osUser}

	if acceptFlag {
		rec.Method = "flag"
		if err := db.SaveTermsConsent(rec); err != nil {
			return err
		}
		log.Printf("合规协议已确认（v%s，方式=命令行 -accept-terms）", store.TermsVersion)
		return nil
	}

	if !isTTY(os.Stdin) {
		return fmt.Errorf("首次初始化需要确认合规协议，但当前不是交互终端。\n"+
			"  方式一：在终端里启动，按提示输入「%s」\n"+
			"  方式二：启动时加 -accept-terms（表示你已在 TERMS.md 上确认过）", agreeWord)
	}

	fmt.Print(consentBanner)
	fmt.Printf(" 条款版本 v%s。若你接受以上全部内容，请输入「%s」四个字后回车：\n> ", store.TermsVersion, agreeWord)

	sc := bufio.NewScanner(os.Stdin)
	for i := 0; i < 3; i++ {
		if !sc.Scan() {
			break
		}
		got := strings.TrimSpace(sc.Text())
		got = strings.Trim(got, "「」\"'“”　 ")
		if got == agreeWord {
			rec.Method = "typed"
			if err := db.SaveTermsConsent(rec); err != nil {
				return err
			}
			log.Printf("合规协议已确认（v%s，方式=手打确认），开始启动", store.TermsVersion)
			return nil
		}
		if i < 2 {
			fmt.Printf("未识别（收到 %q）。请输入「%s」四个字：\n> ", got, agreeWord)
		}
	}
	return fmt.Errorf("未确认合规协议，已退出。不同意条款请不要使用本软件")
}

// isTTY 判断是否交互终端：字符设备且不是 /dev/null 之类的管道。
func isTTY(f *os.File) bool {
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}
