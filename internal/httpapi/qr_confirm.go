package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"yyb_go/internal/gameassist"
	"yyb_go/internal/pcmgr"
	"yyb_go/internal/protocol"
	"yyb_go/internal/qr"
)

func isTerminalCallbackError(err error) bool {
	var callback *qr.AppstoreCallbackError
	if errors.As(err, &callback) {
		return true
	}
	var gaCallback *gameassist.CallbackError
	if errors.As(err, &gaCallback) {
		return true
	}
	var gaRejected *gameassist.ExchangeRejectedError
	return errors.As(err, &gaRejected)
}

func writeCallbackError(w http.ResponseWriter, err error) bool {
	var callback *qr.AppstoreCallbackError
	if errors.As(err, &callback) {
		// All four scan pages retry 409/502. Repeating an OAuth exchange is unsafe.
		data := map[string]any{
			"stage":                "appstore_oauth_callback",
			"retryable":            false,
			"upstream_http_status": callback.Status,
			"redirected":           callback.Redirected,
		}
		if callback.Code != 0 {
			data["upstream_code"] = callback.Code
		}
		writeRawJSON(w, http.StatusUnprocessableEntity, apiEnvelope{
			Code: http.StatusUnprocessableEntity, Msg: callback.Error(),
			Data: data,
		})
		return true
	}
	var gaCallback *gameassist.CallbackError
	if errors.As(err, &gaCallback) {
		hint := ""
		switch gaCallback.Code {
		case -105:
			hint = "（账号存在登录风险，需先用官方客户端确认账号状态）"
		case -107:
			hint = "（设备标识校验未通过或未授权）"
		case -109:
			hint = "（参数校验未通过）"
		}
		msg := fmt.Sprintf("手游助手授权回调被拒绝（HTTP %d", gaCallback.Status)
		if gaCallback.Code != 0 {
			msg += fmt.Sprintf("，code=%d", gaCallback.Code)
		}
		msg += "）" + hint + "，账号未保存（请重新扫码）"
		data := map[string]any{"stage": "gameassist_oauth_callback", "retryable": false, "upstream_http_status": gaCallback.Status, "upstream_code": gaCallback.Code}
		if gaCallback.Reason != "" {
			data["upstream_reason"] = gaCallback.Reason
		}
		writeRawJSON(w, http.StatusUnprocessableEntity, apiEnvelope{
			Code: http.StatusUnprocessableEntity,
			Msg:  msg,
			Data: data,
		})
		return true
	}
	var gaRejected *gameassist.ExchangeRejectedError
	if errors.As(err, &gaRejected) {
		writeRawJSON(w, http.StatusUnprocessableEntity, apiEnvelope{
			Code: http.StatusUnprocessableEntity,
			Msg:  fmt.Sprintf("手游助手授权换票被拒绝（code=%d），账号未保存（请重新扫码）", gaRejected.Code),
			Data: map[string]any{"stage": "gameassist_oauth_callback", "retryable": false, "upstream_code": gaRejected.Code},
		})
		return true
	}
	return false
}

func writeBufferError(w http.ResponseWriter, err error, scanOnly bool) {
	if writeCallbackError(w, err) {
		return
	}
	if scanOnly {
		writeError(w, http.StatusConflict, "buffer not ready: 地区代理授权尚未完成")
		return
	}
	writeError(w, http.StatusConflict, "buffer not ready: "+err.Error())
}

const (
	loginBufferRetryWindow = 8 * time.Second
	loginBufferRetryEvery  = 500 * time.Millisecond
)

// getLoginBufferWithRetry absorbs the short delay between WeChat reporting an
// authorized QR code and the login-buffer endpoint becoming readable. The
// account link is not consumed until this succeeds, so a transient 409 cannot
// leave the user with a half-completed scan that needs a manual retry.
func (a *App) getLoginBufferWithRetry(ctx context.Context, login *qrLoginSession) (protocol.LoginBufferResult, error) {
	result, err := login.Client.GetLoginBuffer(ctx, login.Session)
	if err == nil || !retryLoginBufferError(err) {
		return result, err
	}
	retryCtx, cancel := context.WithTimeout(ctx, loginBufferRetryWindow)
	defer cancel()
	ticker := time.NewTicker(loginBufferRetryEvery)
	defer ticker.Stop()
	for {
		select {
		case <-retryCtx.Done():
			return result, err
		case <-ticker.C:
			result, err = login.Client.GetLoginBuffer(retryCtx, login.Session)
			if err == nil || !retryLoginBufferError(err) {
				return result, err
			}
		}
	}
}

func retryLoginBufferError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// A freshly exchanged PCM login key can briefly reject the native buffer
	// call (observed code=6 on 2026-11-04 right after scanning, succeeding on
	// a manual retry a minute later). The retry re-issues the same buffer
	// request without rotating anything, so riding the window is safe.
	var bufferRejected *pcmgr.BufferRejectedError
	if errors.As(err, &bufferRejected) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "not authorized yet") ||
		strings.Contains(message, "buffer not ready") ||
		strings.Contains(message, "timeout")
}
