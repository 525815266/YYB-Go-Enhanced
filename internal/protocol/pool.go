package protocol

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/store"
)

// ErrLoginCodeUnavailable describes a decrypted application response without a
// wx.login code. It does not establish that the account's session expired.
var ErrLoginCodeUnavailable = errors.New("wx.login returned no code; check the application's AppID or authorization")

var ErrCachedSessionUnavailable = errors.New("authorization rejected and no reusable protocol session; re-scan required")

// TimeoutStageError records which protocol phase hit a deadline without
// exposing network endpoints, proxy credentials or account identifiers.
type TimeoutStageError struct {
	Stage string
	Err   error
}

func (e *TimeoutStageError) Error() string { return e.Err.Error() }
func (e *TimeoutStageError) Unwrap() error { return e.Err }

func wrapTimeoutStage(stage string, err error) error {
	if err == nil || !IsTimeoutError(err) {
		return err
	}
	var existing *TimeoutStageError
	if errors.As(err, &existing) {
		return err
	}
	return &TimeoutStageError{Stage: stage, Err: err}
}

type Config struct {
	ShortlinkTimeout        time.Duration
	LoginTimeout            time.Duration
	SessionTTL              time.Duration
	DNSCacheTTL             time.Duration
	MaxShortlinkConcurrency int
	MaxLoginConcurrency     int
	// DeviceIdentity is DeviceIdentityStable (one device per account) or
	// DeviceIdentityRandom (the historical new device per login/request).
	DeviceIdentity string
	// LoginBudget caps the OAuth-layer calls traffic may cause per account
	// inside LoginWindow (see login_budget.go). Zero disables it, which is what
	// DefaultConfig gives; the service passes DefaultLoginBudget and
	// DefaultLoginWindow unless configured otherwise.
	LoginBudget int
	LoginWindow time.Duration
	// FreshSessionWindow is the guard that treats a -14 within this long after a
	// successful request as the AppID's own refusal and does not log in again
	// (see code_recovery.go). Zero keeps DefaultFreshSessionWindow, so a Config
	// that does not set it behaves as before; a negative value switches the guard
	// off.
	FreshSessionWindow time.Duration
	// RecoveryCooldown is how long a failed -14 session repair holds off before
	// trying again for the same target; zero keeps DefaultRecoveryCooldown and a
	// negative value switches the cooldown off.
	RecoveryCooldown time.Duration
	// DisableH5A8KeyFallback disables the automatic 5112 A8Key fallback when
	// direct 1254 oauth_authorize returns -12028. Zero/false keeps it enabled.
	DisableH5A8KeyFallback bool
}

func DefaultConfig() Config {
	return Config{
		ShortlinkTimeout:        8 * time.Second,
		LoginTimeout:            30 * time.Second,
		SessionTTL:              30 * time.Minute,
		DNSCacheTTL:             30 * time.Minute,
		MaxShortlinkConcurrency: 1000,
		MaxLoginConcurrency:     32,
		DeviceIdentity:          DeviceIdentityStable,
	}
}

type WmpfSession struct {
	Session          AppSession
	AutoAuth         autoAuthState
	PSK              pskEntry
	RefreshPSK       pskEntry
	ShortlinkTargets []Target
	CreatedAt        time.Time
	TCPProxy         string
	FallbackDirect   bool
	CachedOnly       bool
	// Device is derived per account on every use and is never persisted.
	Device          DeviceIdentity
	recoveryRow     *store.SessionRow
	nativePersisted bool
}

type Pool struct {
	events *eventlog.Logger
	cfg    Config
	db     *store.DB

	mu    sync.Mutex
	locks map[string]chan struct{}
	// codeLocks serialize wx.login requests for one account. Different
	// accounts keep running concurrently, while a single account cannot have
	// two one-time login codes consumed at the same time.
	codeLocks         map[int64]chan struct{}
	codeRepairs       map[string]codeRepairAttempt
	staleSavedTickets map[string]*store.WechatAccount
	// verified remembers the last successful request per account and route,
	// so a -14 right after it is not mistaken for an expired session.
	verified map[string]verifiedSession
	// budget limits how often traffic may reach the OAuth layer per account.
	budget *loginBudget
	// freshWindow is the guard window in force, in nanoseconds; zero is off.
	freshWindow      atomic.Int64
	recoveryCooldown atomic.Int64
	h5A8KeyFallback  atomic.Bool

	loginSem     chan struct{}
	shortlinkSem chan struct{}

	deviceSeedMu    sync.Mutex
	deviceSeedValue []byte
}

// SetEventLogger is called once before serving requests or starting workers.
func (p *Pool) SetEventLogger(events *eventlog.Logger) { p.events = events }

func NewPool(cfg Config, db *store.DB) *Pool {
	def := DefaultConfig()
	if cfg.ShortlinkTimeout == 0 {
		cfg.ShortlinkTimeout = def.ShortlinkTimeout
	}
	if cfg.LoginTimeout == 0 {
		cfg.LoginTimeout = def.LoginTimeout
	}
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = def.SessionTTL
	}
	if cfg.DNSCacheTTL == 0 {
		cfg.DNSCacheTTL = def.DNSCacheTTL
	}
	if cfg.MaxShortlinkConcurrency == 0 {
		cfg.MaxShortlinkConcurrency = def.MaxShortlinkConcurrency
	}
	if cfg.MaxLoginConcurrency == 0 {
		cfg.MaxLoginConcurrency = def.MaxLoginConcurrency
	}
	if cfg.DeviceIdentity == "" {
		cfg.DeviceIdentity = def.DeviceIdentity
	}
	p := &Pool{
		cfg:               cfg,
		db:                db,
		locks:             map[string]chan struct{}{},
		codeLocks:         map[int64]chan struct{}{},
		codeRepairs:       map[string]codeRepairAttempt{},
		staleSavedTickets: map[string]*store.WechatAccount{},
		verified:          map[string]verifiedSession{},
		budget:            newLoginBudget(cfg.LoginBudget, cfg.LoginWindow),
		loginSem:          make(chan struct{}, cfg.MaxLoginConcurrency),
		shortlinkSem:      make(chan struct{}, cfg.MaxShortlinkConcurrency),
	}
	p.freshWindow.Store(int64(EffectiveFreshWindow(cfg.FreshSessionWindow)))
	p.recoveryCooldown.Store(int64(EffectiveRecoveryCooldown(cfg.RecoveryCooldown)))
	p.h5A8KeyFallback.Store(!cfg.DisableH5A8KeyFallback)
	return p
}

// H5A8KeyFallbackEnabled reports whether GetH5Code may fall back to A8Key 5112
// after direct 1254 oauth_authorize returns -12028.
func (p *Pool) H5A8KeyFallbackEnabled() bool { return p.h5A8KeyFallback.Load() }

// SetH5A8KeyFallbackEnabled updates the runtime A8Key fallback switch.
func (p *Pool) SetH5A8KeyFallbackEnabled(enabled bool) { p.h5A8KeyFallback.Store(enabled) }

// ProviderOf keeps routing consistent with the saved channel identity, including
// historical namespaced records whose credentials were wiped. YYB uses "".
func ProviderOf(acc *store.WechatAccount) string {
	if acc == nil || acc.ScanProduct() == "appstore" {
		return ""
	}
	return acc.ScanProduct()
}

func (p *Pool) GetCode(ctx context.Context, loginBuffer, appID string, accountID int64, tcpProxy string, fallbackDirect bool, expected ...*store.WechatAccount) (map[string]any, error) {
	codeLock := p.codeLockFor(accountID)
	if err := acquire(ctx, codeLock); err != nil {
		return nil, wrapTimeoutStage("account_lock", err)
	}
	defer release(codeLock)

	return p.getCode(ctx, loginBuffer, appID, accountID, tcpProxy, fallbackDirect, expected...)
}

func (p *Pool) getCode(ctx context.Context, loginBuffer, appID string, accountID int64, tcpProxy string, fallbackDirect bool, expected ...*store.WechatAccount) (map[string]any, error) {
	call := func(ctx context.Context, st WmpfSession) (map[string]any, error) {
		result, err := p.requestLoginCode(ctx, st, appID)
		if err == nil {
			// A non-empty wx.login code is the only proof, tied to this very
			// session and the cache route key it carries.
			p.markSessionVerified(firstAccount(expected), accountID, st)
		}
		return result, err
	}
	if len(expected) > 0 && expected[0].SessionOnly() && !p.hasNativeRecovery(ctx, accountID, tcpProxy) {
		return p.run(ctx, loginBuffer, accountID, tcpProxy, fallbackDirect, call, expected...)
	}
	return retryLoginCode(ctx, func() (map[string]any, error) {
		return p.run(ctx, loginBuffer, accountID, tcpProxy, fallbackDirect, call, expected...)
	}, func() error {
		if err := p.invalidateExpected(ctx, accountID, tcpProxy, expected...); err != nil {
			return err
		}
		if tcpProxy != "" && fallbackDirect {
			return p.invalidateExpected(ctx, accountID, "", expected...)
		}
		return nil
	})
}

// Only a wx.login transport payload failure may rebuild a stale session and
// retry once. A decrypted empty application response is not a stale session.
// Never replay arbitrary OperateWXData operations, which can have side effects.
func retryLoginCode(ctx context.Context, call func() (map[string]any, error), invalidate func() error) (map[string]any, error) {
	result, err := call()
	emptyCode := err == nil && (result == nil || result["code"] == nil || result["code"] == "")
	if emptyCode {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrLoginCodeUnavailable
	}
	if IsApplicationRequestRejection(err) || !errors.Is(err, ErrShortlinkPayload) {
		return result, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if resetErr := invalidate(); resetErr != nil {
		return nil, errors.Join(err, fmt.Errorf("reset code session: %w", resetErr))
	}
	firstErr := err
	result, err = call()
	if err != nil {
		return nil, errors.Join(firstErr, fmt.Errorf("code retry after session rebuild failed: %w", err))
	}
	if result == nil || result["code"] == nil || result["code"] == "" {
		return nil, errors.Join(firstErr, fmt.Errorf("code retry after session rebuild: %w", ErrLoginCodeUnavailable))
	}
	return result, nil
}

func (p *Pool) requestPhoneNumber(ctx context.Context, st WmpfSession, appID string) (map[string]any, error) {
	plain := buildPhoneRequest(st.Session.UIN, appID, st.Session.HostAppID, st.Device.SessDevice)
	envelope, err := buildTransferPacket(st.Session, plain)
	if err != nil {
		return nil, err
	}
	code, resp, err := p.sendEnvelope(ctx, st, envelope)
	if err != nil {
		return nil, wrapTimeoutStage("shortlink_exchange", err)
	}
	return parseRawResponse(code, resp), nil
}

func (p *Pool) GetPhoneNumber(ctx context.Context, loginBuffer, appID string, accountID int64, tcpProxy string, fallbackDirect bool, expected ...*store.WechatAccount) (map[string]any, error) {
	return p.run(ctx, loginBuffer, accountID, tcpProxy, fallbackDirect, func(ctx context.Context, st WmpfSession) (map[string]any, error) {
		return p.requestPhoneNumber(ctx, st, appID)
	}, expected...)
}

func (p *Pool) OperateWXData(ctx context.Context, loginBuffer, appID string, payload map[string]any, accountID int64, tcpProxy string, fallbackDirect bool, expected ...*store.WechatAccount) (map[string]any, error) {
	return p.run(ctx, loginBuffer, accountID, tcpProxy, fallbackDirect, func(ctx context.Context, st WmpfSession) (map[string]any, error) {
		plain, err := buildOperateRequest(st.Session.UIN, appID, payload, st.Session.HostAppID, st.Device.SessDevice)
		if err != nil {
			return nil, err
		}
		envelope, err := buildTransferPacket(st.Session, plain)
		if err != nil {
			return nil, err
		}
		code, resp, err := p.sendEnvelope(ctx, st, envelope)
		if err != nil {
			return nil, wrapTimeoutStage("shortlink_exchange", err)
		}
		return parseRawResponse(code, resp), nil
	}, expected...)
}

func (p *Pool) Invalidate(ctx context.Context, accountID int64, tcpProxy string) error {
	return p.db.InvalidateSession(ctx, accountID, tcpProxy)
}

// PrepareSession consumes a newly confirmed scan ticket while it is fresh and
// establishes a protocol session via ManualAuth without reusing stale state.
// It requests no application code and makes no claim about the server accepting
// future business calls or long-term renewal.
func (p *Pool) PrepareSession(ctx context.Context, acc *store.WechatAccount, proxy string, fallback bool) error {
	if acc == nil || acc.LoginBuffer == "" {
		return fmt.Errorf("login_buffer is empty")
	}
	err := p.prepareSessionRoute(ctx, acc, proxy, fallback)
	if err == nil || proxy == "" || !fallback || errors.Is(err, store.ErrAccountAuthorizationChanged) {
		return err
	}
	var rejected *ManualAuthRejectedError
	if errors.As(err, &rejected) && rejected.Code == -10 {
		return err
	}
	return p.prepareSessionRoute(ctx, acc, "", false)
}

func (p *Pool) prepareSessionRoute(ctx context.Context, acc *store.WechatAccount, tcpProxy string, fallbackDirect bool) error {
	ctx, cancel := context.WithTimeout(ctx, p.cfg.LoginTimeout)
	defer cancel()
	lock := p.lockFor(fmt.Sprintf("%d\x00%s", acc.ID, tcpProxy))
	if err := acquire(ctx, lock); err != nil {
		return wrapTimeoutStage("account_lock", err)
	}
	defer release(lock)
	current, err := p.db.GetAccount(ctx, acc.ID)
	if err != nil {
		return err
	}
	if !current.SameAuthorization(acc) {
		return store.ErrAccountAuthorizationChanged
	}
	if err = acquire(ctx, p.loginSem); err != nil {
		return wrapTimeoutStage("login_queue", err)
	}
	defer release(p.loginSem)
	device := p.deviceFor(ctx, current)
	st, err := p.loginAndSession(ctx, current.LoginBuffer, tcpProxy, fallbackDirect, device)
	if err != nil {
		return wrapTimeoutStage("longlink_login", err)
	}
	return p.db.PutSessionForAccount(ctx, current, st.Session.UIN, st.toBlob(), sessionExpiresAt(st, p.cfg.SessionTTL), tcpProxy)
}

func (p *Pool) invalidateExpected(ctx context.Context, accountID int64, proxy string, expected ...*store.WechatAccount) error {
	lock := p.lockFor(fmt.Sprintf("%d\x00%s", accountID, proxy))
	if err := acquire(ctx, lock); err != nil {
		return err
	}
	defer release(lock)
	acc, err := p.db.GetAccount(ctx, accountID)
	if err != nil {
		return err
	}
	if len(expected) > 0 && !acc.SameAuthorization(expected[0]) {
		return store.ErrAccountAuthorizationChanged
	}
	if saved, err := p.nativeRecoveryState(ctx, accountID, proxy); err == nil {
		// A stale PSK must not erase its independent rotating AutoKey.
		saved.PSK.ExpiredAt = time.Now().Add(-time.Second).Unix()
		_, err = p.db.ReplaceNativeSessionForAccount(ctx, acc, saved.recoveryRow, saved.Session.UIN, saved.toBlob(), saved.PSK.ExpiredAt)
		return err
	}
	if acc.SessionOnly() {
		return ErrCachedSessionUnavailable
	}
	if len(expected) > 0 {
		return p.db.InvalidateSessionForAccount(ctx, expected[0], proxy)
	}
	return p.Invalidate(ctx, accountID, proxy)
}

func (p *Pool) run(ctx context.Context, loginBuffer string, accountID int64, tcpProxy string, fallbackDirect bool, op func(context.Context, WmpfSession) (map[string]any, error), expected ...*store.WechatAccount) (map[string]any, error) {
	st, err := p.state(ctx, loginBuffer, accountID, tcpProxy, fallbackDirect, expected...)
	if err == nil {
		st.FallbackDirect = fallbackDirect
		res, err := op(ctx, st)
		if err == nil || tcpProxy == "" || !fallbackDirect || IsApplicationRequestRejection(err) || IsBusinessResponseRejection(err) || errors.Is(err, ErrLoginCodeMalformed) || st.CachedOnly {
			return res, err
		}
		_ = p.invalidateExpected(ctx, accountID, tcpProxy, expected...)
	}
	var recovery *CodeSessionRecoveryError
	if errors.As(err, &recovery) {
		return nil, err
	}
	if tcpProxy != "" && fallbackDirect && !(len(expected) > 0 && ProviderOf(expected[0]) == "ldplayer" && !p.HasReusableSession(ctx, accountID, "")) {
		st, err = p.state(ctx, loginBuffer, accountID, "", false, expected...)
		if err != nil {
			return nil, err
		}
		return op(ctx, st)
	}
	return nil, err
}

func (p *Pool) state(ctx context.Context, loginBuffer string, accountID int64, tcpProxy string, fallbackDirect bool, expected ...*store.WechatAccount) (WmpfSession, error) {
	// Include the queue wait in the login budget, not just the socket work.
	ctx, cancel := context.WithTimeout(ctx, p.cfg.LoginTimeout)
	defer cancel()
	acc, err := p.db.GetAccount(ctx, accountID)
	if err != nil {
		return WmpfSession{}, err
	}
	if len(expected) > 0 && !acc.SameAuthorization(expected[0]) {
		return WmpfSession{}, store.ErrAccountAuthorizationChanged
	}
	device := p.deviceFor(ctx, acc)
	if st, err := p.cachedSession(ctx, accountID, tcpProxy); err == nil {
		st.CachedOnly = acc.SessionOnly()
		st.Device = device
		return st, nil
	} else if acc.SessionOnly() && !p.hasNativeRecovery(ctx, accountID, tcpProxy) {
		return WmpfSession{}, ErrCachedSessionUnavailable
	} else if !errors.Is(err, sql.ErrNoRows) {
		return WmpfSession{}, err
	}
	lock := p.lockFor(fmt.Sprintf("%d\x00%s", accountID, tcpProxy))
	if err := acquire(ctx, lock); err != nil {
		return WmpfSession{}, wrapTimeoutStage("account_lock", err)
	}
	defer release(lock)
	acc, err = p.db.GetAccount(ctx, accountID)
	if err != nil {
		return WmpfSession{}, err
	}
	if len(expected) > 0 && !acc.SameAuthorization(expected[0]) {
		return WmpfSession{}, store.ErrAccountAuthorizationChanged
	}
	if st, err := p.cachedSession(ctx, accountID, tcpProxy); err == nil {
		st.CachedOnly = acc.SessionOnly()
		st.Device = device
		return st, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return WmpfSession{}, err
	}
	acc, err = p.db.GetAccount(ctx, accountID)
	if err != nil {
		return WmpfSession{}, err
	}
	if len(expected) > 0 && !acc.SameAuthorization(expected[0]) {
		return WmpfSession{}, store.ErrAccountAuthorizationChanged
	}
	if IsNativeOnlyAccount(acc) {
		if saved, err := p.nativeRecoveryState(ctx, accountID, tcpProxy); err == nil {
			restored, restoreErr := p.restoreNativeSession(ctx, acc, saved)
			if restoreErr != nil {
				return WmpfSession{}, &CodeSessionRecoveryError{Cause: restoreErr}
			}
			restored.CachedOnly = acc.SessionOnly()
			restored.Device = device
			return restored, nil
		}
		if acc.SessionOnly() {
			return WmpfSession{}, ErrCachedSessionUnavailable
		}
		if ProviderOf(acc) == "ldplayer" {
			if row, rowErr := p.db.GetSessionForRecovery(ctx, accountID, tcpProxy); rowErr == nil && row != nil {
				// Single-shot LDPlayer ticket was already consumed on this route;
				// never replay ManualAuth with it once native state is exhausted.
				return WmpfSession{}, ErrCachedSessionUnavailable
			}
		}
	}
	// Valid account credentials use saved-ticket login first, as in v0.2.49.
	// Do not let an optional native recovery failure mask that usable path.
	if err = acquire(ctx, p.loginSem); err != nil {
		return WmpfSession{}, wrapTimeoutStage("login_queue", err)
	}
	defer release(p.loginSem)
	st, err := p.loginAndSession(ctx, loginBuffer, tcpProxy, fallbackDirect, device)
	if err != nil {
		return WmpfSession{}, wrapTimeoutStage("longlink_login", err)
	}
	uin := st.Session.UIN
	expiresAt := sessionExpiresAt(st, p.cfg.SessionTTL)
	blob := st.toBlob()
	if err = p.db.PutSessionForAccount(ctx, acc, uin, blob, expiresAt, tcpProxy); err != nil {
		return WmpfSession{}, err
	}
	return st, nil
}

func (p *Pool) cachedSession(ctx context.Context, accountID int64, tcpProxy string) (WmpfSession, error) {
	row, err := p.db.GetSession(ctx, accountID, tcpProxy)
	legacyDeadline := errors.Is(err, sql.ErrNoRows)
	if legacyDeadline {
		row, err = p.db.GetSessionForRecovery(ctx, accountID, tcpProxy)
	}
	if err != nil {
		return WmpfSession{}, err
	}
	st, err := sessionFromBlob(row.SessionBlob)
	if err != nil {
		return WmpfSession{}, err
	}
	if st.PSK.ExpiredAt > 0 && st.PSK.ExpiredAt <= time.Now().Unix() {
		return WmpfSession{}, sql.ErrNoRows
	}
	if legacyDeadline {
		// Older releases capped the cache at 30 minutes even when the issued
		// PSK remained valid. Reuse that existing state without rewriting its
		// deadline or doing ManualAuth/OAuth; genuine rejection still rebuilds.
		key, keyErr := hex.DecodeString(st.PSK.PreSharedKey)
		ticket, ticketErr := hex.DecodeString(st.PSK.TicketEntry)
		if st.PSK.PSKType != 1 || st.PSK.ExpiredAt <= time.Now().Unix() ||
			keyErr != nil || len(key) == 0 || ticketErr != nil || len(ticket) == 0 || st.TCPProxy != tcpProxy {
			return WmpfSession{}, sql.ErrNoRows
		}
	}
	return st, nil
}

// This checks local eligibility only; it does not assert server acceptance.
func (p *Pool) HasReusableSession(ctx context.Context, accountID int64, tcpProxy string) bool {
	st, err := p.cachedSession(ctx, accountID, tcpProxy)
	if err != nil || st.PSK.PSKType != 1 || st.PSK.ExpiredAt <= time.Now().Unix() {
		return p.hasNativeRecovery(ctx, accountID, tcpProxy)
	}
	key, keyErr := hex.DecodeString(st.PSK.PreSharedKey)
	ticket, ticketErr := hex.DecodeString(st.PSK.TicketEntry)
	return keyErr == nil && len(key) > 0 && ticketErr == nil && len(ticket) > 0
}

func (p *Pool) lockFor(key string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l := p.locks[key]; l != nil {
		return l
	}
	l := make(chan struct{}, 1)
	p.locks[key] = l
	return l
}

func (p *Pool) codeLockFor(accountID int64) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if lock := p.codeLocks[accountID]; lock != nil {
		return lock
	}
	lock := make(chan struct{}, 1)
	p.codeLocks[accountID] = lock
	return lock
}

func (p *Pool) loginAndSession(ctx context.Context, loginBuffer, tcpProxy string, fallbackDirect bool, device DeviceIdentity) (WmpfSession, error) {
	if loginBuffer == "" {
		return WmpfSession{}, fmt.Errorf("login_buffer is empty")
	}
	// HTTPDNS is optional: leave time for the official hostname fallback when
	// both HTTPDNS endpoints are unreachable.
	dnsTimeout := min(p.cfg.ShortlinkTimeout, p.cfg.LoginTimeout/3)
	dnsCtx, cancelDNS := context.WithTimeout(ctx, dnsTimeout)
	targets, err := getLonglinkTargets(dnsCtx, dnsTimeout, p.cfg.DNSCacheTTL)
	cancelDNS()
	if err != nil {
		return WmpfSession{}, fmt.Errorf("HTTPDNS LongLink failed: %w", err)
	}
	targets = longlinkLoginTargets(targets, 6)
	st, err := tryLonglinkCandidates(ctx, targets, p.cfg.LoginTimeout, func(attemptCtx context.Context, target Target) (WmpfSession, error) {
		return p.loginTarget(attemptCtx, target, loginBuffer, tcpProxy, fallbackDirect, device)
	})
	if err != nil {
		return WmpfSession{}, err
	}
	st.ShortlinkTargets = getShortlinkTargets(ctx, p.cfg.ShortlinkTimeout, p.cfg.DNSCacheTTL)
	return st, nil
}

func tryLonglinkCandidates(ctx context.Context, targets []Target, timeout time.Duration, login func(context.Context, Target) (WmpfSession, error)) (WmpfSession, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var failures []error
	for i, t := range targets {
		if err := ctx.Err(); err != nil {
			return WmpfSession{}, fmt.Errorf("LongLink login cancelled after %d/%d candidates: %w", i, len(targets), errors.Join(append(failures, err)...))
		}
		// Split the remaining budget across candidates, so one silent endpoint
		// cannot consume all the time reserved for fallback addresses/ports.
		deadline, _ := ctx.Deadline()
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(targets)-i))
		st, err := login(attemptCtx, t)
		cancelAttempt()
		if err == nil {
			return st, nil
		}
		failures = append(failures, fmt.Errorf("candidate %d/%d %s: %w", i+1, len(targets), net.JoinHostPort(t.IP, strconv.Itoa(t.Port)), err))
		var rejected *ManualAuthRejectedError
		if errors.As(err, &rejected) && rejected.Code == -10 {
			// The endpoint accepted the handshake and rejected this ticket.
			// Trying the same ticket on every IP cannot repair it; let the
			// caller obtain a new login buffer within the remaining budget.
			return WmpfSession{}, fmt.Errorf("LongLink login rejected: %w", errors.Join(failures...))
		}
	}
	if len(failures) == 0 {
		failures = append(failures, fmt.Errorf("no LongLink candidates"))
	}
	return WmpfSession{}, fmt.Errorf("all LongLink candidates failed: %w", errors.Join(failures...))
}

func (p *Pool) loginTarget(ctx context.Context, target Target, loginBuffer, tcpProxy string, fallbackDirect bool, device DeviceIdentity) (WmpfSession, error) {
	mc, err := connectMmtls(ctx, target, p.cfg.LoginTimeout, tcpProxy, fallbackDirect)
	if err != nil {
		return WmpfSession{}, err
	}
	defer mc.close()
	meta, err := parseLoginBuffer(loginBuffer)
	if err != nil {
		return WmpfSession{}, err
	}
	appDeviceID := append([]byte(nil), device.AppDeviceID...)
	if device.empty() {
		if appDeviceID, err = randomAppDeviceID(); err != nil {
			return WmpfSession{}, err
		}
	}
	temp := &manualAuthTemp{}
	body, err := buildLoginBody(loginBuffer, meta.DeviceID, appDeviceID, temp)
	if err != nil {
		return WmpfSession{}, err
	}
	if err = mc.sendApp(cmdManualAuth, body); err != nil {
		return WmpfSession{}, fmt.Errorf("manualauth send: %w", err)
	}
	resp, err := mc.recvApp()
	if err != nil {
		return WmpfSession{}, fmt.Errorf("manualauth response: %w", err)
	}
	if resp.Cmd != cmdManualAuth {
		return WmpfSession{}, fmt.Errorf("manualauth failed: cmd=%d", resp.Cmd)
	}
	mar, err := parseLoginResponse(resp.Body, temp)
	if err != nil {
		return WmpfSession{}, err
	}
	appSess, err := extractSession(mar)
	if err != nil {
		return WmpfSession{}, err
	}
	appSess.DeviceID = meta.DeviceID
	appSess.HostAppID = meta.HostAppID
	autoAuth := autoAuthFromResponse(safeBytes(pbParse(mar)[3]), appDeviceID)
	psks, err := mc.extractPSKs()
	if err != nil {
		return WmpfSession{}, err
	}
	psk, ok := pickAccessPSK(psks)
	if !ok {
		return WmpfSession{}, fmt.Errorf("login finished but no access PSK was issued")
	}
	return WmpfSession{
		Session: appSess, AutoAuth: autoAuth, PSK: psk, RefreshPSK: pickRefreshPSK(psks), CreatedAt: time.Now(),
		TCPProxy: tcpProxy, FallbackDirect: fallbackDirect, Device: device,
	}, nil
}

func (p *Pool) sendEnvelope(ctx context.Context, st WmpfSession, envelope []byte) ([]byte, []byte, error) {
	return p.sendEnvelopeWithReplay(ctx, st, envelope, true)
}

func (p *Pool) sendEnvelopeWithReplay(ctx context.Context, st WmpfSession, envelope []byte, allowReplay bool) ([]byte, []byte, error) {
	if err := acquire(ctx, p.shortlinkSem); err != nil {
		return nil, nil, err
	}
	defer release(p.shortlinkSem)
	reqCtx, cancel := context.WithTimeout(ctx, p.cfg.ShortlinkTimeout)
	defer cancel()
	return send0RTT(reqCtx, st.ShortlinkTargets, st.PSK, st.Session.RecvKey, envelope, p.cfg.ShortlinkTimeout, st.TCPProxy, st.FallbackDirect, allowReplay)
}

func acquire(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func release(sem chan struct{}) {
	select {
	case <-sem:
	default:
	}
}

func sessionExpiresAt(st WmpfSession, ttl time.Duration) int64 {
	if st.PSK.ExpiredAt > 0 {
		return st.PSK.ExpiredAt
	}
	return time.Now().Unix() + int64(ttl.Seconds())
}

func (st WmpfSession) toBlob() map[string]any {
	blob := map[string]any{
		"session": map[string]any{
			"send_key":   encBytes(st.Session.SendKey),
			"recv_key":   encBytes(st.Session.RecvKey),
			"f9":         encBytes(st.Session.F9),
			"uin":        st.Session.UIN,
			"ticket":     encBytes(st.Session.Ticket),
			"device_id":  encBytes(st.Session.DeviceID),
			"host_appid": encBytes(st.Session.HostAppID),
		},
		"psk_entry": st.PSK,
		"native_autoauth": map[string]any{
			"device": encBytes(st.AutoAuth.Device), "key": encBytes(st.AutoAuth.Key),
			"enc_key": encBytes(st.AutoAuth.EncKey), "attempted_at": st.AutoAuth.AttemptedAt,
		},
		"shortlink_targets": targetsToAny(st.ShortlinkTargets),
		"tcp_proxy":         st.TCPProxy,
	}
	if st.RefreshPSK.PSKType == 2 {
		blob["refresh_psk_entry"] = st.RefreshPSK
	}
	return blob
}

func sessionFromBlob(blob map[string]any) (WmpfSession, error) {
	sm, ok := blob["session"].(map[string]any)
	if !ok {
		return WmpfSession{}, fmt.Errorf("session_blob missing session")
	}
	pm, ok := blob["psk_entry"].(map[string]any)
	if !ok {
		return WmpfSession{}, fmt.Errorf("session_blob missing psk_entry")
	}
	st := WmpfSession{
		Session: AppSession{
			SendKey:   decBytes(sm["send_key"]),
			RecvKey:   decBytes(sm["recv_key"]),
			F9:        decBytes(sm["f9"]),
			UIN:       int64FromAny(sm["uin"]),
			Ticket:    decBytes(sm["ticket"]),
			DeviceID:  decBytes(sm["device_id"]),
			HostAppID: decBytes(sm["host_appid"]),
		},
		PSK: pskEntry{
			PSKType:      int(int64FromAny(pm["psk_type"])),
			PreSharedKey: stringAny(pm["pre_shared_key"]),
			TicketEntry:  stringAny(pm["ticket_entry"]),
			Lifetime:     int64FromAny(pm["lifetime"]),
			ExpiredAt:    int64FromAny(pm["expired_at"]),
		},
		ShortlinkTargets: targetsFromAny(blob["shortlink_targets"]),
		TCPProxy:         stringAny(blob["tcp_proxy"]),
		CreatedAt:        time.Now(),
	}
	if am, ok := blob["native_autoauth"].(map[string]any); ok {
		st.AutoAuth = autoAuthState{Device: decBytes(am["device"]), Key: decBytes(am["key"]),
			EncKey: decBytes(am["enc_key"]), AttemptedAt: int64FromAny(am["attempted_at"])}
	}
	if rm, ok := blob["refresh_psk_entry"].(map[string]any); ok {
		st.RefreshPSK = pskEntry{
			PSKType:      int(int64FromAny(rm["psk_type"])),
			PreSharedKey: stringAny(rm["pre_shared_key"]), TicketEntry: stringAny(rm["ticket_entry"]),
			Lifetime: int64FromAny(rm["lifetime"]), ExpiredAt: int64FromAny(rm["expired_at"]),
		}
	}
	if len(st.ShortlinkTargets) == 0 {
		st.ShortlinkTargets = append([]Target(nil), shortlinkFallbackTargets...)
	}
	if len(st.Session.SendKey) == 0 || len(st.Session.RecvKey) == 0 || st.Session.UIN == 0 {
		return WmpfSession{}, fmt.Errorf("session_blob incomplete")
	}
	return st, nil
}

func encBytes(b []byte) map[string]any {
	if b == nil {
		b = []byte{}
	}
	return map[string]any{"__bytes__": hex.EncodeToString(b)}
}

func decBytes(v any) []byte {
	if m, ok := v.(map[string]any); ok {
		if s, ok := m["__bytes__"].(string); ok {
			b, _ := hex.DecodeString(s)
			return b
		}
	}
	if s, ok := v.(string); ok {
		return []byte(s)
	}
	return nil
}

func targetsToAny(ts []Target) [][]any {
	out := make([][]any, 0, len(ts))
	for _, t := range ts {
		out = append(out, []any{t.IP, t.Port})
	}
	return out
}

func targetsFromAny(v any) []Target {
	var out []Target
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	for _, it := range arr {
		pair, ok := it.([]any)
		if !ok || len(pair) < 2 {
			continue
		}
		out = append(out, Target{IP: stringAny(pair[0]), Port: int(int64FromAny(pair[1]))})
	}
	return out
}

func stringAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func int64FromAny(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return 0
	}
}
