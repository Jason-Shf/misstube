package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// newHTTPClient builds an HTTP client that uses only the explicitly configured
// proxy. Environment proxy variables are intentionally ignored so a task never
// silently takes a different route.
func newHTTPClient(proxyRaw string) (*http.Client, *http.Transport, error) {
	tr := &http.Transport{
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}

	if proxyRaw != "" {
		u, err := url.Parse(proxyRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid proxy URL")
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			tr.Proxy = http.ProxyURL(u)
		case "socks5", "socks5h":
			dialer, err := newSOCKS5Dialer(u)
			if err != nil {
				return nil, nil, err
			}
			tr.Proxy = nil
			tr.DialContext = dialer.DialContext
		default:
			return nil, nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
		}
	}

	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return checkRedirectTarget(req.URL, len(via), func(host string) bool {
			_, allowed := missavHosts[normalizeHost(host)]
			return allowed
		})
	}}, tr, nil
}

func checkRedirectTarget(target *url.URL, hops int, allowedHost func(string) bool) error {
	if hops >= 10 {
		return errors.New("too many redirects")
	}
	if target == nil || (target.Scheme != "http" && target.Scheme != "https") || target.User != nil || !allowedHost(target.Hostname()) {
		return errors.New("redirect target is not allowed")
	}
	return nil
}

var errProxyAuthRequired = errors.New("代理身份验证失败，请检查用户名和密码")

// probeProxy uses the same transport as page requests, but never follows
// redirects or falls back to a direct connection.
func probeProxy(ctx context.Context, proxy, target string) error {
	if proxy == "" {
		return errors.New("请输入代理地址")
	}
	client, tr, err := newHTTPClient(proxy)
	if err != nil {
		return errors.New("无法配置代理，请检查代理地址")
	}
	defer tr.CloseIdleConnections()
	tr.DisableKeepAlives = true
	tr.MaxResponseHeaderBytes = 32 << 10
	tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
		if resp.StatusCode == http.StatusProxyAuthRequired {
			return errProxyAuthRequired
		}
		return nil
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return errors.New("代理测试目标配置错误")
	}
	resp, err := client.Do(req)
	if err != nil {
		// Do not include raw network errors: they may contain proxy credentials.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("代理测试超时：%w", context.DeadlineExceeded)
		}
		if errors.Is(err, errProxyAuthRequired) {
			return errProxyAuthRequired
		}
		return errors.New("无法通过代理访问测试站点，请检查代理地址、凭据和网络")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusProxyAuthRequired {
		return errProxyAuthRequired
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("代理测试未通过：测试站点返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

type socks5Dialer struct {
	proxyAddr string
	username  string
	password  string
	dialer    net.Dialer
}

func newSOCKS5Dialer(u *url.URL) (*socks5Dialer, error) {
	if u.Host == "" {
		return nil, fmt.Errorf("socks5 proxy is missing a host")
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		return nil, fmt.Errorf("socks5 proxy host must include a port")
	}
	d := &socks5Dialer{
		proxyAddr: u.Host,
		dialer: net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		},
	}
	if u.User != nil {
		d.username = u.User.Username()
		d.password, _ = u.User.Password()
	}
	if len(d.username) > 255 || len(d.password) > 255 {
		return nil, fmt.Errorf("socks5 credentials are too long")
	}
	return d, nil
}

func (d *socks5Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("socks5: unsupported network %q", network)
	}

	conn, err := d.dialer.DialContext(ctx, "tcp", d.proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("connect to socks5 proxy: %w", err)
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	deadline := time.Now().Add(30 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := d.handshake(conn, addr); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (d *socks5Dialer) handshake(conn net.Conn, target string) error {
	methods := []byte{0x00}
	if d.username != "" || d.password != "" {
		methods = append(methods, 0x02)
	}
	greeting := append([]byte{0x05, byte(len(methods))}, methods...)
	if err := writeAll(conn, greeting); err != nil {
		return fmt.Errorf("socks5 greeting: %w", err)
	}

	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return fmt.Errorf("socks5 greeting reply: %w", err)
	}
	if choice[0] != 0x05 {
		return fmt.Errorf("socks5: unexpected protocol version %d", choice[0])
	}
	switch choice[1] {
	case 0x00:
		// No authentication.
	case 0x02:
		if d.username == "" && d.password == "" {
			return fmt.Errorf("socks5 proxy requested username/password authentication")
		}
		auth := []byte{0x01, byte(len(d.username))}
		auth = append(auth, d.username...)
		auth = append(auth, byte(len(d.password)))
		auth = append(auth, d.password...)
		if err := writeAll(conn, auth); err != nil {
			return fmt.Errorf("socks5 authentication: %w", err)
		}
		var reply [2]byte
		if _, err := io.ReadFull(conn, reply[:]); err != nil {
			return fmt.Errorf("socks5 authentication reply: %w", err)
		}
		if reply[0] != 0x01 || reply[1] != 0x00 {
			return errProxyAuthRequired
		}
	default:
		return fmt.Errorf("socks5: no acceptable authentication method")
	}

	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("invalid target address %q", target)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid target port %q", portText)
	}

	request := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			request = append(request, 0x01)
			request = append(request, ip4...)
		} else {
			request = append(request, 0x04)
			request = append(request, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fmt.Errorf("target hostname is too long")
		}
		request = append(request, 0x03, byte(len(host)))
		request = append(request, host...)
	}
	request = binary.BigEndian.AppendUint16(request, uint16(port))
	if err := writeAll(conn, request); err != nil {
		return fmt.Errorf("socks5 connect request: %w", err)
	}

	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return fmt.Errorf("socks5 connect reply: %w", err)
	}
	if head[0] != 0x05 {
		return fmt.Errorf("socks5: unexpected protocol version %d", head[0])
	}
	if head[1] != 0x00 {
		return fmt.Errorf("socks5 connect failed with status 0x%02x", head[1])
	}

	var drain int
	switch head[3] {
	case 0x01:
		drain = 4 + 2
	case 0x04:
		drain = 16 + 2
	case 0x03:
		var n [1]byte
		if _, err := io.ReadFull(conn, n[:]); err != nil {
			return fmt.Errorf("socks5 connect reply: %w", err)
		}
		drain = int(n[0]) + 2
	default:
		return fmt.Errorf("socks5: unsupported address type 0x%02x", head[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(drain)); err != nil {
		return fmt.Errorf("socks5 connect reply: %w", err)
	}
	return nil
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}
