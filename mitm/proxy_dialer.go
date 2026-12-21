package mitm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/naiba/proxyinabox/routing"
	xproxy "golang.org/x/net/proxy"
)

// ProxyConnectError 上游代理在 CONNECT 握手阶段返回的非 200 响应，
// 携带 StatusCode 以便上层区分 407（需要认证）等可识别的失败原因
type ProxyConnectError struct {
	StatusCode int
	Status     string
}

func (e *ProxyConnectError) Error() string {
	return fmt.Sprintf("proxy CONNECT returned %s", e.Status)
}

// httpConnectDialer 通过 HTTP CONNECT 方法建立 TCP 隧道
type httpConnectDialer struct {
	proxyAddr string
	forward   xproxy.Dialer
}

// Transport may finish dialing on another goroutine after cancellation.
// Keep clocks per attempt and snapshot them before scheduling any feedback.
type dialTiming struct {
	tcp, handshake atomic.Int64
}

func (t *dialTiming) result(started time.Time) routing.Result {
	return routing.Result{Started: started, TCP: time.Duration(t.tcp.Load()), Handshake: time.Duration(t.handshake.Load())}
}

func (t *dialTiming) connect(ctx context.Context, network, addr string, timeout time.Duration) (net.Conn, error) {
	started := time.Now()
	conn, err := dialProxyTCP(ctx, network, addr, timeout)
	if err == nil {
		t.tcp.Store(max(1, int64(time.Since(started))))
	}
	return conn, err
}

// deadlineDialer bounds the connection to an upstream proxy and leaves a
// deadline installed for the proxy protocol handshake. Callers clear it only
// after CONNECT/SOCKS negotiation has completed successfully.
type deadlineDialer struct {
	ctx                              context.Context
	connectTimeout, handshakeTimeout time.Duration
	stop                             func() bool
	timing                           *dialTiming
	handshakeStart                   time.Time
}

func dialProxyTCP(ctx context.Context, network, addr string, timeout time.Duration) (net.Conn, error) {
	dialer := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, &proxyTCPError{cause: err}
	}
	return conn, nil
}

func (d *deadlineDialer) Dial(network, addr string) (net.Conn, error) {
	conn, err := d.timing.connect(d.ctx, network, addr, d.connectTimeout)
	if err != nil {
		return nil, err
	}
	d.handshakeStart = time.Now()
	if err := conn.SetDeadline(time.Now().Add(d.handshakeTimeout)); err != nil {
		conn.Close()
		return nil, err
	}
	// x/net's legacy Dial path has no cancellation during negotiation.
	d.stop = context.AfterFunc(d.ctx, func() { conn.Close() })
	return conn, nil
}

func (m *MITM) dialTunnel(ctx context.Context, p *url.URL, network, target string) (net.Conn, error) {
	return m.dialTunnelTimed(ctx, p, network, target, &dialTiming{})
}

func (m *MITM) dialTunnelTimed(ctx context.Context, p *url.URL, network, target string, timing *dialTiming) (net.Conn, error) {
	forward := &deadlineDialer{ctx: ctx, connectTimeout: m.upstreamConnectTimeout(), handshakeTimeout: m.upstreamHandshakeTimeout(), timing: timing}
	dialer, err := xproxy.FromURL(p, forward)
	if err != nil {
		return nil, err
	}
	if socks, ok := dialer.(*socks4Dialer); ok {
		socks.ctx = ctx
	}
	conn, err := dialer.Dial(network, target)
	if !forward.handshakeStart.IsZero() {
		timing.handshake.Store(int64(time.Since(forward.handshakeStart)))
	}
	if forward.stop != nil {
		forward.stop()
	}
	if ctx.Err() != nil {
		if conn != nil {
			conn.Close()
		}
		return nil, ctx.Err()
	}
	if err != nil {
		// SOCKS5 destination failures are untyped in x/net. Do not trip a
		// global endpoint circuit for a negative destination reply.
		if p.Scheme == "socks5" || p.Scheme == "socks5h" {
			var tcp *proxyTCPError
			var ne net.Error
			transportFailure := errors.As(err, &tcp) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || (errors.As(err, &ne) && ne.Timeout())
			if !transportFailure {
				return nil, fmt.Errorf("%w: %w", errTargetRejected, err)
			}
		}
		return nil, fmt.Errorf("%w: %w", errProxyHandshake, err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (d *httpConnectDialer) Dial(network, addr string) (net.Conn, error) {
	conn, err := d.forward.Dial("tcp", d.proxyAddr)
	if err != nil {
		return nil, err
	}

	connectReq := &http.Request{
		Method: "CONNECT",
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: make(http.Header),
	}
	if err := connectReq.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, connectReq)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != 200 {
		conn.Close()
		return nil, &ProxyConnectError{StatusCode: resp.StatusCode, Status: resp.Status}
	}

	return conn, nil
}

// socks4Dialer 实现 SOCKS4 协议拨号
// BUG-FIX: golang.org/x/net/proxy 只内置 SOCKS5 支持，socks4:// scheme 未注册会
// 导致 "unknown scheme: socks4" 错误，所有 SOCKS4 代理验证必然失败
type socks4Dialer struct {
	ctx       context.Context
	proxyAddr string
	forward   xproxy.Dialer
}

func (d *socks4Dialer) Dial(network, addr string) (net.Conn, error) {
	conn, err := d.forward.Dial("tcp", d.proxyAddr)
	if err != nil {
		return nil, err
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		conn.Close()
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		conn.Close()
		return nil, fmt.Errorf("%w: socks4: invalid port %q", errTargetRejected, portStr)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		ctx := d.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil || len(ips) == 0 {
			conn.Close()
			return nil, fmt.Errorf("%w: socks4 cannot resolve %s: %v", errTargetRejected, host, err)
		}
		ip = ips[0]
	}
	ip4 := ip.To4()
	if ip4 == nil {
		conn.Close()
		return nil, fmt.Errorf("%w: socks4: IPv6 not supported, got %s", errTargetRejected, ip)
	}

	// SOCKS4 请求: VER(1) CMD(1) DSTPORT(2) DSTIP(4) USERID(variable) NULL(1)
	req := []byte{
		0x04,                        // SOCKS version 4
		0x01,                        // CONNECT command
		byte(port >> 8), byte(port), // destination port (big-endian)
		ip4[0], ip4[1], ip4[2], ip4[3], // destination IP
		0x00, // empty user ID, null terminator
	}
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}

	// SOCKS4 响应: VN(1) CD(1) DSTPORT(2) DSTIP(4) — 共 8 字节
	var resp [8]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		conn.Close()
		return nil, err
	}

	// CD: 0x5A (90) = granted
	if resp[0] != 0 {
		conn.Close()
		return nil, fmt.Errorf("invalid SOCKS4 response version: %d", resp[0])
	}
	if resp[1] != 0x5A {
		conn.Close()
		return nil, fmt.Errorf("%w: socks4 code=0x%02X", errTargetRejected, resp[1])
	}

	return conn, nil
}

func init() {
	// 注册 HTTP CONNECT dialer，使 x/net/proxy.FromURL 能处理 http:// 代理
	// 注册后 FromURL 自动根据 scheme 选择 SOCKS5 或 HTTP CONNECT
	xproxy.RegisterDialerType("http", func(u *url.URL, forward xproxy.Dialer) (xproxy.Dialer, error) {
		return &httpConnectDialer{
			proxyAddr: u.Host,
			forward:   forward,
		}, nil
	})
	xproxy.RegisterDialerType("https", func(u *url.URL, forward xproxy.Dialer) (xproxy.Dialer, error) {
		return &httpConnectDialer{
			proxyAddr: u.Host,
			forward:   forward,
		}, nil
	})
	xproxy.RegisterDialerType("socks4", func(u *url.URL, forward xproxy.Dialer) (xproxy.Dialer, error) {
		return &socks4Dialer{
			proxyAddr: u.Host,
			forward:   forward,
		}, nil
	})
}
