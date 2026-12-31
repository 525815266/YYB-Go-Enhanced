package protocol

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"yyb_go/internal/doh"
	"yyb_go/internal/pcmgr"
	"yyb_go/internal/qbbrowser"
)

var ErrMissingRefreshToken = errors.New("missing refresh token")

// ErrCredentialRenewalUnsupported must not be recorded as a successful renewal.
var ErrCredentialRenewalUnsupported = errors.New("channel has no verified credential renewal; existing protocol session may still be usable")

type RefreshRejectedError struct {
	Code      int
	Message   string
	Operation string
}

func (e *RefreshRejectedError) Error() string {
	return fmt.Sprintf("refresh failed: code=%d msg=%s", e.Code, e.Message)
}

// LoginBufferRejectedError identifies a business rejection from the login
// buffer endpoint, separate from proxy, HTTP and JSON decoding failures.
type LoginBufferRejectedError struct {
	Code    int
	Message string
}

func (e *LoginBufferRejectedError) Error() string {
	return fmt.Sprintf("login_buffer failed: code=%d msg=%s", e.Code, e.Message)
}

const (
	yybHost         = "https://yybadaccess.3g.qq.com"
	loginBufferURL  = yybHost + "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth"
	refreshTokenURL = yybHost + "/pc_yyb_auth/pcyyb_refresh_token_auth"
	mainRefreshURL  = yybHost + "/pc_yyb/pcyyb_refresh_token"
	checkLoginURL   = yybHost + "/pc_yyb/pcyyb_check_login"
	userInfoURL     = yybHost + "/pc_yyb/pcyyb_get_user_info"
	loginBusinessID = "pc_yyb_auth"
	loginAccessKey  = "wgrdg373hy26ww2"

	// GameAssist credentials are issued under the syzslogin business and are
	// refreshed and checked on their own v3 endpoints. The official client calls
	// /v3/syzs_refresh_token and /v3/syzs_check_login signed with syzsAccessKey,
	// and exchanges login_buffer via /v3/syzs_get_wx_login_buffer_auth under
	// syzslogin_auth (user_type=1). The gateway validates loginType strictly as
	// uppercase ("WX").
	syzsLoginBufferURL = yybHost + "/v3/syzs_get_wx_login_buffer_auth"
	syzsRefreshURL     = yybHost + "/v3/syzs_refresh_token"
	syzsCheckLoginURL  = yybHost + "/v3/syzs_check_login"
	syzsUserInfoURL    = yybHost + "/v3/get_user_info"
	syzsBusinessID     = "syzslogin"
	syzsAccessKey      = "syzslogin"
	syzsAuthBusinessID = "syzslogin_auth"
	syzsAuthAccessKey  = "b33c215aeed11ecafdd81f1aaafee732"
)

type LoginBufferCredentials struct {
	Provider               string                `json:"provider,omitempty"`
	PCMgr                  pcmgr.Credentials     `json:"pcmgr,omitempty"`
	QBBrowser              qbbrowser.Credentials `json:"qbbrowser,omitempty"`
	OpenID                 string                `json:"openid"`
	AccessToken            string                `json:"accesstoken"`
	RefreshToken           string                `json:"refreshtoken"`
	RefreshTokenObservedAt int64                 `json:"refresh_token_observed_at"`
	RefreshBusinessID      string                `json:"refresh_business_id"`
	LoginType              string                `json:"logintype"`
	Nickname               string                `json:"nickname"`
	ExpiresAt              int64                 `json:"expires_at"`
	ExpiresIn              int64                 `json:"expires_in"`
	ExpirySource           string                `json:"expiry_source,omitempty"`
	// DeviceGUID / DeviceQimei36 为应用宝渠道持久化绑定的账号独立设备标识。
	DeviceGUID    string `json:"device_guid,omitempty"`
	DeviceQimei36 string `json:"device_qimei36,omitempty"`
}

func CredentialsFromMap(m map[string]any) LoginBufferCredentials {
	expiresIn := defaultInt64(int64FromMap(m, "expires_in"), 7200)
	expiresAt := int64FromMap(m, "expires_at")
	if expiresAt <= 0 {
		if refreshedAt := int64FromMap(m, "refresh_refreshed_at"); refreshedAt > 0 {
			expiresAt = refreshedAt + expiresIn
		}
	}
	expirySource := stringFromMap(m, "expiry_source")
	if stringFromMap(m, "provider") == "gameassist" && expirySource == "" && expiresIn == 30*86400 && expiresAt > 0 {
		// Older releases confused the scan window with the access refresh
		// schedule. Correct that default in memory without renewing the token
		// or moving its original issuance time forward.
		expiresAt = expiresAt - expiresIn + 7200
		expiresIn = 7200
		expirySource = "legacy_schedule"
	}
	if provider := stringFromMap(m, "provider"); provider == "ldplayer" {
		expiresIn, expiresAt = 0, 0
	}
	var pc pcmgr.Credentials
	if value, ok := m["pcmgr"]; ok {
		raw, _ := json.Marshal(value)
		_ = json.Unmarshal(raw, &pc)
	}
	var qb qbbrowser.Credentials
	if value, ok := m["qbbrowser"]; ok {
		raw, _ := json.Marshal(value)
		_ = json.Unmarshal(raw, &qb)
	}
	if stringFromMap(m, "provider") == "qbbrowser" {
		// Only a native WXAuth response supplies a usable refresh chain and
		// an upstream schedule. Browser-only ctk imports still have no expiry.
		expiresIn, expiresAt = int64FromMap(m, "expires_in"), int64FromMap(m, "expires_at")
		if !qb.CanRefresh() {
			expiresIn, expiresAt = 0, 0
		}
	}
	return LoginBufferCredentials{
		Provider: stringFromMap(m, "provider"), PCMgr: pc, QBBrowser: qb,
		OpenID:                 stringFromMap(m, "openid"),
		AccessToken:            stringFromMap(m, "accesstoken"),
		RefreshToken:           stringFromMap(m, "refreshtoken"),
		RefreshTokenObservedAt: int64FromMap(m, "refresh_token_observed_at"),
		RefreshBusinessID:      stringFromMap(m, "refresh_business_id"),
		LoginType:              normalizeLoginType(stringFromMap(m, "logintype")),
		Nickname:               stringFromMap(m, "nickname"),
		ExpiresAt:              expiresAt,
		ExpiresIn:              expiresIn,
		ExpirySource:           expirySource,
		DeviceGUID:             stringFromMap(m, "device_guid"),
		DeviceQimei36:          stringFromMap(m, "device_qimei36"),
	}
}

func (c LoginBufferCredentials) ToMap() map[string]any {
	expiresIn := defaultInt64(c.ExpiresIn, 7200)
	if c.Provider == "ldplayer" || c.Provider == "qbbrowser" && !c.QBBrowser.CanRefresh() {
		c.ExpiresAt, expiresIn = 0, 0
	} else if c.Provider == "qbbrowser" {
		expiresIn = c.ExpiresIn
	}
	result := map[string]any{
		"openid":                    c.OpenID,
		"accesstoken":               c.AccessToken,
		"refreshtoken":              c.RefreshToken,
		"refresh_token_observed_at": c.RefreshTokenObservedAt,
		"refresh_business_id":       c.RefreshBusinessID,
		"logintype":                 normalizeLoginType(c.LoginType),
		"nickname":                  c.Nickname,
		"expires_at":                c.ExpiresAt,
		"expires_in":                expiresIn,
		"refresh_refreshed_at":      time.Now().Unix(),
	}
	if c.Provider != "" {
		result["provider"] = c.Provider
	}
	if c.ExpirySource != "" {
		result["expiry_source"] = c.ExpirySource
	}
	if c.Provider == "pcmgr" {
		result["pcmgr"] = c.PCMgr
	}
	if c.Provider == "qbbrowser" {
		result["qbbrowser"] = c.QBBrowser
	}
	if c.DeviceGUID != "" {
		result["device_guid"] = c.DeviceGUID
	}
	if c.DeviceQimei36 != "" {
		result["device_qimei36"] = c.DeviceQimei36
	}
	return result
}

// ToMapForScan serializes credentials captured from a successful QR scan.
// The 30-day window is the scan/authorization window, not the time at which a
// legacy account happens to be refreshed by keepalive. Keeping this explicit
// prevents old records without lifecycle metadata from being backfilled with
// a misleading "scanned just now" timestamp.
func (c LoginBufferCredentials) ToMapForScan() map[string]any {
	if c.RefreshToken != "" && c.RefreshTokenObservedAt <= 0 {
		c.RefreshTokenObservedAt = time.Now().Unix()
	}
	return c.ToMap()
}

func (c LoginBufferCredentials) Expired(skew time.Duration) bool {
	if c.Provider == "pcmgr" {
		return c.PCMgr.Validate() != nil
	}
	if c.Provider == "qbbrowser" {
		return c.QBBrowser.Validate() != nil || c.QBBrowser.CanRefresh() && c.ExpiresAt > 0 && time.Now().Add(skew).Unix() >= c.ExpiresAt
	}
	if c.Provider == "ldplayer" {
		return false // 雷电渠道由上游撤销决定，无本地过期语义
	}
	return time.Now().Add(skew).Unix() >= c.ExpiresAt
}

type LoginBufferResult struct {
	LoginBuffer string
	Credentials LoginBufferCredentials
	Refreshed   bool
}

type LoginBufferClient struct {
	httpClient *http.Client
	timeout    time.Duration
}

func NewLoginBufferClient(timeout time.Duration) *LoginBufferClient {
	// 保留环境代理配置的同时启用 DNS 污染时的 DoH 回退（覆盖 kde.qq.com 等被广告规则拦截的网关）。
	return NewLoginBufferClientWithHTTPClient(&http.Client{Timeout: timeout, Transport: doh.WrapTransport(nil)}, timeout)
}

func NewLoginBufferClientWithHTTPClient(httpClient *http.Client, timeout time.Duration) *LoginBufferClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	return &LoginBufferClient{
		httpClient: httpClient,
		timeout:    timeout,
	}
}

// HTTPClient exposes the underlying client for sibling gateways (e.g. the
// QQ Browser buffer exchange) that share the proxy and timeout policy.
func (c *LoginBufferClient) HTTPClient() *http.Client { return c.httpClient }

func (c *LoginBufferClient) FetchLoginBuffer(ctx context.Context, creds LoginBufferCredentials) (string, error) {
	if creds.Provider == "pcmgr" {
		return pcmgr.FetchBuffer(ctx, c.httpClient, creds.PCMgr)
	}
	if creds.Provider == "qbbrowser" {
		return qbbrowser.FetchBuffer(ctx, c.httpClient, creds.QBBrowser)
	}
	if creds.Provider == "ldplayer" {
		// 雷电渠道 buffer 已在 acc.LoginBuffer；FetchLoginBuffer 对它没有意义
		//（没有中间凭据层可刷新），调用方应使用会话恢复或重扫。
		return "", errors.New("LDPlayer buffer is single-shot; re-scan required")
	}
	// gameassist shares the YYB request path: GameAssist is an Androws rebuild
	// with the same WMPF host identity, only the credential issuance differs.
	if creds.Provider != "" && creds.Provider != "appstore" && creds.Provider != "gameassist" && creds.Provider != "qbbrowser" {
		return "", fmt.Errorf("unsupported credential provider %q", creds.Provider)
	}
	endpoint, business, accessKey, userType := loginBufferURL, loginBusinessID, loginAccessKey, 0
	if creds.Provider == "gameassist" {
		endpoint, business, accessKey, userType = syzsLoginBufferURL, syzsAuthBusinessID, syzsAuthAccessKey, 1
	}
	body, err := json.Marshal(loginBufferRequest{
		ExtInfo: loginExtInfo{
			ListS: loginListS{
				UnionID:     loginValueString{Value: []string{creds.OpenID}},
				UserID:      loginValueString{Value: []string{creds.OpenID}},
				AccessToken: loginValueString{Value: []string{creds.AccessToken}},
			},
			ListI: loginListI{UserType: loginValueInt{Value: []int{userType}}},
		},
	})
	if err != nil {
		return "", err
	}
	ts, nonce := timestampMS(), nonce4()
	var data loginCredentialResponse
	if err = c.requestJSON(ctx, http.MethodPost, endpoint, body, map[string]string{
		"Content-Type":          "application/json",
		"Ual-Access-Businessid": business,
		"Ual-Access-Timestamp":  ts,
		"Ual-Access-Nonce":      nonce,
		"Ual-Access-Signature":  sign(string(body), nonce, ts, accessKey),
		"Cookie":                fmt.Sprintf("openid=%s; accesstoken=%s; refreshtoken=%s", creds.OpenID, creds.AccessToken, creds.RefreshToken),
	}, &data); err != nil {
		return "", err
	}
	code, err := credentialResponseCode(data.Code)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", &LoginBufferRejectedError{Code: code, Message: redactCredentials(fmt.Sprint(data.Message), creds)}
	}
	var values []string
	for _, candidate := range [][]string{
		stringSlicePath(data.ExtInfo, "list_s", "login_buffer", "value"),
		stringSlicePath(data.ExtInfoCamel, "listS", "login_buffer", "value"),
		stringSlicePath(data.ExtInfoCamel, "list_s", "login_buffer", "value"),
		stringSlicePath(data.ExtInfo, "listS", "login_buffer", "value"),
	} {
		if len(candidate) > 0 && candidate[0] != "" {
			values = candidate
			break
		}
	}
	if len(values) == 0 || values[0] == "" {
		return "", fmt.Errorf("login_buffer response is empty")
	}
	return values[0], nil
}

func (c *LoginBufferClient) RefreshCredentials(ctx context.Context, creds LoginBufferCredentials) (LoginBufferCredentials, error) {
	if creds.Provider == "pcmgr" {
		pc, err := pcmgr.Renew(ctx, c.httpClient, creds.PCMgr)
		if err != nil {
			return LoginBufferCredentials{}, err
		}
		creds.PCMgr = pc
		creds.ExpiresAt = pc.NextRenewAt()
		creds.ExpiresIn = creds.ExpiresAt - pc.RenewedAt
		return creds, nil
	}
	if creds.Provider == "qbbrowser" && creds.QBBrowser.CanRefresh() {
		result, err := qbbrowser.Refresh(ctx, c.httpClient, creds.QBBrowser)
		if err != nil {
			var rejected *qbbrowser.AuthError
			if errors.As(err, &rejected) {
				message := "QQBrowser WeChat refresh rejected"
				if rejected.Reauthorize {
					message = "invalid refresh_token; re-scan required"
				}
				return LoginBufferCredentials{}, &RefreshRejectedError{Code: int(rejected.Code), Message: message, Operation: "qbbrowser_wx_refresh"}
			}
			return LoginBufferCredentials{}, err
		}
		creds.QBBrowser = result.Credentials
		creds.AccessToken, creds.RefreshToken = result.Credentials.QBAccessToken, result.Credentials.WXRefreshToken
		creds.ExpiresIn, creds.ExpiresAt = result.ExpiresIn, 0
		if result.ExpiresIn > 0 {
			creds.ExpiresAt = time.Now().Unix() + result.ExpiresIn
		}
		creds.ExpirySource = "upstream"
		return creds, nil
	}
	if creds.Provider == "qbbrowser" || creds.Provider == "ldplayer" {
		return LoginBufferCredentials{}, ErrCredentialRenewalUnsupported
	}
	if creds.Provider != "" && creds.Provider != "appstore" && creds.Provider != "gameassist" && creds.Provider != "qbbrowser" {
		return LoginBufferCredentials{}, fmt.Errorf("unsupported credential provider %q", creds.Provider)
	}
	if creds.Provider == "gameassist" {
		return c.refreshGameAssist(ctx, creds)
	}
	// QR credentials come from /pc_yyb/pcyyb_oauth, including legacy records
	// without a source marker. wxapp's separate authorization uses _auth.
	business, endpoint, key := "pc_yyb", mainRefreshURL, ""
	if creds.RefreshBusinessID == loginBusinessID {
		business, endpoint, key = loginBusinessID, refreshTokenURL, loginAccessKey
	} else if creds.RefreshBusinessID != "" && creds.RefreshBusinessID != business {
		return LoginBufferCredentials{}, fmt.Errorf("unsupported credential refresh business")
	}
	refreshed, err := c.requestCredentials(ctx, creds, endpoint, business, key)
	var rejected *RefreshRejectedError
	if business == "pc_yyb" && errors.As(err, &rejected) && rejected.Code == -109 && ctx.Err() == nil {
		// -109 is a wrapper, not proof of revocation. Official check-login may
		// recover/rotate credentials or expose the underlying WeChat rejection.
		checked, checkErr := c.CheckLogin(ctx, creds)
		if checkErr == nil {
			return checked, nil
		}
		return LoginBufferCredentials{}, fmt.Errorf("%w; check login: %w", err, checkErr)
	}
	return refreshed, err
}

func (c *LoginBufferClient) CheckLogin(ctx context.Context, creds LoginBufferCredentials) (LoginBufferCredentials, error) {
	if creds.Provider == "gameassist" {
		return c.requestCredentials(ctx, creds, syzsCheckLoginURL, syzsBusinessID, syzsAccessKey)
	}
	return c.requestCredentials(ctx, creds, checkLoginURL, "pc_yyb", "")
}

// refreshGameAssist renews GameAssist credentials on the syzs endpoints.
// check-login only verifies token validity without extending the lifetime, so
// responses that do not rotate tokens must keep the original expiry schedule.
func (c *LoginBufferClient) refreshGameAssist(ctx context.Context, creds LoginBufferCredentials) (LoginBufferCredentials, error) {
	refreshed, err := c.requestCredentials(ctx, creds, syzsRefreshURL, syzsBusinessID, syzsAccessKey)
	var rejected *RefreshRejectedError
	if errors.As(err, &rejected) && rejected.Code == -109 && ctx.Err() == nil {
		checked, checkErr := c.CheckLogin(ctx, creds)
		if checkErr == nil {
			if checked.AccessToken == creds.AccessToken && checked.RefreshToken == creds.RefreshToken {
				// No rotation: keep the schedule the last real refresh set.
				checked.ExpiresAt = creds.ExpiresAt
				checked.ExpiresIn = creds.ExpiresIn
				checked.ExpirySource = creds.ExpirySource
			}
			return checked, nil
		}
		return LoginBufferCredentials{}, fmt.Errorf("%w; check login: %w", err, checkErr)
	}
	return refreshed, err
}

func (c *LoginBufferClient) requestCredentials(ctx context.Context, creds LoginBufferCredentials, endpoint, business, key string) (LoginBufferCredentials, error) {
	if creds.RefreshToken == "" {
		return LoginBufferCredentials{}, ErrMissingRefreshToken
	}
	expectedLoginType := normalizeLoginType(creds.LoginType)
	body, err := json.Marshal(refreshTokenRequest{UserInfo: refreshTokenUserInfo{
		OpenID:       creds.OpenID,
		RefreshToken: creds.RefreshToken,
		AccessToken:  creds.AccessToken,
		LoginType:    expectedLoginType,
	}})
	if err != nil {
		return LoginBufferCredentials{}, err
	}
	ts, nonce := timestampMS(), nonce4()
	var data loginCredentialResponse
	if err = c.requestJSON(ctx, http.MethodPost, endpoint, body, map[string]string{
		"Content-Type":          "application/json",
		"Ual-Access-Businessid": business,
		"Ual-Access-Timestamp":  ts,
		"Ual-Access-Nonce":      nonce,
		"Ual-Access-Signature":  sign(string(body), nonce, ts, key),
	}, &data); err != nil {
		return LoginBufferCredentials{}, err
	}
	code, err := credentialResponseCode(data.Code)
	if err != nil {
		return LoginBufferCredentials{}, err
	}
	if code != 0 {
		operation := "refresh_token"
		if endpoint == checkLoginURL || endpoint == syzsCheckLoginURL {
			operation = "check_login"
		}
		return LoginBufferCredentials{}, &RefreshRejectedError{Code: code, Message: redactCredentials(fmt.Sprint(data.Message), creds), Operation: operation}
	}
	info := data.UserInfo
	if info == nil {
		// The syzs endpoints answer in camelCase.
		info = data.UserInfoCamel
	}
	if openID := firstString(info, "open_id", "openId"); openID != "" && openID != creds.OpenID {
		return LoginBufferCredentials{}, fmt.Errorf("credential response account mismatch")
	}
	if loginType := firstString(info, "login_type", "loginType"); loginType != "" && !strings.EqualFold(loginType, expectedLoginType) {
		return LoginBufferCredentials{}, fmt.Errorf("credential response login type mismatch")
	}
	expiresIn := firstInt64(info, "expires_in", "expiresIn")
	refreshed := creds
	refreshed.ExpirySource = "upstream"
	if expiresIn <= 0 {
		expiresIn = 7200
		refreshed.ExpirySource = "fallback"
	}
	refreshed.RefreshBusinessID = business
	refreshed.LoginType = expectedLoginType
	refreshed.AccessToken = firstString(info, "access_token", "accessToken")
	if rt := firstString(info, "refresh_token", "refreshToken"); rt != "" && rt != refreshed.RefreshToken {
		refreshed.RefreshToken = rt
	}
	refreshed.ExpiresIn = expiresIn
	refreshed.ExpiresAt = time.Now().Unix() + expiresIn
	if refreshed.AccessToken == "" && business == syzsBusinessID && syzsUserInfoPresent(info) {
		// The official client only moves the expiry on a syzs refresh and keeps
		// its tokens, so an answer that carries user info without a new access
		// token renews the one we hold.
		refreshed.AccessToken = creds.AccessToken
	}
	if refreshed.AccessToken == "" {
		return LoginBufferCredentials{}, fmt.Errorf("refresh response missing access_token")
	}
	return refreshed, nil
}

func (c *LoginBufferClient) RefreshLoginBuffer(ctx context.Context, creds LoginBufferCredentials) (LoginBufferResult, error) {
	refreshed, err := c.RefreshCredentials(ctx, creds)
	if err != nil {
		return LoginBufferResult{}, err
	}
	lb, err := c.FetchLoginBuffer(ctx, refreshed)
	if err != nil {
		return LoginBufferResult{Credentials: refreshed, Refreshed: true}, err
	}
	return LoginBufferResult{LoginBuffer: lb, Credentials: refreshed, Refreshed: true}, nil
}

func (c *LoginBufferClient) FetchUserInfo(ctx context.Context, creds LoginBufferCredentials) (map[string]any, error) {
	if creds.Provider == "pcmgr" {
		return map[string]any{"nickname": creds.PCMgr.Nickname, "headimgurl": creds.PCMgr.Avatar, "unionid": creds.PCMgr.UnionID}, nil
	}
	if creds.Provider == "qbbrowser" {
		return map[string]any{"nickname": creds.QBBrowser.Nickname, "openid": creds.OpenID, "unionid": creds.QBBrowser.UnionID}, nil
	}
	if creds.Provider == "ldplayer" {
		return map[string]any{"openid": creds.OpenID}, nil
	}
	ts, nonce := timestampMS(), nonce4()
	endpoint, business, accessKey, loginTypeHeader := userInfoURL, "pc_yyb", "", "2"
	if creds.Provider == "gameassist" {
		endpoint, business, accessKey = syzsUserInfoURL, syzsBusinessID, syzsAccessKey
		if normalizeLoginType(creds.LoginType) == "QC" {
			loginTypeHeader = "1"
		}
	}
	var data map[string]any
	err := c.requestJSON(ctx, http.MethodGet, endpoint, nil, map[string]string{
		"Ual-Access-Access-Token": creds.AccessToken,
		"Ual-Access-Login-Type":   loginTypeHeader,
		"Ual-Access-Openid":       creds.OpenID,
		"Ual-Access-Businessid":   business,
		"Ual-Access-Guid":         "web",
		"Ual-Access-Nonce":        nonce,
		"Ual-Access-Requestid":    fmt.Sprintf("%d", rand.Intn(9000)+1000),
		"Ual-Access-Signature":    sign("", nonce, ts, accessKey),
		"Ual-Access-Timestamp":    ts,
	}, &data)
	if err != nil {
		if creds.Provider == "gameassist" {
			// GameAssist credentials are issued by the syzs business; when the
			// pc_yyb user-info endpoint will not take them, degrade to the
			// locally captured profile instead of failing the caller.
			return gameAssistLocalProfile(creds), nil
		}
		return nil, err
	}
	// The user-info endpoint surfaces business rejections as a code-carrying
	// map rather than an error. Only gameassist needs to degrade on it: its
	// tokens come from a different business than pc_yyb.
	if creds.Provider == "gameassist" && businessRejection(data) {
		return gameAssistLocalProfile(creds), nil
	}
	return data, nil
}

func gameAssistLocalProfile(creds LoginBufferCredentials) map[string]any {
	return map[string]any{"nickname": creds.Nickname, "openid": creds.OpenID, "logintype": defaultString(creds.LoginType, "WX")}
}

func businessRejection(data map[string]any) bool {
	switch v := data["code"].(type) {
	case float64:
		return v != 0
	case int:
		return v != 0
	case string:
		return v != "" && v != "0"
	}
	return false
}

func (c *LoginBufferClient) requestJSON(ctx context.Context, method, url string, body []byte, headers map[string]string, out any) error {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Error bodies can echo the submitted access/refresh tokens. Keep the
		// HTTP status without copying an untrusted response into logs or APIs.
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err = json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode JSON: %w", err)
	}
	return nil
}

func redactCredentials(message string, creds LoginBufferCredentials) string {
	for _, secret := range []string{creds.AccessToken, creds.RefreshToken, creds.OpenID} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	return message
}

type loginBufferRequest struct {
	ExtInfo loginExtInfo `json:"extInfo"`
}
type loginExtInfo struct {
	ListS loginListS `json:"listS"`
	ListI loginListI `json:"listI"`
}
type loginListS struct {
	UnionID     loginValueString `json:"unionid"`
	UserID      loginValueString `json:"user_id"`
	AccessToken loginValueString `json:"access_token"`
}
type loginListI struct {
	UserType loginValueInt `json:"user_type"`
}
type loginValueString struct {
	Value []string `json:"value"`
}
type loginValueInt struct {
	Value []int `json:"value"`
}
type refreshTokenRequest struct {
	UserInfo refreshTokenUserInfo `json:"userInfo"`
}
type refreshTokenUserInfo struct {
	OpenID       string `json:"openId"`
	RefreshToken string `json:"refreshToken"`
	AccessToken  string `json:"accessToken"`
	LoginType    string `json:"loginType"`
}

type loginCredentialResponse struct {
	Code     json.RawMessage `json:"code"`
	Message  any             `json:"msg"`
	UserInfo map[string]any  `json:"user_info"`
	ExtInfo  map[string]any  `json:"ext_info"`
	// The syzs endpoints name the user info and extInfo objects in camelCase.
	UserInfoCamel map[string]any `json:"userInfo"`
	ExtInfoCamel  map[string]any `json:"extInfo"`
}

func timestampMS() string {
	return fmt.Sprintf("%d", time.Now().UnixMilli())
}

func nonce4() string {
	return fmt.Sprintf("%d", rand.Intn(10000))
}

func sign(body, nonce, ts, key string) string {
	sum := md5.Sum([]byte(body + ts + key + nonce))
	return hex.EncodeToString(sum[:])
}

func stringSlicePath(m map[string]any, path ...string) []string {
	var cur any = m
	for _, p := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[p]
	}
	arr, ok := cur.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// syzsUserInfoPresent reports whether a syzs answer carries any user info this
// code understands. An empty object, or one with unknown keys only, is not
// evidence that the gateway renewed anything.
func syzsUserInfoPresent(info map[string]any) bool {
	return firstString(info, "open_id", "openId") != "" || firstString(info, "refresh_token", "refreshToken") != "" || firstInt64(info, "expires_in", "expiresIn") != 0
}

// firstString returns the first non-empty string among the given keys, so one
// reader serves the snake_case pc_yyb answers and the camelCase syzs answers.
func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s := stringFromMap(m, key); s != "" {
			return s
		}
	}
	return ""
}

// firstInt64 reads the first non-zero number among the given keys. The syzs
// gateway sends expiresIn as a string ("7200"), so numeric strings count too.
func firstInt64(m map[string]any, keys ...string) int64 {
	for _, key := range keys {
		if n := int64FromMap(m, key); n != 0 {
			return n
		}
		if s, ok := m[key].(string); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil && n != 0 {
				return n
			}
		}
	}
	return 0
}

func int64FromMap(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	default:
		return 0
	}
}

func credentialResponseCode(raw json.RawMessage) (int, error) {
	// Preserve the JSON representation: truncating a float or defaulting a
	// missing/unrecognized value to zero would turn a rejection into success.
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, fmt.Errorf("credential response code must be an integer")
	}
	code, err := strconv.ParseInt(number.String(), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("credential response code must be an integer")
	}
	return int(code), nil
}

func normalizeLoginType(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return "WX"
	}
	return s
}

func defaultString(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func defaultInt64(v, def int64) int64 {
	if v == 0 {
		return def
	}
	return v
}
