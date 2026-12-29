package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"yyb_go/internal/pcmgr"
	"yyb_go/internal/store"
)

// WeChat Sport (wx.getWeRunData) is not a standalone CGI. It is an
// operateWxData call named webapi_getwerunstep_history. A PC/WMPF session that
// has never granted scope.werun gets JSAPI error -12000 "need confirm"; the
// client then answers with the two authorize CGIs below. Field layouts are
// taken from the WMPF runtime (flue.dll jsapi_cgi_request.cc) and LiteTalk's
// verified encoders.
const (
	jsAuthorizeCmdID        = 1157
	jsAuthorizeConfirmCmdID = 1158
)

var (
	jsAuthorizeURL        = []byte("/cgi-bin/mmbiz-bin/js-authorize")
	jsAuthorizeConfirmURL = []byte("/cgi-bin/mmbiz-bin/js-authorize-confirm")
	werunOperateJSON      = []byte(`{"api_name":"webapi_getwerunstep_history","with_credentials":true,"data":{}}`)
	werunScope            = "scope.werun"
)

// NeedConfirmError reports a JSAPI -12000 response that requires scope consent.
type NeedConfirmError struct {
	Code    int64
	Message string
}

func (e *NeedConfirmError) Error() string {
	return fmt.Sprintf("werun need confirm (errcode=%d msg=%s)", e.Code, e.Message)
}

func werunVersionType(hostAppID []byte) uint64 {
	if string(hostAppID) == pcmgr.HostAppID {
		return 1
	}
	return 0
}

func buildWerunOperatePlaintext(uin int64, appID string, hostAppID, sessDevice []byte) []byte {
	if len(sessDevice) == 0 {
		sessDevice = randomSessDevice()
	}
	body := make([]byte, 0, 220)
	body = append(body, pbLen(1, sessionInfo(uint32(uin), unifiedPCWindows, sessDevice))...)
	body = append(body, pbLen(2, []byte(appID))...)
	body = append(body, pbLen(3, werunOperateJSON)...)
	body = append(body, pbLen(4, nil)...)
	body = append(body, pbVar(5, 0)...)
	body = append(body, pbVar(6, werunVersionType(hostAppID))...)
	return buildJSAPIPlaintext(uin, appID, operateURL, operateCmdID, body, hostAppID, sessDevice)
}

// buildAuthorizePlaintext builds either JSAuthorizeRequest (1157) or
// JSAuthorizeConfirmRequest (1158). Both carry repeated scope in field 3.
// Confirm: 1 base, 2 appid, 3 scope, 4 opt (1 allow / 2 deny), 5 versionType, 6 ext.
// Authorize: 1 base, 2 appid, 3 scope, 4 versionType, 5 ext.
func buildAuthorizePlaintext(uin int64, appID string, scopes []string, confirm bool, opt uint32, hostAppID, sessDevice []byte) []byte {
	if len(sessDevice) == 0 {
		sessDevice = randomSessDevice()
	}
	ext := append(pbVar(2, 0), pbVar(3, 1)...)
	versionType := werunVersionType(hostAppID)
	body := make([]byte, 0, 160)
	body = append(body, pbLen(1, sessionInfo(uint32(uin), unifiedPCWindows, sessDevice))...)
	body = append(body, pbLen(2, []byte(appID))...)
	for _, s := range scopes {
		body = append(body, pbLen(3, []byte(s))...)
	}
	transURL, cmd := jsAuthorizeURL, uint64(jsAuthorizeCmdID)
	if confirm {
		body = append(body, pbVar(4, uint64(opt))...)
		body = append(body, pbVar(5, versionType)...)
		body = append(body, pbLen(6, ext)...)
		transURL, cmd = jsAuthorizeConfirmURL, jsAuthorizeConfirmCmdID
	} else {
		body = append(body, pbVar(4, versionType)...)
		body = append(body, pbLen(5, ext)...)
	}
	return buildJSAPIPlaintext(uin, appID, transURL, cmd, body, hostAppID, sessDevice)
}

// jsapiErrFromRaw extracts JSAPIBaseResponse{errcode=1,errmsg=2}. Newer
// runtime responses nest it under field 2 -> field 2; older ones place it
// directly under field 2.
func jsapiErrFromRaw(resp []byte) (int64, string) {
	if len(resp) == 0 {
		return 0, ""
	}
	top := pbParse(resp)
	sub, ok := top[2].([]byte)
	if !ok {
		return 0, ""
	}
	inner := pbParse(sub)
	if nested, ok := inner[2].([]byte); ok {
		m := pbParse(nested)
		if v, ok := m[1].(int64); ok {
			msg := ""
			if b, ok := m[2].([]byte); ok {
				msg = string(b)
			}
			if v != 0 || msg != "" {
				return v, msg
			}
		}
	}
	if v, ok := inner[1].(int64); ok {
		msg := ""
		if b, ok := inner[2].([]byte); ok {
			msg = string(b)
		}
		return v, msg
	}
	return 0, ""
}

// ExtractWerunCredentials pulls encryptedData/iv out of a successful
// JSOperateWxDataResponse. Field 3 ("Data") is normally a JSON document.
func ExtractWerunCredentials(raw []byte) (enc, iv, rawData string, ok bool) {
	top := pbParse(raw)
	data, _ := top[3].([]byte)
	var doc map[string]any
	if json.Unmarshal(data, &doc) == nil {
		enc, _ = doc["encryptedData"].(string)
		if enc == "" {
			enc, _ = doc["encrypted_data"].(string)
		}
		iv, _ = doc["iv"].(string)
		rawData, _ = doc["rawData"].(string)
	}
	if enc == "" || iv == "" {
		// Some builds return the JSON one level deeper; scan printable fields.
		var found map[string]any
		_ = walkJSONBytes(raw, &found)
		if found != nil {
			enc, _ = found["encryptedData"].(string)
			iv, _ = found["iv"].(string)
			rawData, _ = found["rawData"].(string)
		}
	}
	return enc, iv, rawData, enc != "" && iv != ""
}

func walkJSONBytes(raw []byte, out *map[string]any) error {
	// depth-limited scan of length-delimited protobuf strings for a JSON object
	var rec func(b []byte, depth int) bool
	rec = func(b []byte, depth int) bool {
		if depth > 4 || len(b) == 0 {
			return false
		}
		trim := strings.TrimSpace(string(b))
		if strings.HasPrefix(trim, "{") {
			var m map[string]any
			if json.Unmarshal([]byte(trim), &m) == nil {
				if _, ok := m["encryptedData"]; ok {
					*out = m
					return true
				}
				if _, ok := m["encrypted_data"]; ok {
					*out = m
					return true
				}
			}
		}
		f := pbParse(b)
		for _, v := range f {
			if sub, ok := v.([]byte); ok && rec(sub, depth+1) {
				return true
			}
		}
		return false
	}
	rec(raw, 0)
	return nil
}

func (p *Pool) werunOperate(ctx context.Context, st WmpfSession, appID string) ([]byte, error) {
	plain := buildWerunOperatePlaintext(st.Session.UIN, appID, st.Session.HostAppID, st.Device.SessDevice)
	env, err := buildTransferPacket(st.Session, plain)
	if err != nil {
		return nil, err
	}
	_, resp, err := p.sendEnvelope(ctx, st, env)
	if err != nil {
		return nil, wrapTimeoutStage("shortlink_exchange", err)
	}
	return resp, nil
}

func (p *Pool) callAuthorize(ctx context.Context, st WmpfSession, appID string, scopes []string, confirm bool, opt uint32) (int64, string, error) {
	plain := buildAuthorizePlaintext(st.Session.UIN, appID, scopes, confirm, opt, st.Session.HostAppID, st.Device.SessDevice)
	env, err := buildTransferPacket(st.Session, plain)
	if err != nil {
		return 0, "", err
	}
	_, resp, err := p.sendEnvelope(ctx, st, env)
	if err != nil {
		return 0, "", wrapTimeoutStage("shortlink_exchange", err)
	}
	code, msg := jsapiErrFromRaw(resp)
	return code, msg, nil
}

// GetWeRunData fetches the encrypted WeChat Sport payload. When the session
// needs scope.werun consent it answers the native authorize-confirm exchange
// itself, then retries the operate call once.
func (p *Pool) GetWeRunData(ctx context.Context, loginBuffer, appID string, accountID int64, tcpProxy string, fallbackDirect bool, expected ...*store.WechatAccount) (map[string]any, error) {
	return p.run(ctx, loginBuffer, accountID, tcpProxy, fallbackDirect, func(ctx context.Context, st WmpfSession) (map[string]any, error) {
		resp, err := p.werunOperate(ctx, st, appID)
		if err != nil {
			return nil, err
		}
		code, msg := jsapiErrFromRaw(resp)
		confirmed := false
		if code == -12000 || strings.Contains(strings.ToLower(msg), "need confirm") {
			scopes := []string{werunScope}
			// Step 1: js-authorize to materialise the pending scope request.
			authCode, authMsg, authErr := p.callAuthorize(ctx, st, appID, scopes, false, 0)
			if authErr != nil {
				return nil, fmt.Errorf("werun js-authorize transport: %w", authErr)
			}
			// Step 2: js-authorize-confirm with opt=1 (allow).
			confCode, confMsg, confErr := p.callAuthorize(ctx, st, appID, scopes, true, 1)
			if confErr != nil {
				return nil, fmt.Errorf("werun js-authorize-confirm transport: %w", confErr)
			}
			if confCode != 0 {
				return nil, fmt.Errorf("werun js-authorize-confirm rejected: errcode=%d msg=%s (authorize errcode=%d msg=%s)", confCode, confMsg, authCode, authMsg)
			}
			confirmed = true
			resp, err = p.werunOperate(ctx, st, appID)
			if err != nil {
				return nil, err
			}
			code, msg = jsapiErrFromRaw(resp)
		}
		if code != 0 {
			return nil, fmt.Errorf("werun operate failed: errcode=%d msg=%s (confirmed=%v)", code, msg, confirmed)
		}
		enc, iv, rawData, ok := ExtractWerunCredentials(resp)
		if !ok {
			return map[string]any{"errcode": 0, "confirmed": confirmed, "raw": parseRawResponse(nil, resp)}, nil
		}
		out := map[string]any{"errcode": 0, "encryptedData": enc, "iv": iv, "confirmed": confirmed}
		if rawData != "" {
			out["rawData"] = rawData
		}
		return out, nil
	}, expected...)
}
