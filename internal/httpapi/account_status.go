package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/store"
)

// handleAccountStatus lets an operator resolve an inconclusive account check.
// Expired accounts remain visible locally, while their QingLong bindings and
// cached sessions are removed so scripts cannot call them accidentally.
func (a *App) handleAccountStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if a.auth != nil && !requireAdmin(w, r) {
		return
	}
	var body struct {
		Ref       string `json:"ref"`
		AccountID *int64 `json:"account_id"`
		Status    string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.Status != "alive" && body.Status != "expired" {
		writeError(w, http.StatusBadRequest, "status must be alive or expired")
		return
	}
	recordAccountOperation(r.Context(), nil, "account_lookup")
	var acc *store.WechatAccount
	var ok bool
	if body.AccountID != nil {
		if *body.AccountID <= 0 || body.Ref != "" {
			writeError(w, http.StatusBadRequest, "请仅指定一个有效账号 ID")
			return
		}
		acc, ok = a.resolveVisibleAccountID(w, r, *body.AccountID)
	} else {
		acc, ok = a.resolveAccountRef(w, r, body.Ref)
	}
	if !ok {
		return
	}
	unlock := a.lockAccountChange(w, r, acc)
	if unlock == nil {
		return
	}
	defer unlock()
	if acc.SessionOnly() && body.Status == "alive" {
		writeError(w, http.StatusConflict, "授权已被拒绝，请重新扫码；不能手动改为仍有效")
		return
	}
	if err := a.setAccountStatus(r.Context(), acc.ID, body.Status); err != nil {
		recordAccountOperation(r.Context(), acc, "account_status")
		writeError(w, http.StatusInternalServerError, "更新本地账号状态失败")
		return
	}
	cleanup := qingLongAccountCleanup{Status: "skipped"}
	if body.Status == "expired" {
		var err error
		cleanup, err = a.cleanupAccountFromQingLong(r.Context(), acc)
		if err == nil {
			if err = a.db.ForgetAccountScriptJobs(r.Context(), cleanup.jobs); err != nil {
				cleanup.stage = "job_unlink"
			}
		}
		if err != nil {
			recordAccountOperation(r.Context(), acc, cleanup.stage)
			status := http.StatusInternalServerError
			if strings.HasPrefix(cleanup.stage, "panel_") {
				status = http.StatusBadGateway
			}
			writeRawJSON(w, status, apiEnvelope{Code: status, Msg: "账号已标记失效，但" + eventlog.ManagementStageLabel(cleanup.stage) + "失败，请核对面板关联", Data: map[string]any{"status": "expired", "stage": cleanup.stage}})
			return
		}
	}
	updated, _ := a.db.GetAccount(r.Context(), acc.ID)
	if updated == nil {
		updated = acc
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": a.enrichAccountPublic(updated), "status": body.Status, "qinglong_cleanup": cleanup})
}
