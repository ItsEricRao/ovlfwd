package agent

import (
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 需要在独立的网络命名空间里以 root 跑（本机用 unshare -rn）：OVL_NETNS_TEST=1
func TestOriginalDstNetns(t *testing.T) {
	if os.Getenv("OVL_NETNS_TEST") != "1" {
		t.Skip("只在 unshare -rn 里跑")
	}
	rules := "table ip t {\n\tchain out {\n\t\ttype nat hook output priority dstnat; policy accept;\n\t\ttcp dport 25565 redirect to :7781\n\t}\n}\n"
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nft：%v %s", err, out)
	}
	ln, err := net.Listen("tcp4", "0.0.0.0:7781")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go net.Dial("tcp4", "127.0.0.1:25565")
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d, err := originalDst(c.(*net.TCPConn))
	if err != nil || d.String() != "127.0.0.1:25565" {
		t.Fatalf("原始目的地址应为 127.0.0.1:25565，得到 %s %v", d, err)
	}
	if !strings.HasSuffix(c.LocalAddr().String(), ":7781") {
		t.Fatalf("本地地址应是重定向后的 7781：%s", c.LocalAddr())
	}
	t.Logf("重定向后本地 %s，原始目的 %s", c.LocalAddr(), d)
}
