package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/store"
)

// handleWxappOAuthAuthorize provides a compatible OAuthAuthorize endpoint
// accepting {ref, app_id, url} and returning {ret, code, redirect_url}.
func (a *App) handleWxappOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wxapp/OAuthAuthorize") {
		return
	}
	if !a.authorizeProtocol(w, r) {
		return
	}
	var body struct {
		Ref   string `json:"ref"`
		AppID string `json:"app_id"`
		URL   string `json:"url"`
	}
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	appID := strings.TrimSpace(body.AppID)
	redirectURI, scope, state := "", "", ""
	if raw := strings.TrimSpace(body.URL); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "url is not a valid authorization link")
			return
		}
		q := parsed.Query()
		if appID == "" {
			appID = strings.TrimSpace(q.Get("appid"))
		}
		redirectURI = strings.TrimSpace(q.Get("redirect_uri"))
		scope = strings.TrimSpace(q.Get("scope"))
		state = strings.TrimSpace(q.Get("state"))
	}
	if appID == "" || redirectURI == "" {
		writeError(w, http.StatusBadRequest, "app_id and url with appid+redirect_uri are required")
		return
	}
	payload := map[string]any{"redirect_uri": redirectURI}
	if scope != "" {
		payload["scope"] = scope
	}
	if state != "" {
		payload["state"] = state
	}
	inner, err := json.Marshal(map[string]any{"ref": strings.TrimSpace(body.Ref), "app_id": appID, "payload": payload})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req := r.Clone(r.Context())
	req.URL.Path = "/wx/h5code"
	req.URL.RawPath = ""
	req.Body = io.NopCloser(bytes.NewReader(inner))
	req.ContentLength = int64(len(inner))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.callWXApp(rec, withWXOperation(req, eventlog.OpH5Code), false, a.invokeH5Code)

	var envelope struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			OpenID  string         `json:"openid"`
			Account map[string]any `json:"account"`
			Result  map[string]any `json:"result"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	if rec.Code != http.StatusOK || envelope.Code != 0 || envelope.Data.Result == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	code := stringFromAny(envelope.Data.Result["code"])
	gotState := stringFromAny(envelope.Data.Result["state"])
	if gotState == "" {
		gotState = state
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"openid":  envelope.Data.OpenID,
		"account": envelope.Data.Account,
		"result": map[string]any{
			"ret":          0,
			"code":         code,
			"state":        gotState,
			"scope":        envelope.Data.Result["scope"],
			"redirect_url": appendH5Callback(redirectURI, code, gotState),
			"mode":         envelope.Data.Result["mode"],
		},
	})
}

// appendH5Callback builds the business callback URL with code and state added
// to the redirect_uri's existing query (informational; scripts normally read
// result.code directly).
func appendH5Callback(redirectURI, code, state string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// handleWxappAccounts exposes the account list to token-authenticated scripts
// that used the PCMgr panel's GET /accounts (same public shape, data is the
// array). Browser-only routes keep their session requirement unchanged.
func (a *App) handleWxappAccounts(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/wxapp/accounts" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !a.authorizeProtocol(w, r) {
		return
	}
	accounts, err := a.visibleAccounts(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]store.AccountPublic, 0, len(accounts))
	for _, acc := range accounts {
		out = append(out, a.enrichAccountPublic(acc))
	}
	writeJSON(w, http.StatusOK, out)
}
