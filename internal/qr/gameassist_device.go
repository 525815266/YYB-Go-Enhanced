package qr

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"yyb_go/internal/gameassist"
)

// resolveGameAssistDevice 为手游助手扫码会话分配或复用设备标识（guid + qimei36），
// 并在 syzs 订阅通道拉起常驻守护连接。
//
// qimei36 规则（对齐当前 syzs_oauth 网关的真实设备校验）：
//   - 显式配置 YYB_APPSTORE_QIMEI36（合法 PC 3000 型）时优先沿用该真实设备值；
//   - 账号已绑定合法 PC 3000 型 qimei36（且非旧拉黑共享值）时复用，保持 guid 稳定；
//   - 否则通过 snowflake cpt=1 为该 guid 实签独立 PC 型 qimei36（绑定 guid），
//     不再使用 randomHex 伪造值（伪 qimei36 在回调层会被判 403 / -107）；
//   - 离线测试客户端（offline=true）不访问网络，保留本地派生值用于桩测试。
func resolveGameAssistDevice(ctx context.Context, boundGUID, boundQimei string, opts appstoreDialOptions, ensureRegistered, offline bool) (appstoreDevice, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	guid := ""
	if strings.TrimSpace(boundGUID) != "" {
		normalized, err := normalizeAppstoreGUID(boundGUID)
		if err != nil {
			return appstoreDevice{}, err
		}
		guid = normalized
	} else {
		generated, err := newAppstoreGUID()
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", err)
		}
		guid = generated
	}

	if offline {
		qimei36 := normalizeAppstoreQimei36(boundQimei)
		if qimei36 == "" {
			qimei36 = derivedQimei36(guid)
		}
		return appstoreDevice{GUID: guid, Qimei36: qimei36}, nil
	}

	qimei36 := realAppstoreQimei36()
	source := "env"
	if qimei36 == "" {
		qimei36 = normalizeAppstoreQimei36(boundQimei)
		if qimei36 != "" && !IsLegacySharedAppstoreQimei36(qimei36) && IsPCAppstoreQimei36(qimei36) {
			source = "bound"
		} else {
			minted, err := mintPCQimei36Fn(ctx, guid, qimeiProxyHTTPClient(opts.ProxyValue, opts.Timeout))
			if err != nil {
				return appstoreDevice{}, fmt.Errorf("签发手游助手设备 qimei36 失败: %w", err)
			}
			qimei36 = minted.Qimei36
			source = "minted"
		}
	}

	if ensureRegistered {
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			if err := ctx.Err(); err != nil {
				return appstoreDevice{}, fmt.Errorf("登记手游助手设备 guid 失败: %w", err)
			}
			if err := registerSyzsGUIDFn(ctx, guid, qimei36, opts); err == nil {
				lastErr = nil
				break
			} else {
				lastErr = err
			}
			if attempt == 0 {
				select {
				case <-time.After(300 * time.Millisecond):
				case <-ctx.Done():
					return appstoreDevice{}, fmt.Errorf("登记手游助手设备 guid 失败: %w", ctx.Err())
				}
			}
		}
		if lastErr != nil {
			return appstoreDevice{}, fmt.Errorf("登记手游助手设备 guid 失败: %w", lastErr)
		}
	}
	log.Printf("yyb-scan: product=gameassist guid=%s qimei36=%s source=%s 设备已登记", shortGUID(guid), shortID(qimei36), source)
	return appstoreDevice{GUID: guid, Qimei36: qimei36}, nil
}

// seedGameAssistDeviceCookies 把官方设备 Cookie 写入扫码会话 CookieJar 的 .qq.com 域：
// 使 open.weixin.qq.com 的 qrconnect 请求与 yybadaccess.3g.qq.com 的 syzs_oauth 回调
// 及后续 *.qq.com 跳转都像官方浏览器一样自动携带同一套设备身份。
func seedGameAssistDeviceCookies(jar *cookiejar.Jar, guid, qimei36 string) {
	if jar == nil || strings.TrimSpace(guid) == "" {
		return
	}
	base, err := url.Parse("https://yybadaccess.3g.qq.com/")
	if err != nil {
		return
	}
	pairs := gameassist.DeviceCookies(guid, qimei36)
	cookies := make([]*http.Cookie, 0, len(pairs))
	for name, value := range pairs {
		cookies = append(cookies, &http.Cookie{
			Name:   name,
			Value:  value,
			Domain: ".qq.com",
			Path:   "/",
		})
	}
	jar.SetCookies(base, cookies)
}
