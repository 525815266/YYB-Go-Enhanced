package gameassist

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// 官方腾讯手游助手 PC 客户端回调 Cookie 特征（来自 6.10.7110.598 实机 HAR 对照）：
// syzs_oauth 除微信一次性 code 外，还校验 qrconnect 前已存在的整套 .qq.com 设备 Cookie。
// 缺 yybClient-id / _qimei_* / appid 等业务 Cookie，或携带随机伪造的 qimei36 时，
// 网关会在设备授权层直接返回 403 / -107 (RC_NO_AUTH_ERR)。
//
// 派生辅助 Cookie（_qimei_uuid42 / _qimei_fingerprint / _qimei_h38 / yybClient-id /
// nutty_uuid / pgv_pvid）按 guid 确定性生成：同一 guid 重试、重签与回调保持一致，
// 无需额外落库字段；核心 qimei36 由 snowflake 实签并与 guid 绑定。

const (
	// ClientVersion 与 CefViewUserAgent 中的 SYZSAppClient 版本严格一致。
	ClientVersion = "6.10.7110.598"
	// ClientChannel 为对应官方包的分发渠道号（6.10.7110.598 HAR 记录值）。
	ClientChannel = "1000282146"
	// QRReferer 是官方客户端打开 qrconnect 页时的来源页。
	QRReferer = "https://pc.syzs.qq.com/"
	// BrowserAccept 为官方 CEF 导航请求 Accept 头。
	BrowserAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"
)

func gaDerivedBytes(guid, label string, n int) []byte {
	out := make([]byte, 0, n)
	for counter := 0; len(out) < n; counter++ {
		sum := sha256.Sum256([]byte("yyb:gameassist-device:v1:" + strings.ToLower(strings.TrimSpace(guid)) + ":" + label + ":" + strconv.Itoa(counter)))
		out = append(out, sum[:]...)
	}
	return out[:n]
}

func gaDerivedHex(guid, label string, nChars int) string {
	b := gaDerivedBytes(guid, label, (nChars+1)/2)
	return hex.EncodeToString(b)[:nChars]
}

func gaDerivedUUID(guid, label string) string {
	b := gaDerivedBytes(guid, label, 16)
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return hex.EncodeToString(b[0:4]) + "-" +
		hex.EncodeToString(b[4:6]) + "-" +
		hex.EncodeToString(b[6:8]) + "-" +
		hex.EncodeToString(b[8:10]) + "-" +
		hex.EncodeToString(b[10:16])
}

// DeviceCookies 返回手游助手官方形态的 qq.com 设备 Cookie 集（键名精确匹配 HAR）。
func DeviceCookies(guid, qimei36 string) map[string]string {
	guid = strings.ToLower(strings.TrimSpace(guid))
	qimei36 = strings.ToLower(strings.TrimSpace(qimei36))
	out := map[string]string{
		"yybClient-id":       gaDerivedUUID(guid, "client-id"),
		"nutty_uuid":         gaDerivedUUID(guid, "nutty-uuid"),
		"pgv_pvid":           gaDerivedHex(guid, "pgv-pvid", 16),
		"_qimei_uuid42":      gaDerivedHex(guid, "qimei-uuid42", 42),
		"_qimei_fingerprint": gaDerivedHex(guid, "qimei-fp", 32),
		"_qimei_h38":         gaDerivedHex(guid, "qimei-h38", 38),
		"appid":              OAuthAppID,
		"syzs_prefix":        "",
		"login_from":         "platform_login",
		"login_method":       "fast_login",
		"pkgname":            "",
		"from_channel":       "",
		"channel":            ClientChannel,
		"wx_sdk_version":     "1.0.0.0",
		"androws_version":    ClientVersion,
		"logintype":          "",
		"openid":             "",
		"refreshtoken":       "",
		"nickname":           "",
		"head_img_url":       "",
		"scope":              "",
	}
	if guid != "" {
		out["guid"] = guid
	}
	if qimei36 != "" {
		out["qimei36"] = qimei36
	}
	return out
}
