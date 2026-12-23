package qr

// qimei_profile.go 的测试：真实抓包金标准向量 + 本地 mock 服务端端到端验证。

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBuildAppstoreQimeiProfileDeterministic 验证画像按 guid 确定性生成。
func TestBuildAppstoreQimeiProfileDeterministic(t *testing.T) {
	a := "3fe3a92a0f5c32debd8dc2f8df1c2192"
	b := "11111111222222223333333344444444"
	// header 字段 2 以毫秒时间戳开头；跨毫秒的两次调用只在这一点上不同。
	stable := func(guid string) []byte {
		profile := buildAppstoreQimeiProfile(guid)
		fields, err := qimeiParseFields(profile)
		if err != nil {
			t.Fatal(err)
		}
		headerField, ok := qimeiFieldByNum(fields, 1)
		if !ok {
			t.Fatal("profile missing header field")
		}
		header, err := qimeiParseFields(headerField.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		timestamp, ok := qimeiFieldByNum(header, 2)
		if !ok || timestamp.Wire != 2 || len(timestamp.Bytes) < 13 {
			t.Fatalf("header field 2 = %+v", timestamp)
		}
		// 毫秒时间戳为 13 位十进制，其后是按 guid 确定性生成的随机后缀。
		for _, c := range timestamp.Bytes[:13] {
			if c < '0' || c > '9' {
				t.Fatalf("header field 2 = %q, want <millis><suffix>", timestamp.Bytes)
			}
		}
		timestamp.Bytes = append([]byte("0000000000000"), timestamp.Bytes[13:]...)
		headerField.Bytes = nil
		for _, f := range header {
			if f.Num == 2 {
				f = timestamp
			}
			if f.Wire == 0 {
				headerField.Bytes = qimeiAppendFieldVarint(headerField.Bytes, f.Num, f.Varint)
			} else {
				headerField.Bytes = qimeiAppendFieldString(headerField.Bytes, f.Num, string(f.Bytes))
			}
		}
		var stable []byte
		for _, f := range fields {
			if f.Num == 1 {
				f = headerField
			}
			if f.Wire == 0 {
				stable = qimeiAppendFieldVarint(stable, f.Num, f.Varint)
			} else {
				stable = qimeiAppendFieldString(stable, f.Num, string(f.Bytes))
			}
		}
		return stable
	}
	pa1, pa2 := stable(a), stable(a)
	if !bytes.Equal(pa1, pa2) {
		t.Fatal("同一 guid 的画像应逐字节一致（服务端按 guid 落库）")
	}
	if bytes.Equal(pa1, stable(b)) {
		t.Fatal("不同 guid 的画像不应相同")
	}
	// 画像大小应与真实样本同一量级（真实样本 2046 字节）。
	if n := len(buildAppstoreQimeiProfile(a)); n < 1200 || n > 3000 {
		t.Fatalf("画像大小异常: %d", n)
	}
}

// TestBuildAppstoreQimeiProfileSchema 用真实截获样本校验 schema 布局。
func TestBuildAppstoreQimeiProfileSchema(t *testing.T) {
	guid := "3fe3a92a0f5c32debd8dc2f8df1c2192"
	fields, err := qimeiParseFields(buildAppstoreQimeiProfile(guid))
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 || fields[0].Num != 1 || fields[1].Num != 2 {
		t.Fatalf("顶层字段布局错误: %+v", fields)
	}
	header, err := qimeiParseFields(fields[0].Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := qimeiFieldByNum(header, 1); !ok || f.Varint != 1 {
		t.Fatalf("header 1.1 (cpt) 错误: %+v", f)
	}
	if f, ok := qimeiFieldByNum(header, 3); !ok || f.Varint != 3 {
		t.Fatalf("header 1.3 (平台=PC) 错误: %+v", f)
	}
	if f, ok := qimeiFieldByNum(header, 4); !ok || string(f.Bytes) != qimeiAppKey {
		t.Fatalf("header 1.4 (app_key) 错误: %+v", f)
	}
	if f, ok := qimeiFieldByNum(header, 5); !ok || string(f.Bytes) != "5.1.4.3" {
		t.Fatalf("header 1.5 (SDK 版本) 错误: %+v", f)
	}
	if f, ok := qimeiFieldByNum(header, 10); !ok || string(f.Bytes) != guid {
		t.Fatalf("header 1.10 (guid) 错误: %+v", f)
	}
	if f, ok := qimeiFieldByNum(header, 13); !ok || f.Varint != 1 {
		t.Fatalf("header 1.13 错误: %+v", f)
	}
	profile, err := qimeiParseFields(fields[1].Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := qimeiFieldByNum(profile, 49); !ok || f.Varint != 2 {
		t.Fatalf("profile 2.49 错误: %+v", f)
	}
	// 真实样本的全部字段号都必须出现
	for _, num := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 32, 33, 34, 35, 36, 38, 40, 41, 42, 43, 44, 45, 48, 49, 50, 54, 55} {
		if _, ok := qimeiFieldByNum(profile, num); !ok {
			t.Errorf("profile 缺少字段 %d", num)
		}
	}
	if f, _ := qimeiFieldByNum(profile, 50); !bytes.Contains(f.Bytes, []byte(`"edgeid"`)) {
		t.Fatalf("profile 2.50 JSON 错误: %s", f.Bytes)
	}
}

// TestParseQimeiMintResponseGolden 校验响应解析与真实样本一致。
func TestParseQimeiMintResponseGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "real_resp_pb.bin"))
	if err != nil {
		t.Skipf("缺少金标准响应样本: %v", err)
	}
	q36, guidEcho, token, err := parseQimeiMintResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if q36 != "40c13e04ccc4ffd286e095a9300015718618" {
		t.Fatalf("qimei36 = %q", q36)
	}
	if guidEcho != "3fe3a92a0f5c32debd8dc2f8df1c2192" {
		t.Fatalf("guid 回显 = %q", guidEcho)
	}
	if len(token) != 56 {
		t.Fatalf("token 长度 = %d, want 56", len(token))
	}
	if !IsPCAppstoreQimei36(q36) {
		t.Fatalf("%s 应识别为 PC 型", q36)
	}
}

func TestIsPCAppstoreQimei36(t *testing.T) {
	if !IsPCAppstoreQimei36("40c13e04ccc4ffd286e095a9300015718618") {
		t.Fatal("真实 PC 样本应通过")
	}
	if IsPCAppstoreQimei36("7e352738b42accde0cbc6712100016b1ac0f") {
		t.Fatal("1000 型不应被识别为 PC 型")
	}
	if IsPCAppstoreQimei36("") || IsPCAppstoreQimei36("zz") {
		t.Fatal("非法值不应通过")
	}
}

func TestParseQimeiMintResponseRejectsWebType(t *testing.T) {
	resp := []byte{}
	resp = qimeiAppendFieldString(resp, 1, "7e352738b42accde0cbc6712100016b1ac0f")
	resp = qimeiAppendFieldString(resp, 2, "3fe3a92a0f5c32debd8dc2f8df1c2192")
	q36, _, _, err := parseQimeiMintResponse(resp)
	if err != nil {
		t.Fatal(err)
	}
	if IsPCAppstoreQimei36(q36) {
		t.Fatal("1000 型不应通过 PC 校验")
	}
}

// stubMintPCQimei36 将签发入口替换为离线桩（返回 PC 型 qimei36）。
func stubMintPCQimei36(t *testing.T) {
	t.Helper()
	orig := mintPCQimei36Fn
	mintPCQimei36Fn = func(_ context.Context, guid string, _ *http.Client) (*appstoreMintedQimei, error) {
		h := hex.EncodeToString(sha1Sum([]byte("stub-qimei:" + guid)))
		return &appstoreMintedQimei{Qimei36: h[:24] + "3000" + h[24:32], GUID: guid, Token: strings.Repeat("ab", 28)}, nil
	}
	t.Cleanup(func() { mintPCQimei36Fn = orig })
}

const (
	mintedTestQimei36 = "ae9e00e2112233445566778830001da1ac13"
	mintedTestGUID    = "3fe3a92a0f5c32debd8dc2f8df1c2192"
)

// startMockSnowflakeServer 起一个本地 mock snowflake 服务端：
// 用测试密钥对解出 l2key/l2iv，解密画像校验 guid 绑定，返回签发响应。
func startMockSnowflakeServer(t *testing.T, guid string, failFirst int) (client *http.Client, profileSeen func() []byte) {
	t.Helper()

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	_ = privDER
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	origPub := qimeiServerPubKeyB64
	qimeiServerPubKeyB64 = base64.StdEncoding.EncodeToString(pubDER)
	t.Cleanup(func() { qimeiServerPubKeyB64 = origPub })

	var mu sync.Mutex
	var profile []byte
	calls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		var body qimeiCpt1Body
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if calls <= failFirst {
			_, _ = w.Write([]byte(`{"code":-8}`))
			return
		}
		ky, err := base64.StdEncoding.DecodeString(body.Ky)
		if err != nil || len(ky) != 256 {
			http.Error(w, "bad ky", 400)
			return
		}
		secret, err := rsa.DecryptPKCS1v15(rand.Reader, priv, ky)
		if err != nil || len(secret) != 32 {
			http.Error(w, "ky decrypt fail", 400)
			return
		}
		l2key, l2iv := secret[:16], secret[16:]
		ct, err := base64.StdEncoding.DecodeString(body.Pms)
		if err != nil {
			http.Error(w, "bad pms", 400)
			return
		}
		layer1, err := qimeiAESDec(ct, l2key, l2iv)
		if err != nil {
			http.Error(w, "pms decrypt fail", 400)
			return
		}
		if !bytes.HasPrefix(layer1, []byte{0x03, 0x00, 0x00, 0x00, 0x01}) {
			http.Error(w, "layer1 magic mismatch", 400)
			return
		}
		plain, err := qimeiAESDec(layer1[5:], qimeiL1Key, qimeiL1IV)
		if err != nil {
			http.Error(w, "l1 decrypt fail", 400)
			return
		}
		fields, err := qimeiParseFields(plain)
		if err != nil {
			http.Error(w, "profile parse fail", 400)
			return
		}
		hdr, _ := qimeiParseFields(fields[0].Bytes)
		f10, _ := qimeiFieldByNum(hdr, 10)
		if string(f10.Bytes) != guid {
			http.Error(w, "guid binding mismatch", 400)
			return
		}
		profile = append([]byte{}, plain...)

		// 响应：field1=qimei36 (PC 3000 型), field2=guid 回显, field3=56 位 token
		resp := []byte{}
		resp = qimeiAppendFieldString(resp, 1, mintedTestQimei36)
		resp = qimeiAppendFieldString(resp, 2, guid)
		resp = qimeiAppendFieldString(resp, 3, strings.Repeat("0f", 28))
		enc, err := qimeiAESEnc(resp, l2key, l2iv)
		if err != nil {
			http.Error(w, "resp encrypt fail", 400)
			return
		}
		out, _ := json.Marshal(map[string]any{"code": 0, "data": base64.StdEncoding.EncodeToString(enc)})
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)

	httpClient := &http.Client{Timeout: 10 * time.Second}
	origURL := qimeiURL
	qimeiURL = srv.URL + "/ola/v2"
	t.Cleanup(func() { qimeiURL = origURL })

	return httpClient, func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return append([]byte{}, profile...)
	}
}

// TestMintPCQimei36EndToEnd 端到端：构造→RSA/AES/sn 加密→服务端解密校验→响应解密。
func TestMintPCQimei36EndToEnd(t *testing.T) {
	client, profileSeen := startMockSnowflakeServer(t, mintedTestGUID, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	minted, err := MintPCQimei36(ctx, strings.ToUpper(mintedTestGUID), client)
	if err != nil {
		t.Fatalf("MintPCQimei36: %v", err)
	}
	if minted.Qimei36 != mintedTestQimei36 {
		t.Fatalf("qimei36 = %q, want %q", minted.Qimei36, mintedTestQimei36)
	}
	if minted.GUID != mintedTestGUID {
		t.Fatalf("guid = %q", minted.GUID)
	}
	if len(minted.Token) != 56 {
		t.Fatalf("token 长度 = %d", len(minted.Token))
	}
	seen := profileSeen()
	if len(seen) == 0 {
		t.Fatal("服务端未收到画像")
	}
	// 画像本体（field 2）应与确定性构造一致（header 1.2 时间戳允许不同）
	a, _ := qimeiParseFields(seen)
	b, _ := qimeiParseFields(buildAppstoreQimeiProfile(mintedTestGUID))
	if !bytes.Equal(a[1].Bytes, b[1].Bytes) {
		t.Fatal("画像本体与确定性构造不一致")
	}
}

// TestMintPCQimei36RetriesOnServerError 验证 -8 错误码触发重试后成功。
func TestMintPCQimei36RetriesOnServerError(t *testing.T) {
	client, _ := startMockSnowflakeServer(t, mintedTestGUID, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	minted, err := MintPCQimei36(ctx, mintedTestGUID, client)
	if err != nil {
		t.Fatalf("重试后仍失败: %v", err)
	}
	if minted.Qimei36 != mintedTestQimei36 {
		t.Fatalf("qimei36 = %q", minted.Qimei36)
	}
}

// TestLiveMintPCQimei36AgainstSnowflake 可选实网验证：默认跳过；
// 设置 YYB_LIVE_QIMEI_MINT=1 时向真实 snowflake 端点签发一枚 qimei36。
func TestLiveMintPCQimei36AgainstSnowflake(t *testing.T) {
	if os.Getenv("YYB_LIVE_QIMEI_MINT") != "1" {
		t.Skip("set YYB_LIVE_QIMEI_MINT=1 to mint a live qimei36")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	guid := "3fe3a92a0f5c32debd8dc2f8df1c2192"
	minted, err := MintPCQimei36(ctx, guid, nil)
	if err != nil {
		t.Fatalf("live mint: %v", err)
	}
	t.Logf("live minted qimei36=%s guid=%s token=%s", minted.Qimei36, minted.GUID, minted.Token)
	if !IsPCAppstoreQimei36(minted.Qimei36) {
		t.Fatalf("实网返回非 PC 型 qimei36: %s", minted.Qimei36)
	}
	// 重签同一 guid 应稳定返回同一枚（服务端按 guid 落库）
	again, err := MintPCQimei36(ctx, guid, nil)
	if err != nil {
		t.Fatalf("live re-mint: %v", err)
	}
	if again.Qimei36 != minted.Qimei36 {
		t.Fatalf("重签返回不同 qimei36: %s vs %s", again.Qimei36, minted.Qimei36)
	}
}
