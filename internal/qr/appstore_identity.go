package qr

import (
	"log"
	"os"
	"strings"
	"sync"
)

// 应用宝渠道设备标识策略（2026-12-18 起）：
//   - guid 按账号独立生成并随账号凭据持久化，登记（wss type=1）、属性帧（type=5）
//     与 pcyyb_oauth 回调三处使用同一 guid；
//   - 腾讯对 qimei36 做真实设备校验：按 guid 派生的假 qimei36 会被回调拒绝（-107），
//     旧硬编码共享值 40c13e… 已被风控拉黑；
//   - 可通过 YYB_APPSTORE_QIMEI36（+ 配套灯塔 Cookie 环境变量）指定一台未被风控的
//     真实设备标识：账号 guid 仍各自独立，仅 qimei36 与灯塔 Cookie 使用该设备值。
//   - 真实设备标识只应来自自有设备，且不要写入通用代码或公开分发，避免再次被风控。

const (
	// legacySharedQimei36 是 v0.3.23 曾用于所有账号的旧硬编码值（源自一台真实设备），
	// 已触发腾讯风控，必须弃用：检测到账号绑定该值时应重新分配设备身份。
	legacySharedQimei36 = "40c13e04ccc4ffd286e095a9300015718618"

	envAppstoreQimei36     = "YYB_APPSTORE_QIMEI36"
	envAppstoreClientID    = "YYB_APPSTORE_CLIENT_ID"
	envAppstoreQimeiUUID42 = "YYB_APPSTORE_QIMEI_UUID42"
	envAppstoreFingerprint = "YYB_APPSTORE_QIMEI_FINGERPRINT"
	envAppstoreQimeiH38    = "YYB_APPSTORE_QIMEI_H38"
	envAppstoreQimeiQ36    = "YYB_APPSTORE_QIMEI_Q36"
)

// appstoreDeviceProfile 描述可选的“真实设备标识”覆盖（YYB_APPSTORE_* 环境变量）。
type appstoreDeviceProfile struct {
	Qimei36     string
	ClientID    string
	UUID42      string
	Fingerprint string
	H38         string
	Q36         string
}

// IsLegacySharedAppstoreQimei36 判断 qimei36 是否为已触发风控的旧共享值。
func IsLegacySharedAppstoreQimei36(q string) bool {
	return strings.EqualFold(strings.TrimSpace(q), legacySharedQimei36)
}

var (
	invalidAppstoreQimeiMu   sync.Mutex
	lastInvalidAppstoreQimei string
)

// IsPCAppstoreQimei36 判断 qimei36 是否为 PC 端 cpt=1 渠道签发的 3000 型设备
// 标识：36 位十六进制，第 25-28 位为类型段（"3000"=PC，"1000"=Web/移动端）。
// 网关（pcyyb_oauth/subscribe）对非 PC 型 qimei36 直接返回 403。
func IsPCAppstoreQimei36(q string) bool {
	s := normalizeAppstoreQimei36(q)
	if len(s) != 36 {
		return false
	}
	return s[24:28] == "3000"
}

func logIgnoredAppstoreQimeiEnv(raw, reason string) {
	key := raw + "|" + reason
	invalidAppstoreQimeiMu.Lock()
	if lastInvalidAppstoreQimei != key {
		lastInvalidAppstoreQimei = key
		log.Printf("yyb-appstore: 环境变量 %s %s，已忽略", envAppstoreQimei36, reason)
	}
	invalidAppstoreQimeiMu.Unlock()
}

// currentAppstoreProfile 读取环境变量中的真实设备标识；未配置、格式非法、命中旧共享值或非 PC 端 3000 型时返回零值。
func currentAppstoreProfile() appstoreDeviceProfile {
	raw := strings.TrimSpace(os.Getenv(envAppstoreQimei36))
	if raw == "" {
		return appstoreDeviceProfile{}
	}
	qimei := normalizeAppstoreQimei36(raw)
	if qimei == "" {
		logIgnoredAppstoreQimeiEnv(raw, "格式无效（需 36 位十六进制）")
		return appstoreDeviceProfile{}
	}
	if IsLegacySharedAppstoreQimei36(qimei) {
		logIgnoredAppstoreQimeiEnv(raw, "为已风控拉黑的旧共享默认值")
		return appstoreDeviceProfile{}
	}
	if !IsPCAppstoreQimei36(qimei) {
		logIgnoredAppstoreQimeiEnv(raw, "不是 PC 端 3000 型设备标识")
		return appstoreDeviceProfile{}
	}
	return appstoreDeviceProfile{
		Qimei36:     qimei,
		ClientID:    strings.TrimSpace(os.Getenv(envAppstoreClientID)),
		UUID42:      strings.ToLower(strings.TrimSpace(os.Getenv(envAppstoreQimeiUUID42))),
		Fingerprint: strings.ToLower(strings.TrimSpace(os.Getenv(envAppstoreFingerprint))),
		H38:         strings.ToLower(strings.TrimSpace(os.Getenv(envAppstoreQimeiH38))),
		Q36:         strings.ToLower(strings.TrimSpace(os.Getenv(envAppstoreQimeiQ36))),
	}
}

// RealAppstoreQimei36 返回环境变量 YYB_APPSTORE_QIMEI36 指定的 qimei36；
// 未设置或格式非法时返回空串。
func RealAppstoreQimei36() string {
	return currentAppstoreProfile().Qimei36
}

// realAppstoreQimei36 是包内使用的别名。
func realAppstoreQimei36() string { return RealAppstoreQimei36() }

// DerivedAppstoreQimei36 按 guid 派生账号独立的 36 位十六进制 qimei36：
// 同一账号（同一 guid）稳定不变，不同账号互不相同。
func DerivedAppstoreQimei36(guid string) string {
	return derivedQimei36(guid)
}

// EffectiveAppstoreQimei36 计算账号当前应使用的 qimei36：
//   - 配置了 YYB_APPSTORE_QIMEI36 时统一使用该真实设备值（guid 仍由调用方保持独立）；
//   - 否则复用账号绑定的 qimei36（旧共享值/空值除外），再退回到按 guid 派生。
func EffectiveAppstoreQimei36(guid, boundQimei string) string {
	if p := currentAppstoreProfile(); p.Qimei36 != "" {
		return p.Qimei36
	}
	q := normalizeAppstoreQimei36(boundQimei)
	if q == "" || IsLegacySharedAppstoreQimei36(q) || !IsPCAppstoreQimei36(q) {
		return derivedQimei36(guid)
	}
	return q
}

// appstoreDeviceCookies 返回应用宝设备身份 Cookie 集：
// 始终包含账号独立 guid 与当前 qimei36；当 qimei36 命中 YYB_APPSTORE_* 真实设备配置时，
// 追加该设备配套的灯塔 Cookie（_qimei_uuid42/_qimei_fingerprint/_qimei_h38/_qimei_q36）
// 与 yybClient-id，用于 wss 握手与 pcyyb_oauth 回调。
func appstoreDeviceCookies(guid, qimei string) []appstoreDeviceCookie {
	cookies := []appstoreDeviceCookie{
		{Name: "guid", Value: guid},
		{Name: "qimei36", Value: qimei},
	}
	p := currentAppstoreProfile()
	if p.Qimei36 == "" || !strings.EqualFold(p.Qimei36, strings.TrimSpace(qimei)) {
		return cookies
	}
	if p.UUID42 != "" {
		cookies = append(cookies, appstoreDeviceCookie{Name: "_qimei_uuid42", Value: p.UUID42})
	}
	if p.Fingerprint != "" {
		cookies = append(cookies, appstoreDeviceCookie{Name: "_qimei_fingerprint", Value: p.Fingerprint})
	}
	if p.H38 != "" {
		cookies = append(cookies, appstoreDeviceCookie{Name: "_qimei_h38", Value: p.H38})
	}
	if p.Q36 != "" {
		cookies = append(cookies, appstoreDeviceCookie{Name: "_qimei_q36", Value: p.Q36})
	}
	if p.ClientID != "" {
		cookies = append(cookies, appstoreDeviceCookie{Name: "yybClient-id", Value: p.ClientID})
	}
	return cookies
}

// appstoreDeviceCookie 是 wss 握手与回调请求携带的设备 Cookie 键值对。
type appstoreDeviceCookie struct {
	Name  string
	Value string
}
