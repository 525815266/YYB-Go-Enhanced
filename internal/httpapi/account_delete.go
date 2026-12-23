package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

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

// Keep ownership from surviving a deleted account and claiming a reused ID.
func (a *App) deleteAccountWithOwner(ctx context.Context, id int64) error {
	var owner int64
	if a.auth != nil {
		var err error
		owner, err = a.auth.AccountOwner(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if owner > 0 {
			if err = a.auth.RemoveAccountOwner(ctx, id, owner); err != nil {
				return err
			}
		}
	}
	if err := a.db.DeleteAccount(ctx, id); err != nil {
		if owner > 0 {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if rollbackErr := a.auth.ClaimAccount(rollbackCtx, id, owner); rollbackErr != nil {
				return fmt.Errorf("删除账号失败且用户归属回滚失败：%w", rollbackErr)
			}
		}
		return err
	}
	a.circuit.forget(id)
	a.notifier.forget(id)
	a.clearRenewalFailure(id)
	return nil
}
