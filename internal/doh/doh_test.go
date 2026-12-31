package doh

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnusableIP(t *testing.T) {
	cases := []struct {
		in       string
		unusable bool
	}{
		{"0.0.0.0", true},
		{"0.0.0.1", true},
		{"::", true},
		{"198.18.0.1", true},
		{"198.19.255.254", true},
		{"169.254.10.1", true},
		{"224.0.0.1", true},
		{"", true},
		{"127.0.0.1", false},
		{"116.130.220.64", false},
		{"220.194.117.218", false},
	}
	for _, tc := range cases {
		var ip net.IP
		if tc.in != "" {
			ip = net.ParseIP(tc.in)
		}
		if got := UnusableIP(ip); got != tc.unusable {
			t.Errorf("UnusableIP(%q) = %v, want %v", tc.in, got, tc.unusable)
		}
	}
}

func TestUsableIPsPrefersIPv4AndDeduplicates(t *testing.T) {
	ips := []net.IP{
		net.ParseIP("0.0.0.0"),
		net.ParseIP("2001:db8::1"),
		net.ParseIP("116.130.220.64"),
		net.ParseIP("116.130.220.64"),
		net.ParseIP("198.18.1.1"),
	}
	got := usableIPs(ips, false)
	if len(got) != 2 || !got[0].Equal(net.ParseIP("116.130.220.64")) || !got[1].Equal(net.ParseIP("2001:db8::1")) {
		t.Fatalf("usableIPs = %v", got)
	}
	v4 := usableIPs(ips, true)
	if len(v4) != 1 || !v4[0].Equal(net.ParseIP("116.130.220.64")) {
		t.Fatalf("usableIPs ipv4Only = %v", v4)
	}
}

func startTCPSink(t *testing.T) (net.Listener, string, string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return ln, host, port
}

func TestWrapDialContextHealthySystemDNSDoesNotCallDoH(t *testing.T) {
	_, loopback, port := startTCPSink(t)
	var dohCalls atomic.Int32
	dial := wrapDialContext(
		nil,
		func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("0.0.0.0"), net.ParseIP(loopback)}, nil
		},
		func(ctx context.Context, host string) ([]net.IP, error) {
			dohCalls.Add(1)
			return nil, errors.New("should not be called")
		},
		func() bool { return true },
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", "qimei.example:"+port)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	_ = conn.Close()
	if dohCalls.Load() != 0 {
		t.Fatalf("DoH called %d times on healthy system DNS", dohCalls.Load())
	}
}

func TestWrapDialContextFallsBackOnSinkholeDNS(t *testing.T) {
	for _, sinkhole := range []string{"0.0.0.0", "0.0.0.1"} {
		t.Run(sinkhole, func(t *testing.T) {
			_, loopback, port := startTCPSink(t)
			var dialedAddr string
			base := func(ctx context.Context, network, address string) (net.Conn, error) {
				dialedAddr = address
				return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, address)
			}
			dial := wrapDialContext(
				base,
				func(ctx context.Context, host string) ([]net.IP, error) {
					return []net.IP{net.ParseIP(sinkhole), net.ParseIP("::")}, nil
				},
				func(ctx context.Context, host string) ([]net.IP, error) {
					if host != "snowflake.qq.com" {
						t.Errorf("DoH host = %q", host)
					}
					return []net.IP{net.ParseIP(loopback)}, nil
				},
				func() bool { return true },
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := dial(ctx, "tcp", "snowflake.qq.com:"+port)
			if err != nil {
				t.Fatalf("dial via DoH failed: %v", err)
			}
			_ = conn.Close()
			if dialedAddr != net.JoinHostPort(loopback, port) {
				t.Fatalf("dialed address = %q, want %s:%s", dialedAddr, loopback, port)
			}
		})
	}
}

func TestWrapDialContextFallsBackWhenSystemLookupFailsOrDialsFail(t *testing.T) {
	_, loopback, port := startTCPSink(t)
	for _, mode := range []string{"nxdomain", "unroutable"} {
		t.Run(mode, func(t *testing.T) {
			dial := wrapDialContext(
				nil,
				func(ctx context.Context, host string) ([]net.IP, error) {
					if mode == "nxdomain" {
						return nil, errors.New("server misbehaving / NXDOMAIN")
					}
					return []net.IP{net.ParseIP("192.0.2.1")}, nil // TEST-NET 不可达地址
				},
				func(ctx context.Context, host string) ([]net.IP, error) {
					return []net.IP{net.ParseIP(loopback)}, nil
				},
				func() bool { return true },
			)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			conn, err := dial(ctx, "tcp", "kde.qq.com:"+port)
			if err != nil {
				t.Fatalf("dial (%s) via DoH failed: %v", mode, err)
			}
			_ = conn.Close()
		})
	}
}

func TestWrapDialContextBypassForIPLiteralAndDisabled(t *testing.T) {
	var calls atomic.Int32
	for _, tc := range []struct {
		name    string
		enabled bool
		address string
	}{
		{"ip_literal", true, "127.0.0.1:443"},
		{"disabled", false, "snowflake.qq.com:443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls.Store(0)
			dial := wrapDialContext(
				func(ctx context.Context, network, address string) (net.Conn, error) {
					calls.Add(1)
					if address != tc.address {
						t.Errorf("base address = %q, want %q", address, tc.address)
					}
					return nil, errors.New("sentinel base result")
				},
				func(ctx context.Context, host string) ([]net.IP, error) {
					t.Error("lookupSystem must not be called")
					return nil, nil
				},
				func(ctx context.Context, host string) ([]net.IP, error) {
					t.Error("lookupDoH must not be called")
					return nil, nil
				},
				func() bool { return tc.enabled },
			)
			_, err := dial(context.Background(), "tcp", tc.address)
			if err == nil || err.Error() != "sentinel base result" || calls.Load() != 1 {
				t.Fatalf("expected passthrough to base dial, got err=%v calls=%d", err, calls.Load())
			}
		})
	}
}

func TestWrapDialContextErrorDoesNotHideBehindZeroDial(t *testing.T) {
	var baseCalls atomic.Int32
	dial := wrapDialContext(
		func(ctx context.Context, network, address string) (net.Conn, error) {
			baseCalls.Add(1)
			return nil, errors.New("unexpected dial")
		},
		func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("0.0.0.0")}, nil
		},
		func(ctx context.Context, host string) ([]net.IP, error) {
			return nil, errors.New("doh unreachable")
		},
		func() bool { return true },
	)
	_, err := dial(context.Background(), "tcp", "snowflake.qq.com:443")
	if err == nil || !strings.Contains(err.Error(), "snowflake.qq.com") || !strings.Contains(err.Error(), "doh unreachable") {
		t.Fatalf("expected descriptive error, got %v", err)
	}
	if baseCalls.Load() != 0 {
		t.Fatalf("baseDial should not dial 0.0.0.0, calls=%d", baseCalls.Load())
	}
}

func clearDoHCacheForTest() {
	dohCacheMu.Lock()
	dohCache = make(map[string]cacheEntry)
	dohCacheMu.Unlock()
}

func TestLookupIPsUsesJSONDoHEndpointsFiltersAnswersAndCaches(t *testing.T) {
	clearDoHCacheForTest()
	t.Cleanup(clearDoHCacheForTest)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Query().Get("name") != "snowflake.qq.com" || r.URL.Query().Get("type") != "A" {
			t.Errorf("unexpected DoH query: %s", r.URL.RawQuery)
		}
		if !strings.Contains(r.Header.Get("Accept"), "application/dns-json") {
			t.Errorf("missing dns-json Accept header: %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/dns-json")
		_, _ = io.WriteString(w, `{"Status":0,"Answer":[`+
			`{"name":"snowflake.qq.com.","type":5,"TTL":300,"data":"ins-mbckwsy9.ias.tencent-cloud.net."},`+
			`{"name":"ins-mbckwsy9.ias.tencent-cloud.net.","type":1,"TTL":45,"data":"116.130.220.64"},`+
			`{"name":"ins-mbckwsy9.ias.tencent-cloud.net.","type":1,"TTL":45,"data":"0.0.0.0"},`+
			`{"name":"ins-mbckwsy9.ias.tencent-cloud.net.","type":1,"TTL":45,"data":"116.130.220.65"}]}`)
	}))
	defer srv.Close()

	t.Setenv(EnvEndpoints, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := LookupIPs(ctx, "SnowFlake.QQ.com.")
	if err != nil {
		t.Fatalf("LookupIPs: %v", err)
	}
	if len(ips) != 2 || !ips[0].Equal(net.ParseIP("116.130.220.64")) || !ips[1].Equal(net.ParseIP("116.130.220.65")) {
		t.Fatalf("LookupIPs ips = %v", ips)
	}
	ips[0][0] = 0xff // 修改返回切片不应污染缓存
	again, err := LookupIPs(ctx, "snowflake.qq.com")
	if err != nil || len(again) != 2 || !again[0].Equal(net.ParseIP("116.130.220.64")) {
		t.Fatalf("cached LookupIPs = %v, err=%v", again, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 DoH HTTP request (cache hit on second call), got %d", hits.Load())
	}
}

func TestLookupIPsTriesNextEndpointOnStatusError(t *testing.T) {
	clearDoHCacheForTest()
	t.Cleanup(clearDoHCacheForTest)

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"Status":3,"Answer":[]}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Status": 0,
			"Answer": []map[string]any{{"name": "kde.qq.com.", "type": 1, "TTL": 30, "data": "220.194.117.218"}},
		})
	}))
	defer good.Close()

	t.Setenv(EnvEndpoints, bad.URL+", "+good.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := LookupIPs(ctx, "kde.qq.com")
	if err != nil || len(ips) != 1 || !ips[0].Equal(net.ParseIP("220.194.117.218")) {
		t.Fatalf("fallback endpoint LookupIPs = %v, err=%v", ips, err)
	}
}

func TestWrapTransportHTTPSPreservesSNIAndHostWhenSystemDNSPoisoned(t *testing.T) {
	clearDoHCacheForTest()
	t.Cleanup(clearDoHCacheForTest)

	const host = "snowflake-doh-sni-test.invalid"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{host},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	seenSNI := make(chan string, 1)
	seenHost := make(chan string, 1)
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost <- r.Host
		if r.TLS != nil {
			seenSNI <- r.TLS.ServerName
		} else {
			seenSNI <- ""
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"code":0}`)
	}))
	target.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	target.StartTLS()
	defer target.Close()

	_, port, err := net.SplitHostPort(target.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	dohSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != host {
			t.Errorf("DoH query name = %q, want %q", r.URL.Query().Get("name"), host)
		}
		_, _ = io.WriteString(w, `{"Status":0,"Answer":[{"name":"`+host+`.","type":1,"TTL":30,"data":"127.0.0.1"}]}`)
	}))
	defer dohSrv.Close()

	t.Setenv(EnvFallback, "on")
	t.Setenv(EnvEndpoints, dohSrv.URL)

	tr := WrapTransport(nil)
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	resp, err := client.Post("https://"+net.JoinHostPort(host, port)+"/ola/v2", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("HTTPS via DoH transport failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	select {
	case gotSNI := <-seenSNI:
		if gotSNI != host {
			t.Fatalf("TLS SNI = %q, want %q", gotSNI, host)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SNI")
	}
	select {
	case gotHost := <-seenHost:
		want := net.JoinHostPort(host, port)
		if gotHost != want {
			t.Fatalf("HTTP Host = %q, want %q", gotHost, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Host")
	}
}
