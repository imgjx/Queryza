package main

import (
	"bufio"
	"fmt"
	"log"
	"os"

	"queryza/internal/store"
)

// 首次启动的使用提示。
//
// 这里**不是**「同意才能用」的闸门：本软件按 MIT 许可发布，任何人有权利
// 直接使用、修改、分发，没有义务先同意一份由作者单方面拟定的文档。
// 所以这里的做法是——把作者对预期用途的立场打印出来，回车继续；不打断、
// 不拦截、不记录「同意」与否。非交互环境（systemd / Docker / CI）自动继续。
const usageNoticeBanner = `
────────────────────────────────────────────────────────────────
 使用提示（作者对预期用途的声明，不是许可条件）
────────────────────────────────────────────────────────────────
 本软件按 MIT 许可发布。使用、修改、分发不需要同意本提示，
 也不需要同意任何附加条款——LICENSE 是唯一有约束力的授权文本。

 下面只是作者写清楚「这个工具是为哪些用法做的」：

  1. 抓取由你发起、由你控制。抓哪些站点、抓多少、频率多高，
     是否违反目标站点的服务条款与当地法律，责任在部署者。
  2. 抓到的内容怎么用也由你决定。把他人作品整篇复制对外提供
     （镜像站、内容农场、绕过付费墙、抹除权利管理信息等）
     不是本项目的设计意图，由此产生的纠纷与作者无关。
  3. 建议让站方能识别你：自定义 UA 带可联系的标识，
     不要用代理或 UA 掩盖来源去绕过站点的访问控制决策。
  4. 软件按「现状」提供，不附带担保。

 完整说明：USAGE-POLICY.md 与 DISCLAIMER.md（随发行包分发）。
────────────────────────────────────────────────────────────────
`

// showUsageNotice 首次启动打印一次使用提示。
//
// skipNotice 来自命令行 -skip-notice：跳过等待，直接继续（等价于非交互环境）。
// 打印失败、写库失败都不会阻止启动——一条提示没有资格挡住一个 MIT 程序的运行。
func showUsageNotice(db *store.DB, skipNotice bool, nodeID string) {
	if n, ok := db.UsageNotice(); ok && n.Version == store.UsageNoticeVersion {
		return
	}
	fmt.Print(usageNoticeBanner)

	osUser := os.Getenv("USER")
	if osUser == "" {
		osUser = os.Getenv("LOGNAME")
	}
	rec := store.UsageNotice{Version: store.UsageNoticeVersion, Node: nodeID, OSUser: osUser}

	switch {
	case skipNotice:
		rec.Method = "flag"
		fmt.Println(" 已跳过等待（-skip-notice），继续启动。")
	case !isTTY(os.Stdin):
		rec.Method = "auto"
		fmt.Println(" 非交互环境，不等待输入，继续启动。")
	default:
		rec.Method = "enter"
		fmt.Print("\n 回车继续（想先读文档就 Ctrl+C 退出，读完再启动）：")
		// 只等一个回车，内容不解析：这里不需要任何人「表态」。
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		fmt.Println()
	}

	if err := db.SaveUsageNotice(rec); err != nil {
		log.Printf("使用提示已展示（记录未写入，不影响运行）: %v", err)
		return
	}
	log.Printf("使用提示已展示（v%s，方式=%s），继续启动", store.UsageNoticeVersion, rec.Method)
}

// isTTY 判断是否交互终端：字符设备且不是 /dev/null 之类的管道。
func isTTY(f *os.File) bool {
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}
