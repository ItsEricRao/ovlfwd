package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

// PROXY 协议（服务的 proxy_protocol 打开时）：
//
// nftables 只能改地址，没法把用户的真实 IP 告诉后端。所以这类服务在入口节点上改由 ovlfwd 用户态转发：
// 用户来的连接（来源不是其他节点）被重定向到本机 ProxyPort，ovlfwd 读出重定向前的目的端口，找到服务，
// 连到下一跳（和 nftables 转发选的是同一条路），先写一个 PROXY v2 头（用户的 IP:端口 → 入口的 IP:端口），
// 再双向转发（Linux 上 io.Copy 在两个 TCP 连接之间走 splice，数据不经过用户态缓冲）。
// 中转节点和所在节点收到的是其他节点转来的连接，头已经在数据里了，照旧走 nftables。
//
// 后端要打开 PROXY 协议支持（Paper：config/paper-global.yml 里 proxies.proxy-protocol: true；
// Velocity：haproxy-protocol = true）。打开以后后端只认带头的连接，所有用户都得经入口进来。

var ppSig = []byte("\r\n\r\n\x00\r\nQUIT\n")

// proxyV2Header 生成 IPv4 TCP 的 PROXY v2 头（28 字节）。
func proxyV2Header(src, dst netip.AddrPort) []byte {
	b := make([]byte, 0, 28)
	b = append(b, ppSig...)
	b = append(b, 0x21, 0x11, 0, 12) // v2 + PROXY 命令；TCP over IPv4；地址部分 12 字节
	s4, d4 := src.Addr().Unmap().As4(), dst.Addr().Unmap().As4()
	b = append(b, s4[:]...)
	b = append(b, d4[:]...)
	b = binary.BigEndian.AppendUint16(b, src.Port())
	b = binary.BigEndian.AppendUint16(b, dst.Port())
	return b
}

const soOriginalDst = 80 // linux/netfilter_ipv4.h

// originalDst 取被 nftables redirect 之前的目的地址（conntrack 记着）。
func originalDst(c *net.TCPConn) (netip.AddrPort, error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var sa [16]byte // struct sockaddr_in
	var serr error
	err = rc.Control(func(fd uintptr) {
		l := uint32(len(sa))
		_, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.SOL_IP, soOriginalDst,
			uintptr(unsafe.Pointer(&sa[0])), uintptr(unsafe.Pointer(&l)), 0)
		if e != 0 {
			serr = e
		}
	})
	if err == nil {
		err = serr
	}
	if err != nil {
		return netip.AddrPort{}, err
	}
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(sa[4:8])), binary.BigEndian.Uint16(sa[2:4])), nil
}

// proxyUpstream：端口 port 的 PROXY 服务从本机应该连到哪里。
func (a *Agent) proxyUpstream(port uint16) (string, netip.AddrPort, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	self := a.cfg.Self
	for _, s := range a.doc.Services {
		if s.Disabled || !s.ProxyProtocol || s.Port != int(port) {
			continue
		}
		if sn := a.cfg.Node(self); sn.IsLeaf() { // 专线入口：经专线连到上游，用分到的专线端口
			if !services.NeedsTunnel(s, self) {
				continue
			}
			q := s.TunnelPorts[self]
			ea, ok := a.addrs[config.EntryKey(self)]
			switch {
			case q == 0:
				return s.Name, netip.AddrPort{}, fmt.Errorf("%s 还没分到专线端口", s.Name)
			case !ok:
				return s.Name, netip.AddrPort{}, fmt.Errorf("专线入口 %s 还没解析出来", sn.Tunnel.Entry)
			}
			return s.Name, netip.AddrPortFrom(ea, uint16(q)), nil
		}
		if s.Owner == self { // 所在节点自己当入口：直接连目标
			if t, _ := s.TargetAddr(); t.IsValid() {
				return s.Name, t, nil
			}
			if ad, ok := a.addrs[self]; ok {
				return s.Name, netip.AddrPortFrom(ad, port), nil
			}
			return s.Name, netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port), nil
		}
		if !s.IsEntry(self) {
			continue
		}
		hop := s.Owner
		if v := a.nextHop[s.Owner]; v != "" {
			hop = v
		}
		ad, ok := a.addrs[hop]
		if !ok {
			return s.Name, netip.AddrPort{}, fmt.Errorf("%s 的地址还没解析出来", hop)
		}
		return s.Name, netip.AddrPortFrom(ad, port), nil
	}
	return "", netip.AddrPort{}, fmt.Errorf("本机没有端口 %d 的 PROXY 服务", port)
}

func (a *Agent) runProxy(ctx context.Context) {
	addr := fmt.Sprintf("0.0.0.0:%d", a.cfg.ProxyPort)
	var ln net.Listener
	for {
		var err error
		if ln, err = net.Listen("tcp4", addr); err == nil {
			break
		}
		a.logf("PROXY 转发监听 %s 失败，30 秒后重试：%v", addr, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go a.serveProxied(ctx, c.(*net.TCPConn), originalDst)
	}
}

func (a *Agent) serveProxied(ctx context.Context, c *net.TCPConn, orig func(*net.TCPConn) (netip.AddrPort, error)) {
	defer c.Close()
	dst, err := orig(c)
	if err != nil || int(dst.Port()) == a.cfg.ProxyPort {
		return // 不是经 nftables 重定向来的（直接连 ProxyPort 的一律断开）
	}
	src := c.RemoteAddr().(*net.TCPAddr).AddrPort()
	name, up, err := a.proxyUpstream(dst.Port())
	if err != nil {
		a.proxyErr(name, err)
		return
	}
	d := net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	uc, err := d.DialContext(ctx, "tcp4", up.String())
	if err != nil {
		a.proxyErr(name, fmt.Errorf("连 %s 失败：%v", up, err))
		return
	}
	u := uc.(*net.TCPConn)
	defer u.Close()
	if _, err := u.Write(proxyV2Header(src, dst)); err != nil {
		return
	}
	a.countProxy(name, 1)
	defer a.countProxy(name, -1)
	splice(c, u)
}

// splice 双向转发。一边正常结束（EOF）就把另一边写端关掉，让对方也能收尾；出错就两边都断开。
func splice(x, y *net.TCPConn) {
	var wg sync.WaitGroup
	cp := func(dst, src *net.TCPConn) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err != nil {
			x.Close()
			y.Close()
			return
		}
		dst.CloseWrite()
	}
	wg.Add(2)
	go cp(x, y)
	go cp(y, x)
	wg.Wait()
}

func (a *Agent) countProxy(name string, d int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pconns == nil {
		a.pconns = map[string]int64{}
	}
	a.pconns[name] += d
	if a.pconns[name] <= 0 {
		delete(a.pconns, name)
	}
}

// proxyErr 记日志，同一个服务 30 秒内只记一次（端口扫描或后端挂了时不刷屏）。
func (a *Agent) proxyErr(name string, err error) {
	a.mu.Lock()
	if a.perrAt == nil {
		a.perrAt = map[string]time.Time{}
	}
	now := time.Now()
	skip := now.Sub(a.perrAt[name]) < 30*time.Second
	if !skip {
		a.perrAt[name] = now
	}
	a.mu.Unlock()
	if !skip {
		if name == "" {
			name = "PROXY 转发"
		}
		a.logf("%s：%v", name, err)
	}
}
