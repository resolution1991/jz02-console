package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var proxyBlockedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var proxyPublicIPv6 = netip.MustParsePrefix("2000::/3")

func proxyPublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" ||
		(ip.Is6() && !proxyPublicIPv6.Contains(ip)) {
		return false
	}
	for _, reserved := range proxyBlockedRanges {
		if reserved.Contains(ip) {
			return false
		}
	}
	return true
}

func proxySubscriptionURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 4096 || u.Opaque != "" ||
		(u.Scheme != "https" && u.Scheme != "http") || u.User != nil ||
		u.Hostname() == "" || u.Fragment != "" {
		return nil, errors.New("订阅地址须为公开的 HTTP 或 HTTPS URL，不含用户名、密码或片段。")
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if !proxyPublicAddress(ip) {
			return nil, errors.New("订阅地址必须指向公开网络。")
		}
	} else {
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		if !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") ||
			strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".arpa") ||
			strings.HasSuffix(host, ".internal") {
			return nil, errors.New("订阅地址必须使用公开 DNS 主机名。")
		}
		for _, label := range strings.Split(host, ".") {
			if len(label) == 0 || len(label) > 63 ||
				strings.TrimFunc(label, func(r rune) bool {
					return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
				}) != "" {
				return nil, errors.New("订阅地址的主机名无效。")
			}
		}
	}
	return u, nil
}

func proxyDialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("invalid subscription address")
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 || len(ips) > 24 {
		return nil, errors.New("subscription DNS lookup failed")
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return nil, errors.New("could not verify subscription destinations")
	}
	for _, ip := range ips {
		if !proxyPublicAddress(ip) {
			return nil, errors.New("subscription DNS returned a nonpublic destination")
		}
		for _, address := range local {
			prefix, err := netip.ParsePrefix(address.String())
			if err == nil && prefix.Addr().Unmap() == ip.Unmap() {
				return nil, errors.New("subscription DNS returned an address assigned to this device")
			}
		}
	}
	dial := net.Dialer{Timeout: 2500 * time.Millisecond}
	for _, family := range []bool{true, false} {
		for _, ip := range ips {
			ip = ip.Unmap()
			if ip.Is4() != family {
				continue
			}
			conn, err := dial.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
	}
	return nil, errors.New("could not connect to the subscription server")
}

func fetchProxyImport(ctx context.Context, source string) ([]byte, error) {
	return fetchProxyResource(ctx, source, proxyImportLimit)
}

func fetchProxyResource(ctx context.Context, source string, maxBytes int) ([]byte, error) {
	u, err := proxySubscriptionURL(source)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("订阅地址无效。")
	}
	req.Header.Set("User-Agent", "mihomo/1.19.34")
	req.Header.Set("Accept", "application/yaml, text/yaml, text/plain, */*")
	transport := &http.Transport{
		DialContext:            proxyDialPublic,
		TLSHandshakeTimeout:    4 * time.Second,
		ResponseHeaderTimeout:  6 * time.Second,
		MaxResponseHeaderBytes: 16 << 10,
		DisableKeepAlives:      true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   12 * time.Second,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			next.Header.Del("Referer")
			if len(via) > 3 || (via[len(via)-1].URL.Scheme == "https" && next.URL.Scheme != "https") {
				return errors.New("subscription redirect rejected")
			}
			_, err := proxySubscriptionURL(next.URL.String())
			return err
		},
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("订阅下载失败，请检查公开地址、网络和证书。")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, errors.New("订阅服务器返回错误，或需要更新订阅地址。")
	}
	if res.ContentLength > int64(maxBytes) {
		return nil, errors.New("订阅或规则文件超过导入大小限制。")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, errors.New("订阅内容读取失败。")
	}
	if len(body) > maxBytes {
		return nil, errors.New("订阅或规则文件超过导入大小限制。")
	}
	return body, nil
}
