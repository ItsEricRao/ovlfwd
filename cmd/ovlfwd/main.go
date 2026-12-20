// ovlfwd：把某台节点上的端口发布到整个 overlay 网络（nftables DNAT），按实测延迟动态选路，带 TUI 管理界面。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/agent"
	"github.com/ItsEricRao/ovlfwd/internal/api"
	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/nft"
	"github.com/ItsEricRao/ovlfwd/internal/tui"
)

var version = "dev"

const usage = `用法：ovlfwd <命令> [-c /etc/ovlfwd/config.json]

  agent    常驻：探测延迟、选路、维护 nftables 的 ip ovlfwd 表、提供内网 API（systemd 里跑）
  tui      管理界面：看实时延迟矩阵，增删改要发布到全网的端口
  status   打印各节点的延迟和选路（不进界面）
  snapshot 把 TUI 的延迟矩阵和服务页各打印一帧（不进界面）
  rules    打印本机 agent 当前下发的 nftables 规则
  flush    删除本机的 ip ovlfwd 表（停用转发时用；agent 在跑的话会重新建）
  version  版本
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("c", "/etc/ovlfwd/config.json", "配置文件")
	fs.Parse(os.Args[2:])
	if cmd == "version" {
		fmt.Println(version)
		return
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "配置错误：", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	switch cmd {
	case "agent":
		log.SetFlags(0)
		// 退出时不删规则：agent 重启期间已有的转发照常工作
		err = agent.Run(ctx, cfg)
	case "tui":
		err = tui.Run(cfg)
	case "status":
		err = tui.PrintStatus(ctx, cfg, false)
	case "snapshot":
		err = tui.PrintStatus(ctx, cfg, true)
	case "rules":
		var n *config.Node
		if n = cfg.Node(cfg.Self); n == nil {
			err = fmt.Errorf("本机不在节点表里")
			break
		}
		var rs string
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		rs, err = api.NewClient(cfg, *n).Ruleset(cctx)
		cancel()
		fmt.Print(rs)
	case "flush":
		err = nft.Flush(ctx, cfg.Nft)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		os.Exit(1)
	}
}
