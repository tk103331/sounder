// Package webproxy provides the authenticated-worker's outbound browser proxy.
package webproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Proxy struct {
	transport *http.Transport
	mu        sync.RWMutex
	clients   map[netip.Addr]struct{}
}

func New() *Proxy {
	return &Proxy{clients: make(map[netip.Addr]struct{}), transport: &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DialContext:           safeDial,
	}}
}

func (p *Proxy) AllowClient(rawIP string) error {
	ip, err := netip.ParseAddr(rawIP)
	if err != nil || !ip.IsValid() {
		return fmt.Errorf("invalid browser client IP")
	}
	p.mu.Lock()
	p.clients[ip.Unmap()] = struct{}{}
	p.mu.Unlock()
	return nil
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	remoteHost, _, splitErr := net.SplitHostPort(r.RemoteAddr)
	remoteIP, parseErr := netip.ParseAddr(remoteHost)
	if splitErr != nil || parseErr != nil || !p.clientAllowed(remoteIP.Unmap()) {
		http.Error(w, "browser client is not allowed", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	target := r.URL
	if !target.IsAbs() || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		http.Error(w, "proxy expects an absolute http(s) URL", http.StatusBadRequest)
		return
	}
	if _, err := resolvePublic(target.Hostname()); err != nil {
		http.Error(w, "destination is not allowed", http.StatusForbidden)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = p.transport
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, r)
}

func (p *Proxy) clientAllowed(ip netip.Addr) bool {
	p.mu.RLock()
	_, ok := p.clients[ip]
	p.mu.RUnlock()
	return ok
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, portText, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
		return
	}
	port, err := strconv.Atoi(portText)
	if err != nil || (port != 443 && port != 80) {
		http.Error(w, "CONNECT is limited to ports 80 and 443", http.StatusForbidden)
		return
	}
	ips, err := resolvePublic(host)
	if err != nil {
		http.Error(w, "destination is not allowed", http.StatusForbidden)
		return
	}
	var upstream net.Conn
	dialer := net.Dialer{Timeout: 10 * time.Second}
	for _, ip := range ips {
		upstream, err = dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(ip.String(), portText))
		if err == nil {
			break
		}
	}
	if err != nil {
		http.Error(w, "unable to connect to destination", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "CONNECT is unsupported", http.StatusInternalServerError)
		return
	}
	client, rw, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	_ = rw.Flush()
	go tunnel(upstream, client)
	go tunnel(client, upstream)
}

func tunnel(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	if tcp, ok := dst.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
}

func safeDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := resolvePublic(host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	var last error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}

func resolvePublic(host string) ([]netip.Addr, error) {
	if host == "" || strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return nil, fmt.Errorf("local destinations are blocked")
	}
	if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if !publicIP(ip) {
			return nil, fmt.Errorf("non-public IP is blocked")
		}
		return []netip.Addr{ip}, nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(context.Background(), "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return nil, fmt.Errorf("non-public IP is blocked")
		}
	}
	return ips, nil
}

func publicIP(ip netip.Addr) bool {
	return ip.IsValid() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsMulticast() && !ip.IsUnspecified()
}
