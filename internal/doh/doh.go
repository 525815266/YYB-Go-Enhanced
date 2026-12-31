// Package doh 提供系统明文 DNS 被污染或广告过滤拦截时的 DNS-over-HTTPS 回退拨号。
//
// 典型场景：路由器上的 AdGuard Home / 广告过滤规则（例如 AdGuard SDNS Filter 中的
// ||snowflake.qq.com^）把 snowflake.qq.com、kde.qq.com 等域名解析成 0.0.0.0、0.0.0.1
// 或 ::，导致 Post https://snowflake.qq.com/ola/v2 报 dial tcp 0.0.0.0:443: connect:
// connection refused。本包在直连拨号层检测异常解析结果，回退到 HTTPS DoH 查询真实 IP
// 并直接拨号到该 IP，同时由 net/http 保留原始 Host 与 TLS SNI/证书校验。
package doh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// EnvFallback 控制是否启用 DoH 回退（默认开启；0/false/no/off 关闭）。
	EnvFallback = "YYB_DOH_FALLBACK"
	// EnvEndpoints 可选覆盖 DoH JSON 端点列表（逗号/分号/空白分隔）。
	EnvEndpoints = "YYB_DOH_ENDPOINTS"

	defaultDoHEndpointTimeout  = 5 * time.Second
	defaultSystemLookupTimeout = 4 * time.Second
	defaultSystemDialTimeout   = 4 * time.Second
	defaultDoHDialTimeout      = 5 * time.Second
	defaultCacheTTL            = 60 * time.Second
	minCacheTTL                = 15 * time.Second
	maxCacheTTL                = 300 * time.Second
	maxEndpoints               = 4
	maxSystemDialIPs           = 3
	maxDoHDialIPs              = 4
)

var defaultEndpoints = []string{
	"https://dns.alidns.com/resolve",
	"https://doh.pub/dns-query",
}

type cacheEntry struct {
	ips     []net.IP
	expires time.Time
}

var (
	dohCacheMu sync.Mutex
	dohCache   = make(map[string]cacheEntry)

	// DoH 查询本身直连 HTTPS 端点，避免本地代理或包装后的 DialContext 造成递归。
	dohHTTPClient = &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   4 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: 4 * time.Second,
		},
	}

	fallbackLogMu   sync.Mutex
	fallbackLogSeen = make(map[string]time.Time)
)

// DialContextFunc 与 net/http.Transport.DialContext 签名一致。
type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Enabled 返回 DoH 回退是否开启；默认开启，显式配置 YYB_DOH_FALLBACK=off/0/false/no 关闭。
func Enabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvFallback))) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// UnusableIP 判断解析结果是否为不可用于公网直连的占位/污染地址：
// 未指定地址（0.0.0.0、::）、0.0.0.0/8（含 0.0.0.1）、组播、链路本地地址以及
// mihomo/Clash fake-IP 常用段 198.18.0.0/15。保留 127.0.0.1 以便本地回环覆盖与测试。
func UnusableIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 {
			return true
		}
		if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) {
			return true
		}
	}
	return false
}

func usableIPs(ips []net.IP, ipv4Only bool) []net.IP {
	seen := make(map[string]struct{}, len(ips))
	v4 := make([]net.IP, 0, len(ips))
	var v6 []net.IP
	for _, ip := range ips {
		if UnusableIP(ip) {
			continue
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if v := ip.To4(); v != nil {
			v4 = append(v4, v)
		} else if !ipv4Only && ip.To16() != nil {
			v6 = append(v6, ip)
		}
	}
	return append(v4, v6...)
}

// WrapTransport 克隆给定 HTTP Transport（nil 时克隆 http.DefaultTransport，保留
// ProxyFromEnvironment 等默认配置），并在其直连拨号层挂载 DoH 回退。
//
// 当 Transport 配置了代理（transport.Proxy）时，net/http 调用 DialContext 传入的是代理
// 服务器地址，因此本回退只作用于「代理服务器自身的解析」，不会绕过代理直连目标站。
func WrapTransport(base *http.Transport) *http.Transport {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport).Clone()
	} else {
		base = base.Clone()
	}
	base.DialContext = WrapDialContext(base.DialContext)
	return base
}

// WrapDialContext 包装底层 TCP 拨号函数：IP 字面量与健康的系统 DNS 解析保持原路径，
// 仅在系统 DNS 失败、返回污染/占位地址，或直连系统返回的 IP 失败时回退到 DoH。
func WrapDialContext(base DialContextFunc) DialContextFunc {
	return wrapDialContext(base, systemLookup, LookupIPs, Enabled)
}

func systemLookup(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

func wrapDialContext(
	base DialContextFunc,
	lookupSystem func(context.Context, string) ([]net.IP, error),
	lookupDoH func(context.Context, string) ([]net.IP, error),
	enabled func() bool,
) DialContextFunc {
	if base == nil {
		base = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if network == "" {
			network = "tcp"
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil || host == "" {
			return base(ctx, network, address)
		}
		trimmedHost := strings.Trim(host, "[]")
		if net.ParseIP(trimmedHost) != nil || !enabled() {
			return base(ctx, network, address)
		}
		ipv4Only := network == "tcp4"

		var lastErr error
		sysCtx, cancelSys := context.WithTimeout(ctx, defaultSystemLookupTimeout)
		sysIPs, sysErr := lookupSystem(sysCtx, host)
		cancelSys()
		sysCandidates := usableIPs(sysIPs, ipv4Only)
		if len(sysCandidates) > 0 {
			conn, derr := dialCandidateIPs(ctx, network, sysCandidates, port, defaultSystemDialTimeout, maxSystemDialIPs, base)
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}

		if lookupDoH == nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("解析 %s 失败: %w", host, sysErr)
		}
		dohIPs, dohErr := lookupDoH(ctx, host)
		dohCandidates := usableIPs(dohIPs, ipv4Only)
		if len(dohCandidates) == 0 {
			return nil, formatResolveError(host, sysIPs, sysErr, lastErr, dohErr)
		}

		logFallbackOnce(host, sysIPs, sysErr, dohCandidates)
		conn, derr := dialCandidateIPs(ctx, network, dohCandidates, port, defaultDoHDialTimeout, maxDoHDialIPs, base)
		if derr == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("DoH 回退直连 %s 失败: %w", address, derr)
	}
}

func dialCandidateIPs(
	ctx context.Context,
	network string,
	ips []net.IP,
	port string,
	perAttemptTimeout time.Duration,
	maxAttempts int,
	base DialContextFunc,
) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, errors.New("无可用候选 IP")
	}
	if len(ips) > maxAttempts {
		ips = ips[:maxAttempts]
	}
	var lastErr error
	for _, ip := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptCtx := ctx
		cancel := func() {}
		if perAttemptTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, perAttemptTimeout)
		}
		conn, err := base(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func formatResolveError(host string, sysIPs []net.IP, sysErr, lastErr, dohErr error) error {
	reason := systemReason(sysIPs, sysErr)
	switch {
	case lastErr != nil && dohErr != nil:
		return fmt.Errorf("连接 %s 失败（本地解析 %s，直连错误: %v），且 DoH 回退失败: %w", host, reason, lastErr, dohErr)
	case dohErr != nil:
		return fmt.Errorf("解析 %s 失败（本地 DNS: %s），DoH 回退失败: %w", host, reason, dohErr)
	default:
		return fmt.Errorf("解析 %s 失败：本地 DNS（%s）与 DoH 均未返回可用 IP", host, reason)
	}
}

func systemReason(sysIPs []net.IP, sysErr error) string {
	if len(sysIPs) > 0 {
		parts := make([]string, 0, len(sysIPs))
		for i, ip := range sysIPs {
			if i >= 4 {
				parts = append(parts, "...")
				break
			}
			parts = append(parts, ip.String())
		}
		return "返回 " + strings.Join(parts, ",")
	}
	if sysErr != nil {
		return sysErr.Error()
	}
	return "无解析结果"
}

func logFallbackOnce(host string, sysIPs []net.IP, sysErr error, dohIPs []net.IP) {
	now := time.Now()
	fallbackLogMu.Lock()
	if last, ok := fallbackLogSeen[host]; ok && now.Sub(last) < time.Hour {
		fallbackLogMu.Unlock()
		return
	}
	fallbackLogSeen[host] = now
	fallbackLogMu.Unlock()

	parts := make([]string, 0, len(dohIPs))
	for i, ip := range dohIPs {
		if i >= 4 {
			break
		}
		parts = append(parts, ip.String())
	}
	log.Printf("yyb-doh: %s 本地 DNS 异常（%s），已通过 DoH 回退解析到 %s 直连", host, systemReason(sysIPs, sysErr), strings.Join(parts, ","))
}

// LookupIPs 通过 DoH JSON 接口解析域名 A 记录（带 15s~300s TTL 缓存），返回可用 IPv4 列表。
// 依次尝试 YYB_DOH_ENDPOINTS 或默认端点（阿里 DNS、腾讯 DNSPod DoH）。
func LookupIPs(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(host, ".")))
	if host == "" {
		return nil, errors.New("DoH 查询主机名为空")
	}
	if ip := net.ParseIP(host); ip != nil {
		if UnusableIP(ip) {
			return nil, fmt.Errorf("IP 地址不可用: %s", host)
		}
		return []net.IP{ip}, nil
	}

	now := time.Now()
	dohCacheMu.Lock()
	if entry, ok := dohCache[host]; ok && now.Before(entry.expires) && len(entry.ips) > 0 {
		cached := cloneIPs(entry.ips)
		dohCacheMu.Unlock()
		return cached, nil
	}
	dohCacheMu.Unlock()

	endpoints := endpointList()
	var errs []error
	for _, ep := range endpoints {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ips, ttl, err := queryDoHEndpoint(ctx, ep, host)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", endpointHost(ep), err))
			continue
		}
		if len(ips) == 0 {
			errs = append(errs, fmt.Errorf("%s: 无可用 IPv4 记录", endpointHost(ep)))
			continue
		}
		dohCacheMu.Lock()
		dohCache[host] = cacheEntry{ips: cloneIPs(ips), expires: time.Now().Add(ttl)}
		dohCacheMu.Unlock()
		return ips, nil
	}
	if len(errs) == 0 {
		return nil, errors.New("未配置可用的 DoH 端点")
	}
	return nil, errors.Join(errs...)
}

func cloneIPs(ips []net.IP) []net.IP {
	out := make([]net.IP, len(ips))
	for i, ip := range ips {
		out[i] = append(net.IP(nil), ip...)
	}
	return out
}

func endpointList() []string {
	raw := strings.TrimSpace(os.Getenv(EnvEndpoints))
	var list []string
	if raw != "" {
		list = strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})
	} else {
		list = append(list, defaultEndpoints...)
	}
	if len(list) > maxEndpoints {
		list = list[:maxEndpoints]
	}
	return list
}

func endpointHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

type doHAnswer struct {
	Type int    `json:"type"`
	TTL  int    `json:"TTL"`
	Data string `json:"data"`
}

type doHResponse struct {
	Status int         `json:"Status"`
	Answer []doHAnswer `json:"Answer"`
}

func queryDoHEndpoint(ctx context.Context, endpoint, host string) ([]net.IP, time.Duration, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, 0, fmt.Errorf("无效的 DoH 端点 URL %q", endpoint)
	}
	q := u.Query()
	q.Set("name", host)
	q.Set("type", "A")
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, defaultDoHEndpointTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/dns-json")

	resp, err := dohHTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("DoH HTTP %d", resp.StatusCode)
	}
	var out doHResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, fmt.Errorf("DoH JSON 解码失败: %w", err)
	}
	if out.Status != 0 {
		return nil, 0, fmt.Errorf("DoH Status=%d", out.Status)
	}

	var rawIPs []net.IP
	minTTL := 0
	for _, a := range out.Answer {
		if a.Type != 1 {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(a.Data))
		if ip == nil || ip.To4() == nil || UnusableIP(ip) {
			continue
		}
		rawIPs = append(rawIPs, ip)
		if a.TTL > 0 && (minTTL == 0 || a.TTL < minTTL) {
			minTTL = a.TTL
		}
	}
	ips := usableIPs(rawIPs, true)
	if len(ips) == 0 {
		return nil, 0, errors.New("DoH 响应缺少可用 A 记录")
	}
	ttl := time.Duration(minTTL) * time.Second
	if minTTL == 0 {
		ttl = defaultCacheTTL
	}
	if ttl < minCacheTTL {
		ttl = minCacheTTL
	}
	if ttl > maxCacheTTL {
		ttl = maxCacheTTL
	}
	return ips, ttl, nil
}
