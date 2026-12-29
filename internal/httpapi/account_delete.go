package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/store"
)

func (a *App) resolveAccountForDelete(w http.ResponseWriter, r *http.Request) (*store.WechatAccount, bool) {
	ids, explicitID := r.URL.Query()["account_id"]
	if !explicitID {
		return a.resolveAccountFromQuery(w, r)
	}
	if len(ids) != 1 || r.URL.Query().Has("ref") {
		writeError(w, http.StatusBadRequest, "请仅指定一个账号 ID")
		return nil, false
	}
	id, err := strconv.ParseInt(ids[0], 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "账号 ID 无效")
		return nil, false
	}
	return a.resolveVisibleAccountID(w, r, id)
}

func (a *App) resolveVisibleAccountID(w http.ResponseWriter, r *http.Request, id int64) (*store.WechatAccount, bool) {
	acc, err := a.db.GetAccount(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !a.accountVisible(r, id) {
		writeError(w, http.StatusNotFound, "账号不存在")
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取账号失败")
		return nil, false
	}
	return acc, true
}

// Serialize deletion with rescan, refresh and panel sync. Always acquire the
// account lock first, as the merge and rescan handlers do.
func (a *App) lockAccountChange(w http.ResponseWriter, r *http.Request, acc *store.WechatAccount) func() {
	ctx := r.Context()
	recordAccountOperation(ctx, acc, "account_lookup")
	lock := a.refreshLockFor(acc.ID)
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		writeError(w, http.StatusRequestTimeout, "等待账号操作超时")
		return nil
	}
	a.panelSyncMu.Lock()
	unlock := func() { a.panelSyncMu.Unlock(); <-lock }
	current, err := a.db.GetAccount(ctx, acc.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		unlock()
		writeError(w, http.StatusInternalServerError, "读取账号失败，请检查账号库")
		return nil
	}
	if !acc.SameAuthorization(current) || current.CreatedAt != acc.CreatedAt || accountStatus(current) != accountStatus(acc) ||
		fleetPrimaryOf(current) != fleetPrimaryOf(acc) || !a.accountVisible(r, acc.ID) {
		unlock()
		recordAccountOperation(ctx, acc, "account_changed")
		writeError(w, http.StatusConflict, "账号已变化，请刷新列表后重新选择")
		return nil
	}
	recordAccountOperation(ctx, acc, "")
	return unlock
}

type accountDeleteRequest struct {
	ExpectedOpenID    string `json:"expected_openid"`
	ExpectedCreatedAt int64  `json:"expected_created_at"`
	ExpectedStatus    string `json:"expected_status"`
	LocalOnlyKey      string `json:"local_only_key"`
	ExpiresAt         int64  `json:"expires_at"`
}

// A failed remote cleanup never falls back automatically. The second,
// explicit admin confirmation applies only to this expired account snapshot.
func (a *App) localDeleteKey(acc *store.WechatAccount, until int64) string {
	mac := hmac.New(sha256.New, a.accountLinkKey())
	_ = json.NewEncoder(mac).Encode([]any{"expired-local-delete", acc.ID, acc.OpenID, acc.CreatedAt, acc.UpdatedAt, acc.FleetPrimaryID, acc.Credentials, until})
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *App) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	recordAccountOperation(ctx, nil, "account_lookup")
	acc, ok := a.resolveAccountForDelete(w, r)
	if !ok {
		return
	}
	var body accountDeleteRequest
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "删除请求格式错误")
		return
	}
	if (body.ExpectedOpenID != "" && body.ExpectedOpenID != acc.OpenID) ||
		(body.ExpectedCreatedAt != 0 && body.ExpectedCreatedAt != acc.CreatedAt) ||
		(body.ExpectedStatus != "" && body.ExpectedStatus != accountStatus(acc)) {
		recordAccountOperation(ctx, acc, "account_changed")
		writeError(w, http.StatusConflict, "账号身份或状态已变化，请刷新列表后重新选择")
		return
	}
	unlock := a.lockAccountChange(w, r, acc)
	if unlock == nil {
		return
	}
	defer unlock()
	var cleanup qingLongAccountCleanup
	if body.LocalOnlyKey != "" {
		if !a.requireMaintenanceAdmin(w, r) {
			return
		}
		if !r.URL.Query().Has("account_id") || accountStatus(acc) != "expired" || body.ExpiresAt <= time.Now().Unix() ||
			!hmac.Equal([]byte(body.LocalOnlyKey), []byte(a.localDeleteKey(acc, body.ExpiresAt))) {
			recordAccountOperation(ctx, acc, "account_changed")
			writeError(w, http.StatusConflict, "仅本地删除确认已过期或账号已变化，请重新核对")
			return
		}
		cleanup.Status = "local_only"
		recordAccountOperation(ctx, acc, "local_only")
	} else {
		var err error
		cleanup, err = a.cleanupAccountFromQingLong(ctx, acc)
		if err != nil {
			recordAccountOperation(ctx, acc, cleanup.stage)
			msg := eventlog.ManagementStageLabel(cleanup.stage) + "失败，本地账号已保留"
			if !strings.HasPrefix(cleanup.stage, "panel_") {
				writeError(w, http.StatusInternalServerError, msg+"，请检查本地任务和旧账号引用")
				return
			}
			data := map[string]any{"stage": cleanup.stage}
			user, _ := currentAuth(r)
			if accountStatus(acc) == "expired" && r.URL.Query().Has("account_id") && (a.auth == nil || user != nil && user.Role == "admin") {
				until := time.Now().Add(5 * time.Minute).Unix()
				data["local_only_key"], data["expires_at"] = a.localDeleteKey(acc, until), until
			}
			writeRawJSON(w, http.StatusBadGateway, apiEnvelope{Code: http.StatusBadGateway, Msg: msg + "，请检查面板连接及环境变量和任务权限", Data: data})
			return
		}
	}
	if stage, err := a.deleteAccountWithOwner(ctx, acc); err != nil {
		recordAccountOperation(ctx, acc, stage)
		if stage == "account_changed" {
			writeError(w, http.StatusConflict, "账号或归属已变化，请刷新列表并核对面板关联")
			return
		}
		msg := eventlog.ManagementStageLabel(stage) + "失败，请检查数据库及账号归属"
		if cleanup.Status == "completed" {
			msg += "，面板清理已执行，请核对关联"
		}
		writeError(w, http.StatusInternalServerError, msg)
		return
	}
	if guid, _ := acc.Credentials["device_guid"].(string); guid != "" {
		a.releaseUnusedDeviceSubscription(ctx, acc.ScanProduct(), guid)
	}
	a.invalidateProxyLease(acc.ID)
	a.clearKeepAliveRetry(acc.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": acc.ID, "openid": acc.OpenID,
		"qinglong_cleanup": cleanup.Status, "env_entries_removed": cleanup.EnvEntriesRemoved,
		"tasks_deleted": cleanup.TasksDeleted,
	})
}

// Keep ownership from surviving a deleted account and claiming a reused ID.
func (a *App) deleteAccountWithOwner(ctx context.Context, acc *store.WechatAccount) (string, error) {
	id := acc.ID
	var owner int64
	if a.auth != nil {
		var err error
		owner, err = a.auth.AccountOwner(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "owner_lookup", err
		}
		if owner > 0 {
			if err = a.auth.RemoveAccountOwner(ctx, id, owner); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return "account_changed", err
				}
				return "owner_remove", err
			}
		}
	}
	if err := a.db.DeleteAccountIfUnchanged(ctx, acc); err != nil {
		if owner > 0 {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if rollbackErr := a.auth.ClaimAccount(rollbackCtx, id, owner); rollbackErr != nil {
				return "owner_restore", rollbackErr
			}
		}
		if errors.Is(err, store.ErrAccountAuthorizationChanged) || errors.Is(err, sql.ErrNoRows) {
			return "account_changed", err
		}
		return "account_delete", err
	}
	a.circuit.forget(id)
	a.notifier.forget(id)
	a.clearRenewalFailure(id)
	return "", nil
}
