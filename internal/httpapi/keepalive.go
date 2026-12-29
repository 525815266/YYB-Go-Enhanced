package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/protocol"
	"yyb_go/internal/qr"
	"yyb_go/internal/store"
)

const (
	keepAliveRetryBackoff        = 5 * time.Minute
	keepAliveExpiredRetryBackoff = 15 * time.Minute
	renewalFailureNotifyAfter    = 30 * time.Minute
	nativeKeepAliveInterval      = 18 * time.Hour
	nativeKeepAlivePSKAhead      = 24 * time.Hour
	nativeKeepAliveBackoff       = 30 * time.Minute
)

// What the events that report a death say about the account's last requests: the
// AppIDs it asked for in the last three minutes, at most twelve. They name no
// payload and no credential, only identifiers, so the log can show what an
// account had just done when the upstream refused it.
const (
	deathContextWindow = 3 * time.Minute
	deathContextMax    = 12
)

func (a *App) startKeepAlive() {
	if a.cfg.KeepAliveInterval <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.keepAliveCancel = cancel
	a.keepAliveDone = make(chan struct{})
	log.Printf("keepalive: enabled interval=%s refresh_ahead=%s appstore_refresh=%s device_identity=%s", a.cfg.KeepAliveInterval, a.cfg.KeepAliveAhead, a.cfg.ASRefreshMode, a.cfg.DeviceIdentity)
	go func() {
		defer close(a.keepAliveDone)
		a.keepAliveLoop(ctx)
	}()
}

func (a *App) keepAliveLoop(ctx context.Context) {
	a.refreshDueAccounts(ctx)
	ticker := time.NewTicker(a.cfg.KeepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.refreshDueAccounts(ctx)
		}
	}
}

func (a *App) refreshDueAccounts(ctx context.Context) {
	a.refreshDueAccountsAt(ctx, time.Now())
}

func (a *App) refreshDueAccountsAt(ctx context.Context, now time.Time) {
	accounts, err := a.db.ListAccounts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("keepalive: list accounts: %v", err)
		}
		return
	}
	const maxWorkers = 4
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
accountsLoop:
	for _, acc := range accounts {
		if ctx.Err() != nil {
			break accountsLoop
		}
		if accountStatus(acc) == "expired" {
			continue
		}
		if protocol.IsNativeOnlyAccount(acc) {
			routeProxy, due := a.resolveNativeKeepAliveRoute(ctx, acc, now)
			if !due {
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break accountsLoop
			}
			wg.Add(1)
			go func(acc *store.WechatAccount, routeProxy string) {
				defer wg.Done()
				defer func() { <-sem }()
				accountCtx, cancel := context.WithTimeout(ctx, keepAliveAccountTimeout(a.cfg.RequestTimeout))
				defer cancel()
				a.runNativeKeepAlive(accountCtx, acc, routeProxy, true)
			}(acc, routeProxy)
			continue
		}
		if a.keepAliveShouldSkip(ctx, acc, now) {
			if protocol.ProviderOf(acc) == "qbbrowser" {
				if routeProxy, due := a.resolveStandbyNativeKeepAliveRoute(ctx, acc, now); due {
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						break accountsLoop
					}
					wg.Add(1)
					go func(acc *store.WechatAccount, routeProxy string) {
						defer wg.Done()
						defer func() { <-sem }()
						accountCtx, cancel := context.WithTimeout(ctx, keepAliveAccountTimeout(a.cfg.RequestTimeout))
						defer cancel()
						a.runNativeKeepAlive(accountCtx, acc, routeProxy, false)
					}(acc, routeProxy)
				}
			}
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break accountsLoop
		}
		wg.Add(1)
		go func(acc *store.WechatAccount) {
			defer wg.Done()
			defer func() { <-sem }()
			accountCtx, cancel := context.WithTimeout(ctx, keepAliveAccountTimeout(a.cfg.RequestTimeout))
			defer cancel()
			status, refreshed, err := a.refreshAccount(accountCtx, acc, false)
			if errors.Is(err, store.ErrAccountAuthorizationChanged) || ctx.Err() != nil {
				return
			}
			if err != nil {
				fields := eventlog.ForAccount(acc)
				fields.Rejections = eventRejections(err)
				a.events.Emit("keepalive.failed", fields)
				if status == "expired" {
					fields.Recent = a.events.Recent(acc.ID, deathContextWindow, deathContextMax)
					a.events.Emit("account.expired", fields)
				}
				if status == "expired" || status == store.StatusSessionOnly {
					a.clearKeepAliveRetry(acc.ID)
					a.clearRenewalFailure(acc.ID)
				} else {
					if since := a.noteRenewalFailure(acc.ID, now); now.Sub(since) >= renewalFailureNotifyAfter {
						// Remind once per continuous outage, not once per scan.
						a.notifyOffline(acc, renewalFailingStatus, err)
					}
					finished := time.Now()
					a.setKeepAliveRetry(acc.ID, finished.Add(keepAliveFailureBackoff(protocol.CredentialsFromMap(acc.Credentials), finished)))
				}
				log.Printf("keepalive: account id=%d refresh failed: %v", acc.ID, err)
				return
			}
			if !refreshed {
				// A skipped check or an unchanged response is not a recovery.
				finished := time.Now()
				if creds := protocol.CredentialsFromMap(acc.Credentials); creds.ExpiresAt > 0 && finished.Unix() >= creds.ExpiresAt {
					a.setKeepAliveRetry(acc.ID, finished.Add(keepAliveFailureBackoff(creds, finished)))
				} else {
					a.clearKeepAliveRetry(acc.ID)
				}
				return
			}
			a.events.Emit("keepalive.renewed", eventlog.ForAccount(acc))
			log.Printf("keepalive: account id=%d credentials renewed", acc.ID)
		}(acc)
	}
	wg.Wait()
}

func (a *App) resolveNativeKeepAliveRoute(ctx context.Context, acc *store.WechatAccount, now time.Time) (string, bool) {
	if !protocol.IsNativeOnlyAccount(acc) {
		return "", false
	}
	return a.resolveNativeRouteForDue(ctx, acc, now)
}

// resolveStandbyNativeKeepAliveRoute schedules background AutoAuth rotation for
// alive standalone QQBrowser accounts that already hold an established ILink
// session, keeping a warm native standby if OAuth is later revoked.
func (a *App) resolveStandbyNativeKeepAliveRoute(ctx context.Context, acc *store.WechatAccount, now time.Time) (string, bool) {
	if acc == nil || accountStatus(acc) != "alive" || protocol.ProviderOf(acc) != "qbbrowser" || protocol.IsNativeOnlyAccount(acc) {
		return "", false
	}
	return a.resolveNativeRouteForDue(ctx, acc, now)
}

func (a *App) resolveNativeRouteForDue(ctx context.Context, acc *store.WechatAccount, now time.Time) (string, bool) {
	if acc == nil || accountStatus(acc) == "expired" {
		return "", false
	}
	if setting, err := a.db.AccountProxySettingOrDefault(ctx, acc.ID); err == nil && setting.Mode == "api" {
		return "", false
	}
	if a.keepAliveInBackoff(acc.ID, now) {
		return "", false
	}
	proxyValue, fallbackDirect, err := a.resolveWXAppProxy(ctx, acc.ID)
	if err != nil {
		return "", false
	}
	if a.pool.HasNativeRecovery(ctx, acc.ID, proxyValue) {
		return proxyValue, a.pool.NativeSessionNeedsRenewal(ctx, acc.ID, proxyValue, now, nativeKeepAliveInterval, nativeKeepAlivePSKAhead)
	}
	if proxyValue != "" && fallbackDirect && a.pool.HasNativeRecovery(ctx, acc.ID, "") {
		return "", a.pool.NativeSessionNeedsRenewal(ctx, acc.ID, "", now, nativeKeepAliveInterval, nativeKeepAlivePSKAhead)
	}
	return "", false
}

func (a *App) runNativeKeepAlive(ctx context.Context, acc *store.WechatAccount, routeProxy string, expireOnReject bool) {
	renew := a.renewNativeSession
	if renew == nil {
		renew = a.pool.RenewNativeSession
	}
	renewed, err := renew(ctx, acc, routeProxy, nativeKeepAliveInterval, nativeKeepAlivePSKAhead, false)
	if err != nil {
		fields := eventlog.ForAccount(acc)
		fields.Rejections = eventRejections(err)
		a.events.Emit("keepalive.native_failed", fields)
		var aaRejected *protocol.AutoAuthRejectedError
		if expireOnReject && errors.As(err, &aaRejected) && aaRejected.Stage == "business" && aaRejected.Code == -13 && !a.pool.HasReusableSession(ctx, acc.ID, routeProxy) {
			applied, saveErr := a.db.ApplyCredentialRefresh(ctx, acc, "", nil, "expired")
			if saveErr == nil && applied {
				a.invalidateProxyLease(acc.ID)
				a.clearKeepAliveRetry(acc.ID)
				a.clearRenewalFailure(acc.ID)
				a.notifyOffline(acc, "expired", err)
				fields.Recent = a.events.Recent(acc.ID, deathContextWindow, deathContextMax)
				a.events.Emit("account.expired", fields)
			}
			return
		}
		// Native keepalive failures used to be visible only in the event log.
		// Keep the same lifecycle as OAuth renewal failures so the panel and the
		// sustained-failure notification do not claim a healthy account while
		// its native session is repeatedly rejected or unreachable.
		now := time.Now()
		if since := a.noteRenewalFailure(acc.ID, now); now.Sub(since) >= renewalFailureNotifyAfter {
			a.notifyOffline(acc, renewalFailingStatus, err)
		}
		a.setKeepAliveRetry(acc.ID, now.Add(nativeKeepAliveBackoff))
		if ctx.Err() == nil {
			log.Printf("keepalive: account id=%d native session refresh failed: %v", acc.ID, err)
		}
		return
	}
	a.clearKeepAliveRetry(acc.ID)
	a.clearRenewalFailure(acc.ID)
	if renewed {
		a.events.Emit("keepalive.native_renewed", eventlog.ForAccount(acc))
		log.Printf("keepalive: account id=%d native session renewed", acc.ID)
	}
}

func (a *App) keepAliveInBackoff(accountID int64, now time.Time) bool {
	a.keepAliveRetryMu.Lock()
	defer a.keepAliveRetryMu.Unlock()
	retryAt, ok := a.keepAliveRetryAt[accountID]
	if !ok {
		return false
	}
	if !now.Before(retryAt) {
		delete(a.keepAliveRetryAt, accountID)
		return false
	}
	return true
}

func (a *App) keepAliveShouldSkip(ctx context.Context, acc *store.WechatAccount, now time.Time) bool {
	// Dynamic provider endpoints are short leases. Refreshing credentials from
	// a newly allocated IP cannot preserve the account session and only adds
	// provider/API traffic, so automatic keepalive skips them.
	if setting, err := a.db.AccountProxySettingOrDefault(ctx, acc.ID); err == nil && setting.Mode == "api" {
		return true
	}
	ahead, err := a.accountRefreshAhead(ctx, acc.ID)
	if err != nil {
		return false
	}
	if !credentialsDueForRefresh(protocol.CredentialsFromMap(acc.Credentials), now, ahead) {
		return true
	}
	return a.keepAliveInBackoff(acc.ID, now)
}

func (a *App) setKeepAliveRetry(accountID int64, retryAt time.Time) {
	a.keepAliveRetryMu.Lock()
	a.keepAliveRetryAt[accountID] = retryAt
	a.keepAliveRetryMu.Unlock()
}

func (a *App) clearKeepAliveRetry(accountID int64) {
	a.keepAliveRetryMu.Lock()
	delete(a.keepAliveRetryAt, accountID)
	a.keepAliveRetryMu.Unlock()
}

// noteRenewalFailure stamps the first failure of the background renewal loop;
// later failures keep that timestamp so the reminder measures the whole outage.
func (a *App) noteRenewalFailure(accountID int64, now time.Time) time.Time {
	a.renewalFailMu.Lock()
	defer a.renewalFailMu.Unlock()
	if since, ok := a.renewalFailSince[accountID]; ok {
		return since
	}
	a.renewalFailSince[accountID] = now
	return now
}

func (a *App) clearRenewalFailure(accountID int64) {
	a.renewalFailMu.Lock()
	defer a.renewalFailMu.Unlock()
	delete(a.renewalFailSince, accountID)
	a.notifier.forgetKinds(accountID, noticeRenewal)
}

func (a *App) renewalFailureSince(accountID int64) (time.Time, bool) {
	a.renewalFailMu.Lock()
	defer a.renewalFailMu.Unlock()
	since, ok := a.renewalFailSince[accountID]
	return since, ok
}

func keepAliveFailureBackoff(creds protocol.LoginBufferCredentials, now time.Time) time.Duration {
	if creds.Provider == "pcmgr" {
		return keepAliveRetryBackoff
	}
	remaining := time.Unix(creds.ExpiresAt, 0).Sub(now)
	if remaining <= 0 {
		// The token has lapsed, so the renewal window is gone; retrying every
		// tick only repeats a rejected request upstream.
		return keepAliveExpiredRetryBackoff
	}
	// A five-minute delay would skip the entire official four-minute window.
	// Stay below half the remaining lifetime with a margin: the keepalive
	// ticker is aligned to its own start, so a backoff of exactly remaining/2
	// makes the next tick arrive milliseconds before retryAt and skips it,
	// pushing the retry onto the expiry itself.
	backoff := remaining/2 - 15*time.Second
	if backoff < 30*time.Second {
		backoff = 30 * time.Second
	}
	return min(keepAliveRetryBackoff, backoff)
}

func keepAliveAccountTimeout(requestTimeout time.Duration) time.Duration {
	if requestTimeout <= 0 {
		return 30 * time.Second
	}
	if timeout := requestTimeout * 4; timeout > 30*time.Second {
		return timeout
	}
	return 30 * time.Second
}

func (a *App) refreshLiveness(ctx context.Context, acc *store.WechatAccount) (string, error) {
	status, _, err := a.refreshAccount(withRefreshSource(ctx, eventlog.SourceManual), acc, false)
	return a.finishLivenessRefresh(ctx, acc, status), err
}

func (a *App) refreshLivenessWithProxy(ctx context.Context, acc *store.WechatAccount, proxyValue string, fallbackDirect bool) (string, error) {
	status, _, err := a.refreshAccountWithPolicy(withRefreshSource(ctx, eventlog.SourceManual), acc, true, proxyValue, fallbackDirect, true)
	return a.finishLivenessRefresh(ctx, acc, status), err
}

func (a *App) finishLivenessRefresh(ctx context.Context, acc *store.WechatAccount, status string) string {
	if status == "alive" {
		if avatar := a.resolveAvatar(ctx, acc.OpenID, acc.UserInfo); avatar != "" {
			_ = a.db.SetAccountProfile(ctx, acc.ID, acc.Nickname, &avatar, acc.UserInfo)
		}
	}
	return status
}

func (a *App) refreshAccount(ctx context.Context, acc *store.WechatAccount, force bool) (string, bool, error) {
	return a.refreshAccountWithPolicy(ctx, acc, force, "", false, false)
}

// refreshAccountWithPolicy reports a refresh that was asked for on demand or by
// hand as account.refreshed / account.refresh_failed. Refreshes with no source
// (the background loop) are reported by the loop as keepalive.* instead.
func (a *App) refreshAccountWithPolicy(ctx context.Context, acc *store.WechatAccount, force bool, proxyValue string, fallbackDirect, proxyResolved bool) (string, bool, error) {
	status, refreshed, err := a.refreshAccountOnce(ctx, acc, force, proxyValue, fallbackDirect, proxyResolved)
	if source := refreshSource(ctx); source != "" {
		fields := eventlog.ForAccount(acc).WithSource(source)
		if refreshed {
			// The OAuth credentials were renewed, even when a later step failed.
			a.events.Emit("account.refreshed", fields)
		}
		if err != nil {
			failed := fields
			failed.Rejections = eventRejections(err)
			failed.Recent = a.events.Recent(acc.ID, deathContextWindow, deathContextMax)
			a.events.Emit("account.refresh_failed", failed)
		}
	}
	return status, refreshed, err
}

func (a *App) refreshAccountOnce(ctx context.Context, acc *store.WechatAccount, force bool, proxyValue string, fallbackDirect, proxyResolved bool) (string, bool, error) {
	lock := a.refreshLockFor(acc.ID)
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return accountStatus(acc), false, ctx.Err()
	}
	defer func() { <-lock }()

	latest, err := a.db.GetAccount(ctx, acc.ID)
	if err != nil {
		return "unknown", false, err
	}
	if accountStatus(latest) == "expired" {
		return "expired", false, nil
	}
	if latest.SessionOnly() {
		return store.StatusSessionOnly, false, errors.New("authorization rejected; only the existing protocol session may be used; re-scan required")
	}
	if latest.Credentials == nil {
		err = fmt.Errorf("credentials are missing")
		if setErr := a.db.SetAccountStatus(ctx, latest.ID, "unknown"); setErr != nil {
			err = fmt.Errorf("%v; update status: %w", err, setErr)
		}
		return "unknown", false, err
	}

	creds := protocol.CredentialsFromMap(latest.Credentials)
	if creds.Provider == "ldplayer" || creds.Provider == "qbbrowser" && !creds.QBBrowser.CanRefresh() {
		if force {
			return accountStatus(latest), false, protocol.ErrCredentialRenewalUnsupported
		}
		return accountStatus(latest), false, nil
	}
	refreshAhead, err := a.accountRefreshAhead(ctx, latest.ID)
	if err != nil {
		return accountStatus(latest), false, err
	}
	if !force && !credentialsDueForRefresh(creds, time.Now(), refreshAhead) {
		return accountStatus(latest), false, nil
	}

	if !proxyResolved {
		proxyValue, fallbackDirect, err = a.resolveAccountProxy(ctx, latest.ID)
		if err != nil {
			return accountStatus(latest), false, fmt.Errorf("resolve account proxy: %w", err)
		}
	}
	refreshed, err := a.refreshCredentialsWithProxy(ctx, creds, proxyValue, fallbackDirect)
	if err != nil {
		status := refreshFailureStatus(accountStatus(latest), creds, err, time.Now())
		if status == "expired" {
			// OAuth rejection does not prove the separate ILink PSK is revoked.
			// Retain only an eligible session on the configured protocol route.
			protocolProxy, directFallback, routeErr := a.resolveWXAppProxy(ctx, latest.ID)
			if routeErr == nil && (a.pool.HasReusableSession(ctx, latest.ID, protocolProxy) ||
				protocolProxy != "" && directFallback && a.pool.HasReusableSession(ctx, latest.ID, "")) {
				status = store.StatusSessionOnly
			}
		}
		applied, setErr := a.db.ApplyCredentialRefresh(ctx, latest, latest.LoginBuffer, latest.Credentials, status)
		if setErr != nil {
			err = fmt.Errorf("%v; update status: %w", err, setErr)
		} else if !applied {
			return "unknown", false, fmt.Errorf("account changed during refresh; result discarded: %w", store.ErrAccountAuthorizationChanged)
		} else if status == "expired" || status == store.StatusSessionOnly {
			if status == "expired" {
				a.invalidateProxyLease(latest.ID)
				if guid, _ := latest.Credentials["device_guid"].(string); strings.TrimSpace(guid) != "" {
					a.releaseUnusedDeviceSubscription(ctx, latest.ScanProduct(), guid)
				}
			}
			a.clearKeepAliveRetry(latest.ID)
			a.clearRenewalFailure(latest.ID)
			a.notifyOffline(latest, status, err)
		}
		return status, false, err
	}
	// A native key can rotate without changing the scheduled timestamp.
	renewed := refreshed.ExpiresAt != creds.ExpiresAt ||
		refreshed.AccessToken != creds.AccessToken || refreshed.RefreshToken != creds.RefreshToken ||
		creds.Provider == "pcmgr" && refreshed.PCMgr != creds.PCMgr
	if !renewed && accountStatus(latest) == "alive" && !force {
		return "alive", false, nil
	}
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	applied, err := a.db.ApplyCredentialRefresh(saveCtx, latest, latest.LoginBuffer, refreshed.ToMap(), "alive")
	if err != nil || !applied {
		cancelSave()
		if err == nil {
			err = fmt.Errorf("account changed during refresh; result discarded: %w", store.ErrAccountAuthorizationChanged)
		}
		return "unknown", false, err
	}
	if renewed {
		// All sources converge here, even if a later ticket request fails.
		a.clearKeepAliveRetry(latest.ID)
		a.clearRenewalFailure(latest.ID)
	}
	if !force {
		cancelSave()
		// Official token keepalive does not obtain a new ILink login buffer.
		// Buffer recovery happens on demand, when a protocol call needs it.
		return "alive", renewed, nil
	}
	saved, err := a.db.GetAccount(saveCtx, latest.ID)
	cancelSave()
	if err != nil {
		return "alive", renewed, err
	}
	if saved.OpenID != latest.OpenID || protocol.CredentialsFromMap(saved.Credentials) != refreshed {
		return "unknown", renewed, errors.New("account changed after refresh; buffer request skipped")
	}
	buffer, err := a.fetchLoginBufferWithProxy(ctx, refreshed, proxyValue, fallbackDirect)
	if err != nil {
		return "alive", renewed, fmt.Errorf("credentials renewed; fetch login buffer: %w", err)
	}
	saveCtx, cancelSave = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelSave()
	applied, err = a.db.ApplyCredentialRefresh(saveCtx, saved, buffer, saved.Credentials, "alive")
	if err != nil {
		return "alive", renewed, err
	}
	if !applied {
		return "unknown", renewed, errors.New("account changed while fetching login buffer; result discarded")
	}
	return "alive", renewed, nil
}

// setAccountStatus applies the lifecycle side effects for an account status
// transition. Expiration is terminal for the current credentials: remove
// cached sessions and leases so the keepalive loop and scripts stop using it.
func (a *App) setAccountStatus(ctx context.Context, accountID int64, status string) error {
	if err := a.db.SetAccountStatus(ctx, accountID, status); err != nil {
		return err
	}
	if status == "expired" {
		a.events.Emit("account.expired", eventlog.Fields{AccountID: accountID, Recent: a.events.Recent(accountID, deathContextWindow, deathContextMax)})
		_ = a.db.InvalidateAccountSessions(ctx, accountID)
		a.invalidateProxyLease(accountID)
		a.clearKeepAliveRetry(accountID)
		a.clearRenewalFailure(accountID)
		a.circuit.forget(accountID)
		a.notifier.forgetKinds(accountID, noticeProtocol)
		if acc, err := a.db.GetAccount(ctx, accountID); err == nil && acc != nil {
			if guid, _ := acc.Credentials["device_guid"].(string); guid != "" {
				a.releaseUnusedDeviceSubscription(ctx, acc.ScanProduct(), guid)
			}
		}
	}
	return nil
}

func (a *App) refreshLockFor(accountID int64) chan struct{} {
	a.refreshLocksMu.Lock()
	defer a.refreshLocksMu.Unlock()
	if lock := a.refreshLocks[accountID]; lock != nil {
		return lock
	}
	lock := make(chan struct{}, 1)
	a.refreshLocks[accountID] = lock
	return lock
}

func refreshFailureStatus(current string, creds protocol.LoginBufferCredentials, err error, now time.Time) string {
	if definitiveCredentialFailure(err) {
		return "expired"
	}
	if creds.ExpiresAt > now.Unix() {
		return current
	}
	return "unknown"
}

func definitiveCredentialFailure(err error) bool {
	if errors.Is(err, protocol.ErrMissingRefreshToken) {
		return true
	}
	switch rejected := err.(type) {
	case *protocol.RefreshRejectedError:
		return definitiveRefreshMessage(rejected.Code, rejected.Message)
	case *protocol.LoginBufferRejectedError:
		return definitiveRefreshMessage(rejected.Code, rejected.Message)
	}
	// A refresh rejection and its check-login fallback are separate causes.
	// Inspect both: errors.As alone stops at the first ambiguous rejection.
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range wrapped.Unwrap() {
			if definitiveCredentialFailure(cause) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return definitiveCredentialFailure(wrapped.Unwrap())
	}
	// Transport errors may contain a proxy provider's "token expired" or an
	// HTTP/JSON error body. They are not evidence that WeChat revoked a session.
	return false
}

var rejectedRefreshCode = regexp.MustCompile(`(?i)(?:^|(?:\berror\b|\bcode\b)\s*[:=]?\s*|\[)(?:40030|42002|42007)(?:$|[\s\]|,;])`)

func definitiveRefreshMessage(code int, raw string) bool {
	// Official check-login sometimes returns only "error 42007 | 42007"
	// without spelling out refresh_token. These known WeChat business codes
	// are conclusive, but only inside a typed credential rejection, never
	// in an HTTP/proxy response or transport error.
	if code == 40030 || code == 42002 || code == 42007 || rejectedRefreshCode.MatchString(raw) {
		return true
	}
	message := strings.ToLower(strings.TrimSpace(raw))
	message = strings.NewReplacer("_", " ", "-", " ", "refreshtoken", "refresh token").Replace(message)
	refreshToken := strings.Contains(message, "refresh token") || strings.Contains(message, "刷新令牌")
	if (code == 40188 || strings.Contains(message, "40188")) && strings.Contains(message, "invalid scope") {
		return true
	}
	invalid := strings.Contains(message, "invalid") || strings.Contains(message, "expired") ||
		strings.Contains(message, "expire") || strings.Contains(message, "无效") ||
		strings.Contains(message, "过期") || strings.Contains(message, "失效")
	relogin := strings.Contains(message, "relogin") || strings.Contains(message, "re login") ||
		strings.Contains(message, "重新登录") || strings.Contains(message, "重新授权")
	// Access-token expiry alone is recoverable. Ambiguous "token expired"
	// responses also remain retryable until a refresh rejection is explicit.
	return relogin || (invalid && refreshToken)
}

func (a *App) accountRefreshAhead(ctx context.Context, accountID int64) (time.Duration, error) {
	setting, err := a.db.AccountProxySettingOrDefault(ctx, accountID)
	if err != nil {
		return 0, fmt.Errorf("read account proxy setting: %w", err)
	}
	if setting.Mode == "direct" {
		return a.cfg.KeepAliveAhead, nil
	}
	return time.Duration(setting.RefreshAheadSeconds) * time.Second, nil
}

func (a *App) refreshCredentialsWithProxy(ctx context.Context, creds protocol.LoginBufferCredentials, proxyValue string, fallbackDirect bool) (refreshed protocol.LoginBufferCredentials, err error) {
	// The historical _auth route is an explicit AS compatibility policy, not
	// a change to the QR credential's origin or to PCMgr's native renewal.
	source := creds.RefreshBusinessID
	legacy := a.cfg.ASRefreshMode == "legacy_auth" && (creds.Provider == "" || creds.Provider == "appstore") &&
		(source == "" || source == "pc_yyb" || source == "pc_yyb_auth")
	if legacy {
		creds.RefreshBusinessID = "pc_yyb_auth"
		defer func() {
			if err == nil {
				refreshed.RefreshBusinessID = source
			}
		}()
	}
	refresh, checkLogin := a.refreshCredentials, a.checkLogin
	if proxyValue != "" {
		client, err := qr.NewClientWithProxy(a.cfg.RequestTimeout, proxyValue, fallbackDirect)
		if err != nil {
			return protocol.LoginBufferCredentials{}, err
		}
		refresh, checkLogin = client.LoginBuffers().RefreshCredentials, client.LoginBuffers().CheckLogin
	}
	refreshed, err = refresh(ctx, creds)
	var rejected *protocol.RefreshRejectedError
	if legacy && source != "pc_yyb_auth" && checkLogin != nil && errors.As(err, &rejected) && rejected.Code == -109 && ctx.Err() == nil {
		// _auth wraps a rejected QR credential as an ambiguous -109. Without
		// the official check-login (one request, as source mode does) a revoked
		// account never reaches a conclusive WeChat code and retries forever.
		// This is a check on the same egress, not the other refresh route.
		checked, checkErr := checkLogin(ctx, creds)
		if checkErr == nil {
			return checked, nil
		}
		return protocol.LoginBufferCredentials{}, fmt.Errorf("%w; check login: %w", err, checkErr)
	}
	return refreshed, err
}

func (a *App) fetchUserInfoWithProxy(ctx context.Context, creds protocol.LoginBufferCredentials, proxyValue string, fallbackDirect bool) (map[string]any, error) {
	if proxyValue == "" {
		return a.fetchUserInfo(ctx, creds)
	}
	client, err := qr.NewClientWithProxy(a.cfg.RequestTimeout, proxyValue, fallbackDirect)
	if err != nil {
		return nil, err
	}
	return client.LoginBuffers().FetchUserInfo(ctx, creds)
}

func credentialsDueForRefresh(creds protocol.LoginBufferCredentials, now time.Time, ahead time.Duration) bool {
	if creds.Provider == "ldplayer" || creds.Provider == "qbbrowser" && (!creds.QBBrowser.CanRefresh() || creds.ExpiresAt <= 0) {
		return false
	}
	if creds.Provider == "pcmgr" {
		// This is the native key's next renewal schedule, not an OAuth expiry.
		// Applying the OAuth lead time would repeatedly rotate short intervals.
		return now.Unix() >= creds.PCMgr.NextRenewAt()
	}
	return creds.ExpiresAt <= 0 || now.Add(ahead).Unix() >= creds.ExpiresAt
}

func accountStatus(acc *store.WechatAccount) string {
	if acc.Status == nil || *acc.Status == "" {
		return "unknown"
	}
	return *acc.Status
}
