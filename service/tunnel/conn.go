package tunnel

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// 单个公开连接的处理：
//   - 中继发来 open(conn, sni, peer) + 二进制帧（TLS ClientHello 起）
//   - 用共享的隧道 TLS 配置在本地 tls.Server 终结 TLS（ALPN: h2 / http/1.1）
//   - 握手完成后把 *tls.Conn 交给会话内的 http.Server，由 ReverseProxy 转发到本机 Web 服务
//
// 每个连接有独立的入站缓冲；超过 8MiB 视为对端停滞，直接 reset（协议要求）。

const (
	tlsHandshakeTimeout = 10 * time.Second
	upstreamDialTimeout = 10 * time.Second
	stalledChannelBytes = 8 * 1024 * 1024
)

type channel struct {
	sess    *session
	conn    uint32
	route   string
	sni     string
	peer    string
	tlsConf *tls.Config

	ctx    context.Context
	cancel context.CancelFunc

	mu            sync.Mutex
	cond          *sync.Cond
	inbound       [][]byte
	inboundBytes  int
	inboundEOF    bool
	closed        bool
	readDeadline  time.Time
	deadlineTimer *time.Timer

	doneOnce         sync.Once
	tlsConn          *tls.Conn
	endSent          bool
	done             chan struct{} // channel 完全结束时关闭
	adapterClosed    chan struct{} // TLS 传输层被关闭时关闭（http.Server 关闭连接触发）
	adapterCloseOnce sync.Once
}

func newChannel(sess *session, conn uint32, route, sni, peer string, tlsConf *tls.Config) *channel {
	ctx, cancel := context.WithCancel(sess.ctx)
	c := &channel{
		sess:          sess,
		conn:          conn,
		route:         route,
		sni:           sni,
		peer:          peer,
		tlsConf:       tlsConf,
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		adapterClosed: make(chan struct{}),
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// run 完成 TLS 握手后交给隧道内 HTTP 服务处理，直到连接关闭（中继 reset 或 HTTP 服务关闭）。
// 由 session.openChannel 在新的 goroutine 中启动。
func (c *channel) run() {
	adapter := &connAdapter{ch: c}
	tlsConn := tls.Server(adapter, c.tlsConf)
	handCtx, cancelHand := context.WithTimeout(c.ctx, tlsHandshakeTimeout)
	err := tlsConn.HandshakeContext(handCtx)
	cancelHand()
	if err != nil {
		if c.isClosed() {
			c.finish()
			return
		}
		c.resetWithCode("upstream_io_error")
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = tlsConn.Close()
		c.finish()
		return
	}
	c.tlsConn = tlsConn
	c.mu.Unlock()

	// 把 *tls.Conn 原样交给 http.Server：它按 ALPN 协商结果自动走 h2 或 HTTP/1.1
	if !c.sess.acceptChannelConn(tlsConn) {
		c.resetWithCode("too_many_connections")
		return
	}

	select {
	case <-c.done:
	case <-c.adapterClosed:
		// http.Server 关闭了连接：通知中继本端结束，并清理 channel
		c.sendEnd()
		c.finish()
	}
}

func (c *channel) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// finish 结束连接（幂等）：唤醒阻塞读、关闭 TLS 连接、从 session 注销。
func (c *channel) finish() {
	c.doneOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.cond.Broadcast()
		tlsConn := c.tlsConn
		if c.deadlineTimer != nil {
			c.deadlineTimer.Stop()
			c.deadlineTimer = nil
		}
		c.mu.Unlock()

		c.cancel()
		if tlsConn != nil {
			_ = tlsConn.Close()
		}
		close(c.done)
		c.sess.channelClosed(c)
	})
}

// destroy 由中继 reset 或会话结束时调用：仅本地清理，不再向中继发 reset。
func (c *channel) destroy() {
	c.finish()
}

// resetWithCode 向中继发送 reset 并结束连接。
func (c *channel) resetWithCode(code string) {
	if c.isClosed() {
		c.finish()
		return
	}
	c.sess.sendControl(resetMessage{Type: "reset", Conn: c.conn, Code: code})
	c.finish()
}

// sendEnd 通知中继本端不再发送数据（半关闭），只发一次。
func (c *channel) sendEnd() {
	c.mu.Lock()
	if c.endSent {
		c.mu.Unlock()
		return
	}
	c.endSent = true
	c.mu.Unlock()
	c.sess.sendControl(endMessage{Type: "end", Conn: c.conn})
}

// push 接收中继下发的二进制负载（由 session 读循环调用，不能阻塞）。
func (c *channel) push(payload []byte) {
	if len(payload) == 0 {
		return
	}
	c.mu.Lock()
	if c.closed || c.inboundEOF {
		c.mu.Unlock()
		return
	}
	if c.inboundBytes+len(payload) > stalledChannelBytes {
		c.mu.Unlock()
		c.resetWithCode("upstream_io_error")
		return
	}
	data := make([]byte, len(payload))
	copy(data, payload)
	c.inbound = append(c.inbound, data)
	c.inboundBytes += len(data)
	c.cond.Broadcast()
	c.mu.Unlock()
}

// endInbound 处理中继的 end（访客侧半关闭）：读完已缓冲数据后返回 EOF。
func (c *channel) endInbound() {
	c.mu.Lock()
	c.inboundEOF = true
	c.cond.Broadcast()
	c.mu.Unlock()
}

// connAdapter 把 channel 的入站队列与出站帧适配成 net.Conn，交给 tls.Server 做传输层。
type connAdapter struct {
	ch *channel
}

func (a *connAdapter) Read(p []byte) (int, error) {
	c := a.ch
	c.mu.Lock()
	for len(c.inbound) == 0 && !c.inboundEOF && !c.closed {
		if !c.readDeadline.IsZero() && !time.Now().Before(c.readDeadline) {
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		c.cond.Wait()
	}
	if len(c.inbound) == 0 {
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return 0, net.ErrClosed
		}
		return 0, io.EOF
	}
	data := c.inbound[0]
	n := copy(p, data)
	if n >= len(data) {
		c.inbound = c.inbound[1:]
		if len(c.inbound) == 0 {
			c.inbound = nil
		}
	} else {
		c.inbound[0] = data[n:]
	}
	c.inboundBytes -= n
	if c.inboundBytes < 0 {
		c.inboundBytes = 0
	}
	c.mu.Unlock()
	return n, nil
}

func (a *connAdapter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := a.ch.sess.sendData(a.ch.conn, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close 由 tls.Conn.Close（http.Server 关闭连接）调用：
// 标记入站 EOF 并通知 channel.run 收尾；真正的 channel 清理在 finish 中完成。
func (a *connAdapter) Close() error {
	c := a.ch
	c.mu.Lock()
	c.inboundEOF = true
	c.cond.Broadcast()
	c.mu.Unlock()
	c.adapterCloseOnce.Do(func() {
		close(c.adapterClosed)
	})
	return nil
}

type tunnelAddr string

func (a tunnelAddr) Network() string { return "tunnel" }
func (a tunnelAddr) String() string  { return string(a) }

func (a *connAdapter) LocalAddr() net.Addr  { return tunnelAddr("opentunnel") }
func (a *connAdapter) RemoteAddr() net.Addr { return tunnelAddr(a.ch.peer) }

// SetDeadline 更新读写截止时间（写截止时间不阻断发送队列，仅记录读截止时间）。
func (a *connAdapter) SetDeadline(t time.Time) error {
	return a.SetReadDeadline(t)
}

// SetReadDeadline 支持读取超时：http.Server 关闭连接/中断后台读时会设置过去的截止时间，
// 必须唤醒阻塞在 cond.Wait 的 Read 并返回超时错误，否则 finishRequest 会一直等待。
func (a *connAdapter) SetReadDeadline(t time.Time) error {
	c := a.ch
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readDeadline = t
	if c.deadlineTimer != nil {
		c.deadlineTimer.Stop()
		c.deadlineTimer = nil
	}
	if !t.IsZero() {
		wait := time.Until(t)
		if wait <= 0 {
			c.cond.Broadcast()
		} else {
			c.deadlineTimer = time.AfterFunc(wait, func() {
				c.mu.Lock()
				c.cond.Broadcast()
				c.mu.Unlock()
			})
		}
	} else {
		c.cond.Broadcast()
	}
	return nil
}

func (a *connAdapter) SetWriteDeadline(time.Time) error { return nil }

// channelListener 把通道连接接入 http.Server.Serve：
// 每个 channel 完成 TLS 握手后放入队列，由 Accept 取出交给 http.Server。
type channelListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newChannelListener() *channelListener {
	return &channelListener{
		conns:  make(chan net.Conn, 32),
		closed: make(chan struct{}),
	}
}

func (l *channelListener) Accept() (net.Conn, error) {
	// 优先返回已排队的连接；关闭后立即停止
	select {
	case conn := <-l.conns:
		return conn, nil
	default:
	}
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *channelListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
	})
	return nil
}

func (l *channelListener) Addr() net.Addr {
	return tunnelAddr("opentunnel")
}

func (l *channelListener) put(conn net.Conn) bool {
	select {
	case <-l.closed:
		return false
	default:
	}
	select {
	case l.conns <- conn:
		return true
	case <-l.closed:
		return false
	default:
		// 队列满（极端并发）：交给调用方 reset，避免阻塞读循环
		return false
	}
}
