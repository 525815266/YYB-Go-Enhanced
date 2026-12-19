package qr

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestConfigureAppstoreSubscription(t *testing.T) {
	t.Cleanup(func() {
		ConfigureAppstoreSubscription(DefaultAppstorePingInterval, DefaultAppstorePingTimeout)
	})

	interval, timeout := ConfigureAppstoreSubscription(0, 0)
	if interval != DefaultAppstorePingInterval || timeout != DefaultAppstorePingTimeout {
		t.Fatalf("zero values = %s/%s, want defaults %s/%s", interval, timeout, DefaultAppstorePingInterval, DefaultAppstorePingTimeout)
	}
	if gotInterval, gotTimeout := appstoreTiming(); gotInterval != interval || gotTimeout != timeout {
		t.Fatalf("appstoreTiming = %s/%s, want %s/%s", gotInterval, gotTimeout, interval, timeout)
	}

	interval, timeout = ConfigureAppstoreSubscription(time.Second, time.Second)
	if interval != MinAppstorePingInterval || timeout != MinAppstorePingTimeout {
		t.Fatalf("low clamps = %s/%s, want %s/%s", interval, timeout, MinAppstorePingInterval, MinAppstorePingTimeout)
	}

	interval, timeout = ConfigureAppstoreSubscription(time.Hour, time.Hour)
	if interval != MaxAppstorePingInterval || timeout != MaxAppstorePingTimeout {
		t.Fatalf("high clamps = %s/%s, want %s/%s", interval, timeout, MaxAppstorePingInterval, MaxAppstorePingTimeout)
	}

	_, _, ch := appstoreTimingSnapshot()
	interval, timeout = ConfigureAppstoreSubscription(120*time.Second, 20*time.Second)
	if interval != 120*time.Second || timeout != 20*time.Second {
		t.Fatalf("in-range = %s/%s, want 2m0s/20s", interval, timeout)
	}
	select {
	case <-ch:
	default:
		t.Fatal("expected timing update channel to close on configuration change")
	}
	if gotInterval, gotTimeout := appstoreTiming(); gotInterval != interval || gotTimeout != timeout {
		t.Fatalf("appstoreTiming = %s/%s, want %s/%s", gotInterval, gotTimeout, interval, timeout)
	}
}

func TestSubscriptionReaderDetectsDisconnectAndPipelinedPing(t *testing.T) {
	wsAddr, tlsCfg, _ := startMockSubscribeWSServer(t)
	useMockSubscribeServer(t, wsAddr, tlsCfg)
	t.Cleanup(StopAllDeviceSubscriptions)

	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")

	guid := "abcdef01234546789abcdef012345678"
	if err := EnsureAccountDeviceSubscription(context.Background(), "appstore", guid, "", "", false); err != nil {
		t.Fatalf("EnsureAccountDeviceSubscription() error = %v", err)
	}
	st := LookupDeviceSubscription("appstore", guid)
	if st == nil || !st.Connected || st.LastPingAt == 0 || st.NextPingAt <= st.LastPingAt {
		t.Fatalf("unexpected subscription status: %+v", st)
	}
	active, connected, _, _ := SubscriptionSummary()
	if active != 1 || connected != 1 {
		t.Fatalf("SubscriptionSummary() = active=%d connected=%d, want 1/1", active, connected)
	}

	// 验证 proxyValue 变更时重建订阅条目
	httpProxyAddr, httpProxyCalls := startMockHTTPConnectProxy(t, "u1", "p1")
	if err := EnsureAccountDeviceSubscription(context.Background(), "appstore", guid, "", "http-connect://u1:p1@"+httpProxyAddr, false); err != nil {
		t.Fatalf("proxy switch subscription error = %v", err)
	}
	if httpProxyCalls() != 1 {
		t.Fatalf("expected replaced subscription to dial via proxy, calls=%d", httpProxyCalls())
	}

	StopDeviceSubscription("appstore", guid)
	stAfter := LookupDeviceSubscription("appstore", guid)
	if stAfter == nil || stAfter.Connected {
		t.Fatalf("expected subscription stopped, got %+v", stAfter)
	}
}

func TestWSHandshakePreservesPipelinedServerFrames(t *testing.T) {
	cConn, sConn := net.Pipe()
	t.Cleanup(func() {
		_ = cConn.Close()
		_ = sConn.Close()
	})

	done := make(chan error, 1)
	go func() {
		br := bufio.NewReader(sConn)
		req, err := http.ReadRequest(br)
		if err != nil {
			done <- err
			return
		}
		key := req.Header.Get("Sec-WebSocket-Key")
		sum := sha1.Sum([]byte(key + websocketGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		// 故意把 HTTP 101 响应和下一条服务端 Text 帧合并在同一次 Write 里模拟粘包。
		resp := "HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
		msg := "pipelined-hello"
		frame := append([]byte{0x81, byte(len(msg))}, msg...)
		if _, err := sConn.Write(append([]byte(resp), frame...)); err != nil {
			done <- err
			return
		}
		// 读取客户端响应并回送 Pong
		op, payload, err := wsReadFrame(br)
		if err != nil {
			done <- err
			return
		}
		if op != wsOpcodePing || !strings.Contains(string(payload), "guid") {
			done <- err
			return
		}
		pong := append([]byte{0x8A, byte(len(payload))}, payload...)
		_, err = sConn.Write(pong)
		done <- err
	}()

	u, err := url.Parse("wss://127.0.0.1/pcyyb/subscribe")
	if err != nil {
		t.Fatal(err)
	}
	br, err := wsHandshake(cConn, u, 2*time.Second, nil)
	if err != nil {
		t.Fatalf("wsHandshake() error = %v", err)
	}
	op, payload, err := wsReadFrame(br)
	if err != nil {
		t.Fatalf("wsReadFrame() pipelined error = %v", err)
	}
	if op != wsOpcodeText || string(payload) != "pipelined-hello" {
		t.Fatalf("pipelined frame = (op=%d, %q), want (1, pipelined-hello)", op, string(payload))
	}
	pingPayload, _ := json.Marshal(map[string]any{"guid": "0123456789abcdef0123456789abcdef", "type": 2})
	if err := wsSendFrame(cConn, wsOpcodePing, string(pingPayload), 2*time.Second); err != nil {
		t.Fatalf("wsSendFrame() error = %v", err)
	}
	op2, _, err := wsReadFrame(br)
	if err != nil || op2 != wsOpcodePong {
		t.Fatalf("wsReadFrame() pong = (op=%d, err=%v)", op2, err)
	}
	if srvErr := <-done; srvErr != nil {
		t.Fatalf("server side error = %v", srvErr)
	}
}

func TestSubscriptionDetectsServerCloseImmediately(t *testing.T) {
	cConn, sConn := net.Pipe()
	sub := &appstoreSubscription{
		channel: subscribeChannelAppstore,
		guid:    "11112222333344445555666677778888",
		readyCh: make(chan struct{}),
		done:    make(chan struct{}),
	}
	sub.markConnected(cConn)
	go func() {
		_, _ = io.ReadAll(io.LimitReader(sConn, 1))
		_ = sConn.Close()
	}()
	_ = cConn.Close()
	sub.clearConnected(cConn)
	if sub.isConnected() {
		t.Fatal("expected subscription disconnected after clearConnected")
	}
}

func TestReconcileDeviceSubscriptionsStartsKeepsAndPrunes(t *testing.T) {
	wsAddr, tlsCfg, _ := startMockSubscribeWSServer(t)
	useMockSubscribeServer(t, wsAddr, tlsCfg)
	t.Cleanup(StopAllDeviceSubscriptions)

	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")

	const (
		keepGUID    = "11111111111141118111111111111111"
		desiredGUID = "22222222222242228222222222222222"
		orphanGUID  = "33333333333343338333333333333333"
	)
	if err := EnsureAccountDeviceSubscription(context.Background(), "appstore", keepGUID, "", "", false); err != nil {
		t.Fatalf("seed keep subscription: %v", err)
	}
	if err := EnsureAccountDeviceSubscription(context.Background(), "appstore", orphanGUID, "", "", false); err != nil {
		t.Fatalf("seed orphan subscription: %v", err)
	}
	keepKey, ok := DeviceSubscriptionKey("appstore", keepGUID)
	if !ok {
		t.Fatal("DeviceSubscriptionKey failed")
	}
	ReconcileDeviceSubscriptions(
		[]DesiredDeviceSubscription{{Product: "appstore", GUID: desiredGUID}},
		map[string]struct{}{keepKey: {}},
	)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := LookupDeviceSubscription("appstore", desiredGUID); st != nil && st.Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := LookupDeviceSubscription("appstore", desiredGUID); st == nil || !st.Connected {
		t.Fatalf("desired subscription not connected: %+v", st)
	}
	if st := LookupDeviceSubscription("appstore", keepGUID); st == nil || !st.Connected {
		t.Fatalf("keepKey subscription was unexpectedly stopped: %+v", st)
	}
	active, _, _, _ := SubscriptionSummary()
	if active != 2 {
		t.Fatalf("active subscriptions = %d, want 2 (desired + keepKey)", active)
	}
}

func TestSubscriptionNeedsReplacementOnCookieProfileChange(t *testing.T) {
	const (
		guid  = "3fe3a92a0f5c32debd8dc2f8df1c2192"
		qimei = "11223344556677889900aabb3000ccddeeff"
	)
	t.Setenv(envAppstoreQimei36, qimei)
	t.Setenv(envAppstoreClientID, "00000000-1111-4222-8333-444444444444")
	sub := &appstoreSubscription{
		channel:   subscribeChannelAppstore,
		guid:      guid,
		qimei:     qimei,
		cookieSig: appstoreSubscriptionCookieSig(subscribeChannelAppstore, guid, qimei),
	}
	if sub.needsReplacement(qimei, appstoreDialOptions{}) {
		t.Fatal("unchanged cookie profile should not trigger replacement")
	}
	t.Setenv(envAppstoreClientID, "00000000-1111-4222-8333-555555555555")
	if !sub.needsReplacement(qimei, appstoreDialOptions{}) {
		t.Fatal("changed YYB_APPSTORE_CLIENT_ID should trigger replacement")
	}
}
