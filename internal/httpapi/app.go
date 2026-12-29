package httpapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	httpSwagger "github.com/swaggo/http-swagger/v2"

	"yyb_go/internal/auth"
	"yyb_go/internal/eventlog"
	"yyb_go/internal/oauth"
	"yyb_go/internal/pcmgr"
	"yyb_go/internal/protocol"
	"yyb_go/internal/proxysource"
	"yyb_go/internal/qr"
	"yyb_go/internal/store"
)

type Config struct {
	MaintenanceSocket string
	UpdateProxy       string
	UpdateVersionURL  string
	ResourceRoot      string
	EmbeddedWebAssets bool
	DBFilename        string
	TCPProxy          string
	SessionTTL        time.Duration
	RequestTimeout    time.Duration
	AvatarTimeout     time.Duration
	ScanTimeout       time.Duration
	QRSessionTTL      time.Duration
	KeepAliveInterval time.Duration
	KeepAliveAhead    time.Duration
	ASRefreshMode     string
	DeviceIdentity    string
	QingLongType      string
	QingLongURL       string
	QingLongClientID  string
	QingLongSecret    string
	QingLongServer    string
	QingLongServerEnv string
	QingLongRepo      string
	QingLongRefMode   string
	AuthDriver        string
	AuthDSN           string
	AuthMySQLDSN      string
	IntegrationToken  string
	// ProtocolToken protects the legacy /wx* and /wxapp/* automation routes
	// when the service is reachable outside a trusted private network.
	ProtocolToken string
	// CORSAllowOrigins enables opt-in CORS (including OPTIONS preflight) on
	// external protocol and health routes only; empty keeps same-origin policy.
	CORSAllowOrigins []string
	AdminUser        string
	AdminPassword    string
	CookieSecure     bool
	EnablePCLogin    bool
	SessionDuration  time.Duration

	// NotifyChannel/Token/Topic configure the operator's offline notices.
	// Accounts with a script push channel also notify that channel unless
	// DisableAccountPushNotify is set.
	NotifyChannel            string
	NotifyToken              string
	NotifyTopic              string
	DisableAccountPushNotify bool

	// DisableCircuitBreaker turns off the local target/session hold-off that
	// stops repeating an upstream-rejected request.
	DisableCircuitBreaker bool

	// CodeMinGap spaces the upstream requests of one account; zero turns
	// pacing off. CodeMaxWait is the longest a request queues for its slot
	// before it is refused locally. tuning.json beside the database overrides
	// both without a restart.
	CodeMinGap  time.Duration
	CodeMaxWait time.Duration

	// LoginBudget caps the OAuth-layer calls (new login tickets, forced
	// refreshes) that business traffic may cause per account inside
	// LoginWindow; zero disables it. tuning.json overrides both at run time.
	LoginBudget int
	LoginWindow time.Duration

	// FreshSessionWindow is how long after a successful code a -14 is treated as
	// the AppID's own refusal and not repaired with a new login. Zero keeps the
	// default (protocol.DefaultFreshSessionWindow), so a Config that does not
	// set it behaves as before; a negative value switches the guard off.
	// tuning.json overrides it at run time.
	FreshSessionWindow time.Duration
	RecoveryCooldown   time.Duration

	// CodeDenyAppIDs adds AppIDs that code requests refuse on top of the
	// built-in website-application AppIDs; CodeAllowAppIDs lifts a refusal and
	// wins over both lists.
	CodeDenyAppIDs  []string
	CodeAllowAppIDs []string

	// DisableDynamicAppIDDeny turns off the learned deny list: an AppID whose
	// wx.login code request reaches the upstream and comes back without a code
	// is otherwise denied for every account and remembered across restarts.
	DisableDynamicAppIDDeny bool

	// DisableH5A8KeyFallback disables automatic fallback from H5 1254 (-12028)
	// to A8Key 5112 web confirmation; false keeps fallback enabled by default.
	DisableH5A8KeyFallback bool

	// DisableH5PreferNonAppstore keeps H5 fleet dispatch in default LRU order
	// instead of preferring non-appstore members; false prefers non-appstore.
	DisableH5PreferNonAppstore bool

	// CodeDynamicDenyThreshold is how many distinct accounts must fail an
	// AppID before it is denied (a fixed total of failures denies it too, so
	// single-account deployments are covered); zero keeps the default of two.
	CodeDynamicDenyThreshold int
}

type App struct {
	events             *eventlog.Logger
	updates            *updateChecker
	cfg                Config
	resources          resources
	db                 *store.DB
	pool               *protocol.Pool
	qr                 *qr.Client
	refreshCredentials func(context.Context, protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error)
	// oauthH5Invoke lets tests stub the web-authorize call behind the
	// /wx/oauth auto-exchange; nil means the real /wx/h5code invoke.
	oauthH5Invoke       wxappCall
	checkLogin          func(context.Context, protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error)
	fetchLoginBuffer    func(context.Context, protocol.LoginBufferCredentials) (string, error)
	exchangeAuthCode    func(context.Context, string, string) (protocol.LoginBufferResult, error)
	fetchUserInfo       func(context.Context, protocol.LoginBufferCredentials) (map[string]any, error)
	prepareScanSession  func(context.Context, *store.WechatAccount, string, bool) error
	renewNativeSession  func(context.Context, *store.WechatAccount, string, time.Duration, time.Duration, bool) (bool, error)
	qinglong            *qingLongClient
	auth                *auth.Store
	notifier            *offlineNotifier
	circuit             *circuitBreaker
	appIDs              *appIDPolicy
	dynamicAppIDs       *dynamicAppIDDeny
	pacer               *accountPacer
	codeBurst           *codeBurstLimiter
	h5PreferNonAppstore atomic.Bool

	mu                     sync.Mutex
	qrSessions             map[string]*qrLoginSession
	quickSessions          map[string]quickLoginSession
	rejectedAccountDevices map[int64]map[string]struct{}
	fleetDemoted           map[int64]fleetPenalty
	refreshLocksMu         sync.Mutex
	refreshLocks           map[int64]chan struct{}
	loginMu                sync.Mutex
	loginAttempts          map[string]loginAttempt
	proxyMu                sync.Mutex
	proxyLeases            map[int64]accountProxyLease
	proxyLeaseLocksMu      sync.Mutex
	proxyLeaseLocks        map[int64]chan struct{}
	keepAliveRetryMu       sync.Mutex
	keepAliveRetryAt       map[int64]time.Time
	circuitOutcomeMu       sync.Mutex
	renewalFailMu          sync.Mutex
	renewalFailSince       map[int64]time.Time
	panelSyncMu            sync.Mutex
	accountLinkMu          sync.Mutex
	serverLocMu            sync.Mutex
	serverLoc              *proxyLocation
	serverLocAt            time.Time
	serverLocEndpoint      string

	keepAliveCancel   context.CancelFunc
	keepAliveDone     chan struct{}
	accountLinkCancel context.CancelFunc
	accountLinkDone   chan struct{}
	deviceSubCancel   context.CancelFunc
	deviceSubDone     chan struct{}
}

var swaggerDocsHandler = httpSwagger.Handler(
	httpSwagger.URL("/openapi.json"),
	httpSwagger.DocExpansion("list"),
	httpSwagger.DeepLinking(true),
	httpSwagger.DefaultModelsExpandDepth(httpSwagger.ShowModel),
)

func NewApp(cfg Config) (*App, error) {
	cfg.ASRefreshMode = strings.ToLower(strings.TrimSpace(cfg.ASRefreshMode))
	switch cfg.ASRefreshMode {
	case "", "legacy_auth":
		cfg.ASRefreshMode = "legacy_auth"
	case "source":
	default:
		return nil, errors.New("YYB_APPSTORE_REFRESH_MODE must be source or legacy_auth")
	}
	cfg.DeviceIdentity = strings.ToLower(strings.TrimSpace(cfg.DeviceIdentity))
	switch cfg.DeviceIdentity {
	case "", protocol.DeviceIdentityStable:
		cfg.DeviceIdentity = protocol.DeviceIdentityStable
	case protocol.DeviceIdentityRandom:
	default:
		return nil, errors.New("YYB_DEVICE_IDENTITY must be stable or random")
	}
	cfg.NotifyChannel = strings.ToLower(strings.TrimSpace(cfg.NotifyChannel))
	cfg.NotifyToken = strings.TrimSpace(cfg.NotifyToken)
	cfg.NotifyTopic = strings.TrimSpace(cfg.NotifyTopic)
	switch {
	case cfg.NotifyChannel == "" || cfg.NotifyChannel == "none":
		cfg.NotifyChannel = ""
	case !validPushChannel(cfg.NotifyChannel):
		return nil, errors.New("YYB_NOTIFY_CHANNEL must be serverchan, pushplus, qywx or webhook")
	case cfg.NotifyToken == "":
		return nil, errors.New("YYB_NOTIFY_TOKEN is required when YYB_NOTIFY_CHANNEL is set")
	case cfg.NotifyChannel == "webhook":
		if _, err := validateWebhookURL(cfg.NotifyToken); err != nil {
			return nil, errors.New("YYB_NOTIFY_TOKEN must be a valid http:// or https:// URL when YYB_NOTIFY_CHANNEL is webhook")
		}
	}
	if cfg.ResourceRoot == "" {
		cfg.ResourceRoot = filepath.Join(".", "resource")
	}
	if cfg.DBFilename == "" {
		cfg.DBFilename = DefaultDBFilename
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 8 * time.Second
	}
	if cfg.AvatarTimeout == 0 {
		cfg.AvatarTimeout = 10 * time.Second
	}
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = 30 * time.Minute
	}
	if cfg.QRSessionTTL == 0 {
		cfg.QRSessionTTL = 5 * time.Minute
	}
	if cfg.KeepAliveInterval > 0 && cfg.KeepAliveAhead <= 0 {
		cfg.KeepAliveAhead = 4 * time.Minute
	}
	if cfg.QingLongServer == "" {
		cfg.QingLongServer = "yyb-go:8000"
	}
	cfg.QingLongServerEnv = strings.TrimSpace(cfg.QingLongServerEnv)
	if cfg.QingLongServerEnv == "" {
		cfg.QingLongServerEnv = defaultPanelServerEnvName
	} else if !validPanelEnvVarName.MatchString(cfg.QingLongServerEnv) {
		return nil, errors.New("YYB_QINGLONG_SERVER_ENV must be a valid environment variable name")
	}
	if cfg.QingLongRepo == "" {
		cfg.QingLongRepo = defaultQingLongRepo
	}
	if cfg.SessionDuration <= 0 {
		cfg.SessionDuration = 7 * 24 * time.Hour
	}
	res, err := ensureResources(cfg.ResourceRoot, cfg.EmbeddedWebAssets)
	if err != nil {
		return nil, err
	}
	dbPath, err := prepareDBPath(res.DB, cfg.DBFilename)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}
	loadSetting := func(key, fallback string) string {
		value, settingErr := db.GetSetting(context.Background(), key)
		if settingErr == nil {
			return value
		}
		return fallback
	}
	cfg.QingLongType = normalizePanelType(loadSetting(qingLongTypeSetting, cfg.QingLongType))
	loadPanelSetting := func(panelType, key, fallback string) string {
		value, settingErr := db.GetSetting(context.Background(), panelSettingKey(panelType, key))
		if settingErr == nil {
			return value
		}
		return loadSetting(key, fallback)
	}
	cfg.QingLongURL = loadPanelSetting(cfg.QingLongType, qingLongURLSetting, cfg.QingLongURL)
	cfg.QingLongClientID = loadPanelSetting(cfg.QingLongType, qingLongClientIDSetting, cfg.QingLongClientID)
	cfg.QingLongSecret = loadPanelSetting(cfg.QingLongType, qingLongSecretSetting, cfg.QingLongSecret)
	if normalizePanelType(cfg.QingLongType) == PanelTypeArcadia {
		cfg.QingLongClientID = "api-token"
	}
	poolCfg := protocol.DefaultConfig()
	poolCfg.SessionTTL = cfg.SessionTTL
	poolCfg.ShortlinkTimeout = cfg.RequestTimeout
	poolCfg.DeviceIdentity = cfg.DeviceIdentity
	// Zero disables the login budget, so a Config that does not set it (tests,
	// embedders) keeps the previous behaviour; main supplies the defaults.
	poolCfg.LoginBudget = cfg.LoginBudget
	poolCfg.LoginWindow = cfg.LoginWindow
	poolCfg.FreshSessionWindow = cfg.FreshSessionWindow
	poolCfg.RecoveryCooldown = cfg.RecoveryCooldown
	poolCfg.DisableH5A8KeyFallback = cfg.DisableH5A8KeyFallback
	pool := protocol.NewPool(poolCfg, db)
	qrClient := qr.NewClient(cfg.RequestTimeout)
	// The traffic limiter's configured values; tuning.json may override them at run time.
	trafficSettings := pacingSettings{
		MinGap:           cfg.CodeMinGap,
		MaxWait:          cfg.CodeMaxWait,
		LoginBudget:      cfg.LoginBudget,
		LoginWindow:      cfg.LoginWindow,
		FreshWindow:      protocol.EffectiveFreshWindow(cfg.FreshSessionWindow),
		RecoveryCooldown: protocol.EffectiveRecoveryCooldown(cfg.RecoveryCooldown),
	}
	burstLimit := defaultCodeBurstLimit
	if raw := strings.TrimSpace(loadSetting(codeBurstLimitSettingKey, "")); raw != "" {
		if parsed, convErr := strconv.Atoi(raw); convErr == nil && parsed >= 0 && parsed <= codeBurstMaxLimit {
			burstLimit = parsed
		}
	}
	burstWindow := defaultCodeBurstWindow
	if raw := strings.TrimSpace(loadSetting(codeBurstWindowMSSettingKey, "")); raw != "" {
		if parsed, convErr := strconv.ParseInt(raw, 10, 64); convErr == nil {
			dur := time.Duration(parsed) * time.Millisecond
			if dur >= codeBurstMinWindow && dur <= codeBurstMaxWindow {
				burstWindow = dur
			}
		}
	}
	_, _, pingInterval, pingTimeout := qr.SubscriptionSummary()
	pingChanged := false
	if raw := strings.TrimSpace(loadSetting(appstorePingIntervalSettingKey, "")); raw != "" {
		if parsed, convErr := strconv.ParseInt(raw, 10, 64); convErr == nil && parsed > 0 {
			pingInterval = time.Duration(parsed) * time.Second
			pingChanged = true
		}
	}
	if raw := strings.TrimSpace(loadSetting(appstorePingTimeoutSettingKey, "")); raw != "" {
		if parsed, convErr := strconv.ParseInt(raw, 10, 64); convErr == nil && parsed > 0 {
			pingTimeout = time.Duration(parsed) * time.Second
			pingChanged = true
		}
	}
	if pingChanged {
		qr.ConfigureAppstoreSubscription(pingInterval, pingTimeout)
	}
	if raw := strings.TrimSpace(loadSetting(h5A8KeyFallbackSettingKey, "")); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true":
			pool.SetH5A8KeyFallbackEnabled(true)
		case "0", "false":
			pool.SetH5A8KeyFallbackEnabled(false)
		}
	}
	h5PreferNonAppstore := !cfg.DisableH5PreferNonAppstore
	if raw := strings.TrimSpace(loadSetting(h5PreferNonAppstoreSettingKey, "")); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true":
			h5PreferNonAppstore = true
		case "0", "false":
			h5PreferNonAppstore = false
		}
	}
	app := &App{
		updates:            newUpdateChecker(cfg.UpdateProxy, cfg.UpdateVersionURL),
		cfg:                cfg,
		resources:          res,
		db:                 db,
		pool:               pool,
		qr:                 qrClient,
		refreshCredentials: qrClient.LoginBuffers().RefreshCredentials,
		checkLogin:         qrClient.LoginBuffers().CheckLogin,
		fetchLoginBuffer:   qrClient.LoginBuffers().FetchLoginBuffer,
		fetchUserInfo:      qrClient.LoginBuffers().FetchUserInfo,
		qinglong:           newQingLongClient(cfg.QingLongType, cfg.QingLongURL, cfg.QingLongClientID, cfg.QingLongSecret, cfg.RequestTimeout),
		notifier:           newOfflineNotifier(offlineNotifyTimeout),
		circuit:            newCircuitBreaker(defaultCircuitConfig()),
		appIDs:             newAppIDPolicy(cfg.CodeDenyAppIDs, cfg.CodeAllowAppIDs, db),
		dynamicAppIDs:      newDynamicAppIDDeny(db, cfg.CodeDynamicDenyThreshold, cfg.CodeAllowAppIDs, cfg.DisableDynamicAppIDDeny),
		pacer:              newAccountPacer(filepath.Join(res.DB, "tuning.json"), trafficSettings),
		codeBurst:          newCodeBurstLimiter(burstLimit, burstWindow),
		qrSessions:         map[string]*qrLoginSession{},
		quickSessions:      map[string]quickLoginSession{},
		fleetDemoted:       map[int64]fleetPenalty{},
		loginAttempts:      map[string]loginAttempt{},
		refreshLocks:       map[int64]chan struct{}{},
		proxyLeases:        map[int64]accountProxyLease{},
		proxyLeaseLocks:    map[int64]chan struct{}{},
		keepAliveRetryAt:   map[int64]time.Time{},
		renewalFailSince:   map[int64]time.Time{},
	}
	app.h5PreferNonAppstore.Store(h5PreferNonAppstore)
	// tuning.json changes the login budget and the fresh-session guard of the
	// running pool without a restart.
	app.pacer.onChange = func(s pacingSettings) {
		pool.SetLoginBudget(s.LoginBudget, s.LoginWindow)
		pool.SetFreshSessionWindow(s.FreshWindow)
		pool.SetRecoveryCooldown(s.RecoveryCooldown)
	}
	authDriver, authDSN, err := cfg.AuthDatabase()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if authDriver != "" && authDriver != "none" {
		authCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		authStore, authErr := auth.Open(authCtx, authDriver, authDSN)
		if authErr != nil {
			_ = db.Close()
			return nil, authErr
		}
		if authErr = authStore.BootstrapAdmin(authCtx, cfg.AdminUser, cfg.AdminPassword); authErr != nil {
			_ = authStore.Close()
			_ = db.Close()
			return nil, fmt.Errorf("bootstrap admin: %w", authErr)
		}
		app.auth = authStore
	}
	app.events, err = eventlog.New(db)
	if err != nil {
		if app.auth != nil {
			_ = app.auth.Close()
		}
		_ = db.Close()
		return nil, err
	}
	pool.SetEventLogger(app.events)
	app.events.Emit("system.started", eventlog.Fields{})
	app.startKeepAlive()
	app.startAccountLinkCleanup()
	return app, nil
}

func (a *App) Close() error {
	if a.updates != nil && a.updates.client != nil {
		a.updates.client.CloseIdleConnections()
	}
	if a.keepAliveCancel != nil {
		a.keepAliveCancel()
		<-a.keepAliveDone
		a.keepAliveCancel = nil
	}
	if a.accountLinkCancel != nil {
		a.stopAccountLinkCleanup()
	}
	if a.deviceSubCancel != nil {
		a.deviceSubCancel()
		<-a.deviceSubDone
		a.deviceSubCancel = nil
	}
	qr.StopAllDeviceSubscriptions()
	// Offline notices are bounded by offlineNotifyTimeout and may still read
	// the account's push setting; finish them before closing the database.
	a.notifier.wait()
	if a.db != nil {
		a.events.Emit("system.stopped", eventlog.Fields{})
		a.events.Close()
		if a.auth != nil {
			_ = a.auth.Close()
		}
		return a.db.Close()
	}
	return nil
}

func (a *App) Handler() http.Handler {
	if os.Getenv(gin.EnvGinMode) == "" {
		gin.SetMode(gin.ReleaseMode)
	}

	router := gin.New()
	router.Use(a.logRequests(), accessLogger(), gin.Recovery())

	router.Any("/login", gin.WrapF(a.handleLogin))
	router.Any("/register", gin.WrapF(a.handleRegister))
	router.Any("/logout", gin.WrapF(a.handleLogout))
	corsMW := a.protocolCORSMiddleware()
	healthHandler := func(c *gin.Context) {
		writeJSON(c.Writer, http.StatusOK, gin.H{"ok": true})
	}
	router.Any("/health", corsMW, healthHandler)
	// Compatibility for older copies of the public account cache checker.
	router.Any("/healthz", corsMW, healthHandler)
	router.Use(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/static/") {
			c.Header("Cache-Control", "no-cache")
		}
		c.Next()
	})
	router.StaticFS("/static", http.Dir(a.resources.Static))
	// Automation stays independent from browser sessions, but every protocol
	// route (including QR subpaths) must pass the configured token gate first.
	// Optional CORS runs before token auth so browser OPTIONS preflights succeed.
	protocolRoutes := router.Group("", corsMW, func(c *gin.Context) {
		if !a.authorizeProtocol(c.Writer, c.Request) {
			c.Abort()
			return
		}
		c.Next()
	})
	protocolRoutes.Any("/wx/oauth", gin.WrapF(a.handlePublicOAuth))
	protocolRoutes.Any("/api/qbbrowser/token", gin.WrapF(a.handleQBBrowserToken))
	protocolRoutes.Any("/wxapp/getCode", gin.WrapF(a.handleGetCode))
	protocolRoutes.Any("/wxapp/getPhoneNumber", gin.WrapF(a.handleGetPhoneNumber))
	protocolRoutes.Any("/wxapp/operateWxData", gin.WrapF(a.handleOperateWXData))
	protocolRoutes.Any("/wxapp/getWeRunData", gin.WrapF(a.handleGetWeRunData))
	protocolRoutes.Any("/wx/code", gin.WrapF(a.handleWXCodeAlias))
	protocolRoutes.Any("/wx/h5code", gin.WrapF(a.handleH5Code))
	protocolRoutes.Any("/wxapp/getH5Code", gin.WrapF(a.handleH5CodeAlias))
	protocolRoutes.Any("/wxapp/OAuthAuthorize", gin.WrapF(a.handleWxappOAuthAuthorize))
	protocolRoutes.Any("/wxapp/accounts", gin.WrapF(a.handleWxappAccounts))
	protocolRoutes.Any("/wx/getuserinfo", gin.WrapF(a.handleWXGetUserInfo))
	protocolRoutes.Any("/wx/encryptkey", gin.WrapF(a.handleWXEncryptKey))
	protocolRoutes.Any("/wx/getlatestuserkey", gin.WrapF(a.handleWXLatestUserKey))
	protocolRoutes.Any("/wx/getphonenumber", gin.WrapF(a.handleWXPhoneAlias))
	protocolRoutes.Any("/wx/cloud", gin.WrapF(a.handleWXCloud))
	protocolRoutes.Any("/wx/qrcodeauth", gin.WrapF(a.handleQRRoot))
	protocolRoutes.Any("/wx/qrcodeauth/*path", gin.WrapF(a.handleQR))
	protocolRoutes.Any("/wx/mpgeta8key", gin.WrapF(a.handleWXMPGetA8Key))
	protocolRoutes.Any("/wx/appmsgext", gin.WrapF(a.handleWXAppMsgExt))
	protocolRoutes.Any("/wx/appmsglike", gin.WrapF(a.handleWXAppMsgLike))
	docRoutes := router.Group("", a.requireDocumentationSession())
	docRoutes.Any("/openapi.json", gin.WrapF(a.handleOpenAPI))
	// Match the trailing slash explicitly so Gin cannot redirect before auth.
	docRoutes.Any("/openapi.json/", func(c *gin.Context) {
		writeError(c.Writer, http.StatusNotFound, "not found")
	})
	docRoutes.Any("/docs", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/docs/index.html")
	})
	docRoutes.Any("/docs/*path", gin.WrapF(a.handleDocs))
	router.GET("/integration/module-manifest.json", gin.WrapF(a.handleIntegrationManifest))
	router.GET("/integration/accounts", gin.WrapF(a.handleIntegrationAccounts))
	router.GET("/integration/accounts/proxy", gin.WrapF(a.handleIntegrationAccountProxy))
	router.POST("/integration/actions/get-code", gin.WrapF(a.handleIntegrationGetCode))
	router.POST("/integration/actions/refresh-account", gin.WrapF(a.handleIntegrationRefreshAccount))
	// Bearer-style one-time account links are intentionally public. The token
	// itself is a random secret; all management and link creation APIs remain
	// behind the browser session middleware below.
	router.Any("/account-link/:token", gin.WrapF(a.handleAccountLinkPage))
	router.Any("/account-link/:token/*path", gin.WrapF(a.handleAccountLink))

	router.Use(a.requireBrowserSession())
	router.Any("/settings", gin.WrapF(a.handleSettingsPage))
	router.Any("/users", gin.WrapF(a.handleUsersPage))
	router.Any("/api/auth/me", gin.WrapF(a.handleAuthMe))
	router.GET("/api/version", gin.WrapF(a.handleVersion))
	router.GET("/maintenance", gin.WrapF(a.handleMaintenancePage))
	router.GET("/logs", gin.WrapF(a.handleSystemLogsPage))
	router.GET("/api/system-logs", gin.WrapF(a.handleSystemLogs))
	router.GET("/api/maintenance", gin.WrapF(a.handleMaintenance))
	router.POST("/api/maintenance", gin.WrapF(a.handleMaintenance))
	router.Any("/api/auth/profile", gin.WrapF(a.handleProfile))
	router.Any("/api/scan-settings", gin.WrapF(a.handleScanSettings))
	router.Any("/api/circuit-settings", gin.WrapF(a.handleCircuitSettings))
	router.Any("/accounts/circuit-settings", gin.WrapF(a.handleCircuitSettings))
	router.Any("/api/scan-channels", gin.WrapF(a.handleScanChannels))
	router.Any("/api/appid-deny", gin.WrapF(a.handleAppIDDeny))
	router.Any("/api/fleet", gin.WrapF(a.handleFleetAPI))
	router.Any("/api/fleet/bind-many", gin.WrapF(a.handleFleetBindMany))
	router.Any("/api/fleet/dissolve", gin.WrapF(a.handleFleetDissolve))
	router.Any("/api/runtime-settings", gin.WrapF(a.handleRuntimeSettings))
	router.Any("/api/auth/password", gin.WrapF(a.handlePassword))
	router.Any("/api/auth/sessions", gin.WrapF(a.handleSessions))
	router.Any("/api/auth/users", gin.WrapF(a.handleUsers))
	router.Any("/api/auth/users/*path", gin.WrapF(a.handleUserAction))
	router.Any("/api/auth/registration", gin.WrapF(a.handleRegistrationSetting))
	router.Any("/api/account-links", gin.WrapF(a.handleAccountLinksAPI))
	router.Any("/api/account-links/*path", gin.WrapF(a.handleAccountLinksAPI))
	router.Any("/account-links", gin.WrapF(a.handleAccountLinksPage))
	router.Any("/", gin.WrapF(a.handleIndex))
	router.Any("/scan", gin.WrapF(a.handleScan))
	router.Any("/proxies", gin.WrapF(a.handleProxiesPage))
	router.Any("/runs", gin.WrapF(a.handleRuns))
	router.Any("/qr", gin.WrapF(a.handleQRRoot))
	router.Any("/qr/*path", gin.WrapF(a.handleQR))
	router.Any("/quick-login", gin.WrapF(a.handleQuickLoginRoot))
	router.Any("/quick-login/*path", gin.WrapF(a.handleQuickLogin))
	router.Any("/accounts", gin.WrapF(a.handleAccountsRoot))
	router.Any("/accounts/repair", gin.WrapF(a.handleAccountRepair))
	router.Any("/accounts/compact", gin.WrapF(a.handleAccountCompact))
	router.Any("/accounts/merge", gin.WrapF(a.handleAccountMerge))
	router.Any("/accounts/avatar", gin.WrapF(a.handleAccountAvatar))
	router.Any("/accounts/refresh", gin.WrapF(a.handleAccountRefresh))
	router.Any("/accounts/resync", gin.WrapF(a.handleAccountResync))
	router.Any("/accounts/remark", gin.WrapF(a.handleAccountRemark))
	router.Any("/accounts/status", gin.WrapF(a.handleAccountStatus))
	router.Any("/accounts/proxy", gin.WrapF(a.handleAccountProxy))
	router.Any("/accounts/proxy/test", gin.WrapF(a.handleAccountProxyTest))
	router.Any("/api/proxy-profiles", gin.WrapF(a.handleProxyProfiles))
	router.Any("/api/proxy-profiles/*path", gin.WrapF(a.handleProxyProfiles))
	router.Any("/api/proxy-location/recommend", gin.WrapF(a.handleProxyLocationRecommend))
	router.Any("/api/proxy-location/check", gin.WrapF(a.handleProxyLocationCheck))
	router.Any("/api/qinglong/status", gin.WrapF(a.handleQingLongStatus))
	router.Any("/api/qinglong/config", gin.WrapF(a.handleQingLongConfig))
	router.Any("/api/qinglong/sync", gin.WrapF(a.handleQingLongSync))
	router.Any("/api/qinglong/sync-all", gin.WrapF(a.handleQingLongSyncAll))
	router.Any("/api/qinglong/jobs", gin.WrapF(a.handleQingLongJobs))
	router.Any("/api/qinglong/jobs/enable", gin.WrapF(a.handleQingLongJobEnable))
	router.Any("/api/qinglong/jobs/run", gin.WrapF(a.handleQingLongJobRun))
	router.Any("/api/qinglong/jobs/log", gin.WrapF(a.handleQingLongJobLog))
	router.Any("/api/qinglong/runs", gin.WrapF(a.handleQingLongRuns))
	router.Any("/api/qinglong/runs/log", gin.WrapF(a.handleQingLongRunLog))
	router.Any("/api/qinglong/push", gin.WrapF(a.handleQingLongPush))
	// Keep the shorter /wx/* names used by existing YYB clients. The handlers
	// share the same session and retry logic as the canonical /wxapp/* routes.
	router.NoRoute(func(c *gin.Context) {
		writeError(c.Writer, http.StatusNotFound, "not found")
	})

	return router
}

func (a *App) handleAccountLinksPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	serveFileOrText(w, r, filepath.Join(a.resources.Templates, "account-links.html"), fallbackAccountLinksHTML)
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	serveFileOrText(w, r, filepath.Join(a.resources.Templates, "index.html"), fallbackIndexHTML)
}

func (a *App) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	path := filepath.Join(a.resources.Templates, "scan.html")
	data, err := os.ReadFile(path)
	if err != nil {
		serveFileOrText(w, r, path, fallbackScanHTML)
		return
	}
	// Desktop-WeChat authorization is experimental and remains opt-in.
	html := strings.ReplaceAll(string(data), "__YYB_PC_LOGIN_ENABLED__", fmt.Sprintf("%t", a.cfg.EnablePCLogin))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(html))
}

func (a *App) handleProxiesPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	serveFileOrText(w, r, filepath.Join(a.resources.Templates, "proxies.html"), fallbackProxiesHTML)
}

func (a *App) handleDocs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.URL.Path == "/docs/" {
		http.Redirect(w, r, "/docs/index.html", http.StatusFound)
		return
	}
	swaggerDocsHandler.ServeHTTP(w, r)
}

func (a *App) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeRawJSON(w, http.StatusOK, openAPISpec)
}

// qrGenerationContext keeps request-scoped values but detaches QR generation
// from client cancellation: navigating away from the scan page must not abort
// device registration or QR image fetching already in progress.
func qrGenerationContext(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
}

func logQRGenerationFailure(r *http.Request, stage string, err error) {
	log.Printf("qr: %s %s failed: %v", r.URL.Path, stage, err)
}

func (a *App) handleQRRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/qr" && r.URL.Path != "/wx/qrcodeauth" {
		writeError(w, http.StatusNotFound, "qr session not found")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	a.pruneQR()
	var body accountProxyIn
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	product, err := a.scanProduct(r, body.Product)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	ctx, cancel := qrGenerationContext(r, a.cfg.RequestTimeout+35*time.Second)
	defer cancel()
	normalizedBody, proxySpec, err := a.normalizeAccountProxyInput(ctx, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	client, resolvedProxy, err := a.qrClientForSpec(ctx, proxySpec)
	if err != nil {
		logQRGenerationFailure(r, "resolve proxy client", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if normalizedBody.ScanOnly && normalizedBody.ProviderProfileID != nil && normalizedBody.RegionCity != "" {
		if err := a.verifyRegionalScanExit(ctx, resolvedProxy, normalizedBody); err != nil {
			logQRGenerationFailure(r, "verify regional proxy exit", err)
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	img, err := client.GetQRCodeImageForProduct(ctx, product)
	if err != nil {
		logQRGenerationFailure(r, "generate QR image", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	a.mu.Lock()
	a.qrSessions[img.Session.ID] = &qrLoginSession{
		Session: img.Session, Client: client, ProxySpec: proxySpec, ProxyIn: normalizedBody,
		ImageBytes:     append([]byte(nil), img.ImageBytes...),
		DeferPanelSync: r.URL.Query().Get("panel_sync") == "defer",
	}
	keep := make(map[string]bool, len(a.qrSessions))
	for sid := range a.qrSessions {
		keep[sid] = true
	}
	a.mu.Unlock()
	path := a.resources.qrPath(img.Session.ID)
	// The in-memory copy above is authoritative. The file is only a cache for
	// deployments that serve the image endpoint after a process restart.
	_ = os.WriteFile(path, img.ImageBytes, 0o644)
	a.cleanupQR(keep)
	basePath := "/qr"
	if r.URL.Path == "/wx/qrcodeauth" {
		basePath = "/wx/qrcodeauth"
	}
	out := map[string]any{
		"product":    product,
		"session_id": img.Session.ID,
		"status":     img.Session.Status,
		"image_url":  basePath + "/" + img.Session.ID + "/image",
		"proxy":      proxysource.Mask(resolvedProxy),
	}
	if r.URL.Query().Get("as_base64") == "true" {
		out["image_base64"] = qr.DataURIJPEG(img.ImageBytes)
	} else {
		out["image_base64"] = nil
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleQR(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/qr/")
	if path == r.URL.Path {
		path = strings.TrimPrefix(r.URL.Path, "/wx/qrcodeauth/")
	}
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		writeError(w, http.StatusNotFound, "qr session not found")
		return
	}
	sessionID, action := parts[0], parts[1]
	switch action {
	case "image":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if login := a.getQRSession(sessionID); login != nil && len(login.ImageBytes) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(login.ImageBytes))
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(login.ImageBytes)
			return
		}
		path := a.resources.qrPath(sessionID)
		if _, err := os.Stat(path); err != nil {
			writeError(w, http.StatusNotFound, "qr image not found; the QR session may have expired")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, path)
	case "poll":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		login := a.getQRSession(sessionID)
		if login == nil {
			writeError(w, http.StatusNotFound, "qr session not found")
			return
		}
		result, err := login.Client.PollQRCode(r.Context(), login.Session)
		if err != nil {
			if isTerminalCallbackError(err) {
				a.retireCallbackFailedQRSession(login)
			}
			if writeCallbackError(w, err) {
				return
			}
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if terminalQR(result.Status) {
			a.dropQRSession(sessionID)
		}
		writeJSON(w, http.StatusOK, result)
	case "cancel":
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		// Refreshing the QR code must retire the previous session. It never
		// touched the account database, but dropping it prevents a delayed poll
		// or confirm request from completing an old scan unexpectedly.
		a.dropQRSession(sessionID)
		writeJSON(w, http.StatusOK, map[string]any{"status": "cancelled", "session_id": sessionID})
	case "confirm":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		login := a.getQRSession(sessionID)
		if login == nil {
			writeError(w, http.StatusNotFound, "qr session not found")
			return
		}
		result, err := a.getLoginBufferWithRetry(r.Context(), login)
		if err != nil {
			if isTerminalCallbackError(err) {
				a.retireCallbackFailedQRSession(login)
			}
			writeBufferError(w, err, login.ProxyIn.ScanOnly)
			return
		}
		// A refresh/cancel may have removed this session while the OAuth
		// exchange was in flight. Serialize the final write with cancellation
		// so an old QR request cannot create an account after it was retired.
		login.mu.Lock()
		dropAfterConfirm := false
		defer func() {
			login.mu.Unlock()
			if dropAfterConfirm {
				a.dropQRSession(sessionID)
			}
		}()
		if login.cancelled {
			writeError(w, http.StatusConflict, "qr session cancelled")
			return
		}
		var userInfo map[string]any
		if ui, err := login.Client.LoginBuffers().FetchUserInfo(r.Context(), result.Credentials); err == nil {
			userInfo = ui
		}
		existed, err := a.accountExistsBeforeScan(r.Context(), result.Credentials.OpenID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := a.ensureScannedAccountAllowed(r, result.Credentials.OpenID); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		acc, err := a.storeFromScan(r.Context(), result.LoginBuffer, result.Credentials, userInfo, login.ProxyIn.ScanOnly)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := a.claimScannedAccount(r, acc.ID); err != nil {
			login.cancelled = true
			dropAfterConfirm = true
			if !existed {
				a.deleteFailedScannedAccount(r.Context(), acc)
			}
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		if err := a.saveNewAccountProxy(r.Context(), acc.ID, existed, login.ProxyIn, login.ProxySpec); err != nil {
			login.cancelled = true
			dropAfterConfirm = true
			if !existed {
				// Do not leave a phantom account when the optional proxy save fails.
				a.deleteFailedScannedAccount(r.Context(), acc)
			}
			writeError(w, http.StatusInternalServerError, "保存账号代理失败: "+err.Error())
			return
		}
		dropAfterConfirm = true
		if err := a.activateScannedAccount(r.Context(), acc); err != nil {
			writeProtocolCallError(w, err)
			return
		}
		if login.DeferPanelSync {
			a.autoSyncAfterScanLater(acc, deferredPanelSyncDelay)
		} else {
			a.autoSyncAfterScan(acc)
		}
		writeJSON(w, http.StatusOK, acc.Public())
	default:
		writeError(w, http.StatusNotFound, "qr session not found")
	}
}

func (a *App) handleAccountsRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/accounts" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		accounts, err := a.visibleAccounts(r)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out, ok := a.accountListForRequest(w, r, accounts)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, out)
	case http.MethodDelete:
		acc, ok := a.resolveAccountForDelete(w, r)
		if !ok {
			return
		}
		cleanup, err := a.cleanupAccountFromQingLong(r.Context(), acc)
		if err != nil {
			writeError(w, http.StatusBadGateway, "青龙关联数据清理失败，本地账号未删除："+err.Error())
			return
		}
		deletedProduct := acc.ScanProduct()
		deletedGUID, _ := acc.Credentials["device_guid"].(string)
		if err := a.deleteAccountWithOwner(r.Context(), acc.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if deletedGUID != "" {
			a.releaseUnusedDeviceSubscription(r.Context(), deletedProduct, deletedGUID)
		}
		a.invalidateProxyLease(acc.ID)
		a.clearKeepAliveRetry(acc.ID)
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted": acc.ID, "openid": acc.OpenID,
			"qinglong_cleanup": cleanup.Status, "env_entries_removed": cleanup.EnvEntriesRemoved,
			"tasks_deleted": cleanup.TasksDeleted,
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *App) handleAccountAvatar(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/accounts/avatar" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	acc, ok := a.resolveAccountFromQuery(w, r)
	if !ok {
		return
	}
	a.serveAvatar(w, r, acc)
}

func (a *App) handleAccountRefresh(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/accounts/refresh" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body accountRefIn
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Ref == "" {
		a.refreshAll(w, r)
		return
	}
	acc, ok := a.resolveAccountRef(w, r, body.Ref)
	if !ok {
		return
	}
	status, refreshErr := a.refreshLiveness(r.Context(), acc)
	writeJSON(w, http.StatusOK, refreshOut(acc, status, refreshErr))
}

func (a *App) handleAccountResync(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/accounts/resync" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body accountRefIn
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Ref == "" {
		a.resyncAll(w, r)
		return
	}
	acc, ok := a.resolveAccountRef(w, r, body.Ref)
	if !ok {
		return
	}
	updated, err := a.resyncProfile(r.Context(), acc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated.Public())
}

func (a *App) handleGetCode(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wxapp/getCode") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpGetCode), false, a.invokeGetCode)
}

func (a *App) handleWXCodeAlias(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wx/code") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpGetCode), false, a.invokeGetCode)
}

// handleH5Code serves POST /wx/h5code: an official-account web OAuth code
// fetched over the account's own YYB session, for scripts that need the code a
// WeChat authorization page appends to their redirect_uri. A wx.login code
// request with these AppIDs returns nothing and costs the account its
// authorization, so H5 scripts must use this route instead.
func (a *App) handleH5Code(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wx/h5code") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpH5Code), false, a.invokeH5Code)
}

func (a *App) handleH5CodeAlias(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wxapp/getH5Code") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpH5Code), false, a.invokeH5Code)
}

// Empty codes can be account-wide failures. Count distinct primary groups,
// never several channel identities of one WeChat as independent evidence.
// Learning only creates a temporary hold; an explicit allowance always wins.
func (a *App) learnDeniedAppID(acc *store.WechatAccount, appID string, callErr error) {
	if !errors.Is(callErr, protocol.ErrLoginCodeUnavailable) || a.appIDs.isAllowed(appID) {
		return
	}
	groupID := acc.ID
	if primary := fleetPrimaryOf(acc); primary > 0 {
		groupID = primary
	}
	denied := a.dynamicAppIDs.recordStrike(appID, groupID)
	if !denied {
		return
	}
	log.Printf("protocol: app id=%s temporarily deferred after repeated empty codes (account id=%d); next normal request may recheck after cooldown", appID, acc.ID)
	a.events.Emit("protocol.appid_dynamic_denied", eventlog.ForAccount(acc).WithTarget(appID, eventlog.OpGetCode, ""))
}

func (a *App) handleGetPhoneNumber(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wxapp/getPhoneNumber") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpGetPhoneNumber), false, a.invokeGetPhoneNumber)
}

func (a *App) handleWXPhoneAlias(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wx/getphonenumber") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpGetPhoneNumber), false, a.invokeGetPhoneNumber)
}

func (a *App) handleOperateWXData(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wxapp/operateWxData") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpOperateWXData), true, a.invokeOperateWXData)
}

// handleGetWeRunData serves POST /wxapp/getWeRunData: wx.getWeRunData over the
// account's own protocol session. The PC/WMPF session may answer -12000
// "need confirm" for scope.werun; GetWeRunData completes the native
// js-authorize/js-authorize-confirm exchange and retries once.
func (a *App) handleGetWeRunData(w http.ResponseWriter, r *http.Request) {
	if !acceptWXAppRoute(w, r, "/wxapp/getWeRunData") {
		return
	}
	a.callWXApp(w, withWXOperation(r, eventlog.OpOperateWXData), false, a.invokeGetWeRunData)
}

func (a *App) handleWXEncryptKey(w http.ResponseWriter, r *http.Request) {
	a.handleNamedWXOperation(w, r, "/wx/encryptkey", encryptKeyOperation, true)
}

// handleWXLatestUserKey exposes the client-side getLatestUserKey name while
// forwarding the corresponding operateWxData encryption-key operation.
func (a *App) handleWXLatestUserKey(w http.ResponseWriter, r *http.Request) {
	a.handleNamedWXOperation(w, r, "/wx/getlatestuserkey", encryptKeyOperation, true)
}

func (a *App) handleWXCloud(w http.ResponseWriter, r *http.Request) {
	a.handleNamedWXOperation(w, r, "/wx/cloud", "cloud.callFunction", true)
}

func (a *App) handleWXMPGetA8Key(w http.ResponseWriter, r *http.Request) {
	a.handleNamedWXOperation(w, r, "/wx/mpgeta8key", "mpGetA8Key", true)
}

func (a *App) handleWXAppMsgExt(w http.ResponseWriter, r *http.Request) {
	a.handleNamedWXOperation(w, r, "/wx/appmsgext", "appmsgext", true)
}

func (a *App) handleWXAppMsgLike(w http.ResponseWriter, r *http.Request) {
	a.handleNamedWXOperation(w, r, "/wx/appmsglike", "appmsglike", true)
}

// handleNamedWXOperation adapts named /wx/* compatibility calls to the
// generic operateWxData transport. Callers may provide a complete payload;
// otherwise a minimal api_name/data envelope is generated.
func (a *App) handleNamedWXOperation(w http.ResponseWriter, r *http.Request, path, apiName string, requirePayload bool) {
	if !acceptWXAppRoute(w, r, path) {
		return
	}
	var body wxappRequest
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Payload == nil {
		if requirePayload {
			writeError(w, http.StatusBadRequest, "payload is required for "+apiName)
			return
		}
		body.Payload = map[string]any{"api_name": apiName, "data": map[string]any{}, "env": 1}
	}
	result, err := a.invokeNamedWXOperation(r.Context(), body, apiName)
	if err != nil {
		var expired accountExpiredError
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "account not found: "+body.Ref)
			return
		case errors.As(err, &expired):
			writeAccountExpired(w, expired)
			return
		case strings.Contains(err.Error(), " is required"):
			writeError(w, http.StatusBadRequest, err.Error())
			return
		case writeIfCircuitOpen(w, err):
			return
		}
		writeProtocolCallError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) invokeNamedWXOperation(ctx context.Context, body wxappRequest, apiName string) (map[string]any, error) {
	if body.Ref == "" {
		return nil, fmt.Errorf("ref is required")
	}
	if body.AppID == "" {
		return nil, fmt.Errorf("app_id is required")
	}
	acc, err := a.db.ResolveAccount(ctx, strings.TrimSpace(body.Ref))
	if err != nil {
		return nil, err
	}
	if body.Payload == nil {
		body.Payload = map[string]any{"api_name": apiName, "data": map[string]any{}, "env": 1}
	}
	if apiName == encryptKeyOperation {
		body.Payload = normalizeEncryptKeyPayload(body.Payload)
	}
	result, err := a.invokeWithFleet(withWXOperationContext(ctx, eventlog.OpOperateWXData), acc, body.AppID, body.Payload, a.invokeOperateWXData)
	if err != nil {
		return nil, err
	}
	return map[string]any{"openid": acc.OpenID, "result": result}, nil
}

// normalizeEncryptKeyPayload accepts the client API spelling used by
// wx.getUserCryptoManager().getLatestUserKey(). The operateWxData operation is
// named webapi_getuserencryptkey; only the operation name is adapted and all
// business data is preserved unchanged.
func normalizeEncryptKeyPayload(payload map[string]any) map[string]any {
	if payload == nil {
		return nil
	}
	out := make(map[string]any, len(payload))
	for key, value := range payload {
		out[key] = value
	}
	if name, ok := out["api_name"].(string); ok && isEncryptKeyOperationAlias(name) {
		out["api_name"] = encryptKeyOperation
	}
	if nested, ok := out["data"].(map[string]any); ok {
		copyNested := make(map[string]any, len(nested))
		for key, value := range nested {
			copyNested[key] = value
		}
		if name, ok := copyNested["api_name"].(string); ok && isEncryptKeyOperationAlias(name) {
			copyNested["api_name"] = encryptKeyOperation
		}
		out["data"] = copyNested
	}
	return out
}

const encryptKeyOperation = "webapi_getuserencryptkey"

func isEncryptKeyOperationAlias(name string) bool {
	return name == "getLatestUserKey" || name == "getUserEncryptKey"
}

func (a *App) handleWXGetUserInfo(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/wx/getuserinfo" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body accountRefIn
	if r.Method == http.MethodPost {
		if err := decodeOptionalJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
	} else {
		body.Ref = r.URL.Query().Get("ref")
	}
	acc, ok := a.resolveAccountRef(w, r, body.Ref)
	if !ok {
		return
	}
	if len(acc.Credentials) == 0 {
		writeError(w, http.StatusConflict, "account has no login credentials")
		return
	}
	if accountStatus(acc) == "expired" {
		writeError(w, http.StatusConflict, "account login_buffer expired; re-scan required")
		return
	}
	// Same gate as /wx/code: an unknown-status account past its cached expiry
	// must not hit the upstream and turn a lapsed credential into a rejection.
	if accountNeedsRescan(acc) {
		writeError(w, http.StatusConflict, "account credentials expired; re-scan required")
		return
	}
	proxyValue, fallbackDirect, err := a.resolveAccountProxy(r.Context(), acc.ID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "resolve account proxy failed: "+err.Error())
		return
	}
	creds := protocol.CredentialsFromMap(acc.Credentials)
	info, err := a.fetchUserInfoWithProxy(r.Context(), creds, proxyValue, fallbackDirect)
	if err != nil {
		if status, _ := a.refreshLivenessWithProxy(r.Context(), acc, proxyValue, fallbackDirect); status == "alive" {
			if fresh, getErr := a.db.GetAccount(r.Context(), acc.ID); getErr == nil {
				acc = fresh
				info, err = a.fetchUserInfoWithProxy(r.Context(), protocol.CredentialsFromMap(acc.Credentials), proxyValue, fallbackDirect)
			}
		}
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "getuserinfo failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"openid": acc.OpenID, "user_info": info})
}

func acceptWXAppRoute(w http.ResponseWriter, r *http.Request, path string) bool {
	if r.URL.Path != path {
		writeError(w, http.StatusNotFound, "not found")
		return false
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

type accountRefIn struct {
	Ref string `json:"ref"`
}

type wxappRequest struct {
	Ref     string         `json:"ref"`
	AppID   string         `json:"app_id"`
	Payload map[string]any `json:"payload"`
}

type wxappCall func(ctx context.Context, acc *store.WechatAccount, appID string, payload map[string]any, proxyValue string, fallbackDirect bool) (map[string]any, error)

func (a *App) callWXApp(w http.ResponseWriter, r *http.Request, requirePayload bool, call wxappCall) {
	if !a.authorizeProtocol(w, r) {
		return
	}
	var body wxappRequest
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Ref == "" {
		writeError(w, http.StatusBadRequest, "ref is required")
		return
	}
	if body.AppID == "" {
		writeError(w, http.StatusBadRequest, "app_id is required")
		return
	}
	if requirePayload && body.Payload == nil {
		writeError(w, http.StatusBadRequest, "payload is required")
		return
	}
	acc, ok := a.resolveAccountRef(w, r, body.Ref)
	if !ok {
		return
	}
	if wxOperation(r.Context()) == eventlog.OpGetCode && !a.allowCodeBurst(w, acc, body.AppID) {
		return
	}
	result, err := a.invokeWithFleet(r.Context(), acc, body.AppID, body.Payload, call)
	if err != nil {
		var expired accountExpiredError
		switch {
		case errors.As(err, &expired):
			writeAccountExpired(w, expired)
		case writeIfCircuitOpen(w, err):
		case writeIfAppIDDenied(w, err):
		default:
			writeProtocolCallError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"openid": acc.OpenID,
		"account": map[string]any{
			"id":       acc.ID,
			"alias":    acc.Alias,
			"nickname": acc.Nickname,
			"remark":   acc.Remark,
		},
		"result": result,
	})
}

// authorizeProtocol is opt-in for backwards compatibility. When configured,
// every automation request must carry the token; this prevents a public
// YYB_SERVER address plus a numeric account id from being abused by scanners.
func (a *App) protocolCORSMiddleware() gin.HandlerFunc {
	allowAll := false
	allowed := map[string]struct{}{}
	for _, raw := range a.cfg.CORSAllowOrigins {
		origin := strings.TrimRight(strings.TrimSpace(raw), "/")
		if origin == "" {
			continue
		}
		if origin == "*" {
			allowAll = true
			continue
		}
		allowed[strings.ToLower(origin)] = struct{}{}
	}
	return func(c *gin.Context) {
		if !allowAll && len(allowed) == 0 {
			c.Next()
			return
		}
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		isPreflight := c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != ""
		var matchedOrigin string
		switch {
		case allowAll:
			matchedOrigin = "*"
		case origin != "":
			if _, ok := allowed[strings.ToLower(strings.TrimRight(origin, "/"))]; ok {
				matchedOrigin = origin
			}
		}
		if matchedOrigin != "" {
			c.Header("Access-Control-Allow-Origin", matchedOrigin)
			if matchedOrigin != "*" {
				c.Writer.Header().Add("Vary", "Origin")
			}
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Requested-With")
			c.Header("Access-Control-Max-Age", "600")
		}
		if isPreflight {
			if matchedOrigin != "" {
				c.AbortWithStatus(http.StatusNoContent)
			} else {
				c.AbortWithStatus(http.StatusForbidden)
			}
			return
		}
		c.Next()
	}
}

func (a *App) authorizeProtocol(w http.ResponseWriter, r *http.Request) bool {
	expected := strings.TrimSpace(a.cfg.ProtocolToken)
	if expected == "" {
		return true
	}
	provided := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		writeError(w, http.StatusUnauthorized, "invalid protocol token")
		return false
	}
	return true
}

func decodeOptionalJSON(r *http.Request, dst any) error {
	err := json.NewDecoder(r.Body).Decode(dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (a *App) resolveAccountFromQuery(w http.ResponseWriter, r *http.Request) (*store.WechatAccount, bool) {
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if ref == "" {
		writeError(w, http.StatusBadRequest, "ref query param is required")
		return nil, false
	}
	return a.resolveAccountRef(w, r, ref)
}

func (a *App) resolveAccountRef(w http.ResponseWriter, r *http.Request, ref string) (*store.WechatAccount, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		writeError(w, http.StatusBadRequest, "ref is required")
		return nil, false
	}
	acc, err := a.db.ResolveAccount(r.Context(), ref)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "account not found: "+ref)
		} else {
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return nil, false
	}
	if !a.accountVisible(r, acc.ID) {
		writeError(w, http.StatusNotFound, "账号不存在")
		return nil, false
	}
	return acc, true
}

func (a *App) browserUser(r *http.Request) *auth.User {
	user, _ := currentAuth(r)
	if user != nil || a.auth == nil {
		return user
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return nil
	}
	user, _, err = a.auth.UserBySession(r.Context(), cookie.Value)
	if err != nil {
		return nil
	}
	return user
}

func (a *App) accountVisible(r *http.Request, accountID int64) bool {
	user := a.browserUser(r)
	if a.auth == nil || user == nil || user.Role == "admin" {
		return true
	}
	owner, err := a.auth.AccountOwner(r.Context(), accountID)
	return err == nil && owner == user.ID
}

func (a *App) visibleAccounts(r *http.Request) ([]*store.WechatAccount, error) {
	accounts, err := a.db.ListAccounts(r.Context())
	if err != nil || a.auth == nil {
		return accounts, err
	}
	user := a.browserUser(r)
	if user == nil || user.Role == "admin" {
		return accounts, nil
	}
	return a.accountsOwnedBy(r.Context(), user.ID, accounts)
}

func (a *App) accountsOwnedBy(ctx context.Context, userID int64, accounts []*store.WechatAccount) ([]*store.WechatAccount, error) {
	owned, err := a.auth.AccountIDs(ctx, userID)
	if err != nil {
		return nil, err
	}
	visible := make([]*store.WechatAccount, 0, len(accounts))
	for _, account := range accounts {
		if _, ok := owned[account.ID]; ok {
			visible = append(visible, account)
		}
	}
	return visible, nil
}

func (a *App) refreshAll(w http.ResponseWriter, r *http.Request) {
	accounts, err := a.visibleAccounts(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(accounts))
	for _, acc := range accounts {
		status, refreshErr := a.refreshLiveness(r.Context(), acc)
		out = append(out, refreshOut(acc, status, refreshErr))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) claimScannedAccount(r *http.Request, accountID int64) error {
	if a.auth == nil {
		return nil
	}
	user := a.browserUser(r)
	if user == nil || user.Role == "admin" {
		return nil
	}
	owner, err := a.auth.AccountOwner(r.Context(), accountID)
	if err == nil && owner != user.ID {
		return errors.New("该 YYB 账号已属于其他用户")
	}
	return a.auth.ClaimAccount(r.Context(), accountID, user.ID)
}

func (a *App) ensureScannedAccountAllowed(r *http.Request, openID string) error {
	if a.auth == nil {
		return nil
	}
	user := a.browserUser(r)
	if user == nil || user.Role == "admin" {
		return nil
	}
	existing, err := a.db.GetAccountByOpenID(r.Context(), openID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	owner, ownerErr := a.auth.AccountOwner(r.Context(), existing.ID)
	if ownerErr == nil && owner == user.ID {
		return nil
	}
	if ownerErr != nil && errors.Is(ownerErr, sql.ErrNoRows) {
		return errors.New("该账号已存在但尚未分配给普通用户，请联系管理员")
	}
	return errors.New("该 YYB 账号已属于其他用户")
}

func (a *App) resyncAll(w http.ResponseWriter, r *http.Request) {
	accounts, err := a.visibleAccounts(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]store.AccountPublic, 0, len(accounts))
	for _, acc := range accounts {
		updated, err := a.resyncProfile(r.Context(), acc)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, a.enrichAccountPublic(updated))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) channelHealth(acc *store.WechatAccount) (protocolHealth, renewalHealth string) {
	if accountStatus(acc) == "expired" || acc.SessionOnly() {
		return "", ""
	}
	if _, failing := a.renewalFailureSince(acc.ID); failing {
		renewalHealth = "failing"
	}
	return a.circuit.protocolHealth(acc.ID), renewalHealth
}

func (a *App) enrichAccountPublic(acc *store.WechatAccount) store.AccountPublic {
	if acc == nil {
		return store.AccountPublic{}
	}
	pub := acc.Public()
	if pub.Status != nil && *pub.Status == "expired" {
		return pub
	}
	pub.ProtocolHealth, pub.RenewalHealth = a.channelHealth(acc)
	if pub.ScanProduct != "appstore" && pub.ScanProduct != "gameassist" {
		return pub
	}
	guid := ""
	if acc.Credentials != nil {
		guid, _ = acc.Credentials["device_guid"].(string)
	}
	st := qr.LookupDeviceSubscription(pub.ScanProduct, guid)
	if st != nil {
		pub.Heartbeat = &store.AccountHeartbeat{
			Connected:       st.Connected,
			IntervalSeconds: st.IntervalSeconds,
			LastPingAt:      st.LastPingAt,
			NextPingAt:      st.NextPingAt,
		}
	}
	return pub
}

// releaseUnusedDeviceSubscription 仅在没有任何未失效账号继续绑定相同 device_guid 时停止对应订阅。
func (a *App) releaseUnusedDeviceSubscription(ctx context.Context, product, guid string) {
	guid = strings.TrimSpace(guid)
	if guid == "" || a.db == nil {
		return
	}
	if product == "" {
		product = "appstore"
	}
	if product != "appstore" && product != "gameassist" {
		return
	}
	accounts, err := a.db.ListAccounts(ctx)
	if err != nil {
		return
	}
	for _, acc := range accounts {
		if acc == nil || accountStatus(acc) == "expired" || acc.Credentials == nil {
			continue
		}
		if acc.ScanProduct() != product {
			continue
		}
		if other, _ := acc.Credentials["device_guid"].(string); strings.EqualFold(strings.TrimSpace(other), guid) {
			return
		}
	}
	qr.StopDeviceSubscription(product, guid)
}

var deviceSubReconcileInterval = 30 * time.Second

// StartDeviceSubscriptions 在后台立即并周期性对账设备订阅守护集合，
// 保证重启无网后退避自愈，并及时回收已过期/已删除/换设备账号留下的孤儿订阅。
func (a *App) StartDeviceSubscriptions() {
	if a.db == nil {
		return
	}
	a.mu.Lock()
	if a.deviceSubCancel != nil {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.deviceSubCancel = cancel
	a.deviceSubDone = done
	a.mu.Unlock()

	go func() {
		defer close(done)
		a.reconcileDeviceSubscriptions(ctx)
		ticker := time.NewTicker(deviceSubReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.reconcileDeviceSubscriptions(ctx)
			}
		}
	}()
}

func (a *App) reconcileDeviceSubscriptions(ctx context.Context) {
	if a.db == nil || ctx.Err() != nil {
		return
	}
	a.pruneQR()
	a.pruneQuickSessions()

	accounts, err := a.db.ListAccounts(ctx)
	if err != nil || ctx.Err() != nil {
		return
	}
	keepKeys := map[string]struct{}{}
	desired := make([]qr.DesiredDeviceSubscription, 0, len(accounts))
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return
		}
		if acc == nil || accountStatus(acc) == "expired" || acc.Credentials == nil {
			continue
		}
		product := acc.ScanProduct()
		if product != "appstore" && product != "gameassist" {
			continue
		}
		guid, _ := acc.Credentials["device_guid"].(string)
		guid = strings.TrimSpace(guid)
		if guid == "" {
			continue
		}
		key, ok := qr.DeviceSubscriptionKey(product, guid)
		if !ok {
			continue
		}
		if setting, serr := a.db.AccountProxySettingOrDefault(ctx, acc.ID); serr == nil && setting.Mode == "api" {
			continue
		}
		// Always mark the account's key as referenced before resolving its proxy,
		// so a temporary proxy lookup failure only skips reconnect instead of evicting it.
		keepKeys[key] = struct{}{}
		qimei, _ := acc.Credentials["device_qimei36"].(string)
		if product == "appstore" {
			qimei = qr.EffectiveAppstoreQimei36(guid, qimei)
		}
		proxyValue, fallbackDirect, perr := a.resolveWXAppProxy(ctx, acc.ID)
		if perr != nil {
			continue
		}
		desired = append(desired, qr.DesiredDeviceSubscription{
			Product:        product,
			GUID:           guid,
			Qimei36:        qimei,
			ProxyValue:     proxyValue,
			FallbackDirect: fallbackDirect,
		})
	}

	a.mu.Lock()
	qrSnapshot := make([]*qrLoginSession, 0, len(a.qrSessions))
	for _, login := range a.qrSessions {
		qrSnapshot = append(qrSnapshot, login)
	}
	quickSnapshot := make([]quickLoginSession, 0, len(a.quickSessions))
	for _, qs := range a.quickSessions {
		quickSnapshot = append(quickSnapshot, qs)
	}
	a.mu.Unlock()

	for _, login := range qrSnapshot {
		if login == nil || login.Session == nil || login.Session.Age() > a.cfg.QRSessionTTL {
			continue
		}
		login.mu.Lock()
		retired := login.cancelled || login.callbackRejected
		login.mu.Unlock()
		if retired {
			continue
		}
		if key, ok := qr.DeviceSubscriptionKey(login.Session.Product, login.Session.ClientGUID); ok {
			keepKeys[key] = struct{}{}
		}
	}
	for _, qs := range quickSnapshot {
		if time.Since(qs.CreatedAt) > a.cfg.QRSessionTTL {
			continue
		}
		if key, ok := qr.DeviceSubscriptionKey(qs.Product, qs.DeviceGUID); ok {
			keepKeys[key] = struct{}{}
		}
	}

	qr.ReconcileDeviceSubscriptions(desired, keepKeys)
}

// deleteFailedScannedAccount removes a newly created account on rollback and releases its device subscription.
func (a *App) deleteFailedScannedAccount(ctx context.Context, acc *store.WechatAccount) {
	if acc == nil {
		return
	}
	product := acc.ScanProduct()
	guid, _ := acc.Credentials["device_guid"].(string)
	_ = a.db.DeleteAccount(ctx, acc.ID)
	if strings.TrimSpace(guid) != "" {
		a.releaseUnusedDeviceSubscription(ctx, product, guid)
	}
}

func (a *App) serveAvatar(w http.ResponseWriter, r *http.Request, acc *store.WechatAccount) {
	if acc.Avatar != nil && *acc.Avatar != "" {
		if _, err := os.Stat(*acc.Avatar); err == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeFile(w, r, *acc.Avatar)
			return
		}
		if strings.HasPrefix(*acc.Avatar, "http://") || strings.HasPrefix(*acc.Avatar, "https://") {
			http.Redirect(w, r, *acc.Avatar, http.StatusFound)
			return
		}
	}
	writeError(w, http.StatusNotFound, "no avatar")
}

func (a *App) storeFromScan(ctx context.Context, loginBuffer string, creds protocol.LoginBufferCredentials, userInfo map[string]any, scanOnly ...bool) (*store.WechatAccount, error) {
	openid := creds.OpenID
	var oldProduct, oldGUID string
	if prev, err := a.db.GetAccountByOpenID(ctx, openid); err == nil && prev != nil {
		oldProduct = prev.ScanProduct()
		oldGUID, _ = prev.Credentials["device_guid"].(string)
		oldGUID = strings.TrimSpace(oldGUID)
	}
	nick := pickNickname(userInfo, creds.Nickname)
	avatar := a.resolveAvatar(ctx, openid, userInfo)
	status := "alive"
	acc, err := a.db.UpsertAccount(ctx, openid, loginBuffer, stringPtrMaybe(nick), stringPtrMaybe(nick), stringPtrMaybe(avatar), userInfo, creds.ToMapForScan(), &status, scanOnly...)
	if err == nil {
		a.clearAccountDeviceRejections(acc.ID)
		if oldGUID != "" && (oldProduct != acc.ScanProduct() || !strings.EqualFold(oldGUID, strings.TrimSpace(creds.DeviceGUID))) {
			a.releaseUnusedDeviceSubscription(ctx, oldProduct, oldGUID)
		}
		if len(scanOnly) > 0 && scanOnly[0] {
			a.invalidateProxyLease(acc.ID)
		}
		// A new authorization inherits neither cooldown nor renewal backoff.
		a.clearKeepAliveRetry(acc.ID)
		a.circuit.forget(acc.ID)
		a.notifier.forget(acc.ID)
		a.clearRenewalFailure(acc.ID)
		a.clearFleetMemberPenalty(acc.ID)
		a.events.Emit("account.scanned", eventlog.ForAccount(acc))
	}
	return acc, err
}

func (a *App) resyncProfile(ctx context.Context, acc *store.WechatAccount) (*store.WechatAccount, error) {
	nick := pickNickname(acc.UserInfo, deref(acc.Nickname))
	avatar := a.resolveAvatar(ctx, acc.OpenID, acc.UserInfo)
	if avatar == "" {
		avatar = deref(acc.Avatar)
	}
	if err := a.db.SetAccountProfile(ctx, acc.ID, stringPtrMaybe(nick), stringPtrMaybe(avatar), acc.UserInfo); err != nil {
		return nil, err
	}
	return a.db.GetAccount(ctx, acc.ID)
}

type accountExpiredError struct {
	accountID int64
	openid    string
	cause     error
}

func (e accountExpiredError) Error() string { return "account expired: " + e.openid }

func (e accountExpiredError) Unwrap() error { return e.cause }

func (a *App) invokeWXApp(ctx context.Context, acc *store.WechatAccount, appID string, payload map[string]any, call wxappCall) (resultOut map[string]any, errOut error) {
	started := time.Now()
	op := wxOperation(ctx)
	defer func() {
		fields := eventlog.ForAccount(acc).WithTarget(appID, op, wxAPIName(op, payload))
		fields.DurationMS = time.Since(started).Milliseconds()
		fields.Rejections = eventRejections(errOut)
		fields.ResponseStage = responseFailureStage(errOut)
		event := "protocol.succeeded"
		var open *circuitOpenError
		var denied *appIDDeniedError
		switch {
		case errors.As(errOut, &open):
			if open.Scope == "pacing" {
				// A burst can refuse hundreds of requests a minute; paceWXApp
				// reports it as one summary event instead of filling the log.
				return
			}
			// A locally short-circuited request never reached the upstream.
			event = "protocol.circuit_deferred"
		case errors.As(errOut, &denied):
			event = "protocol.appid_denied"
		case errOut != nil:
			event = "protocol.failed"
		}
		a.events.Emit(event, fields)
	}()
	// A website-application AppID never gets a code and costs the account its
	// authorization, so it is refused before anything else looks at the request.
	// Explicit administrator/builtin denials apply to both routes. A learned
	// wx.login failure only applies to mini-program login, not H5 OAuth.
	if op == eventlog.OpGetCode || op == eventlog.OpH5Code {
		if denied := a.appIDs.check(appID); denied != nil {
			return nil, denied
		}
	}
	// Bound queueing, protocol login and any credential recovery together.
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout+35*time.Second)
	defer cancel()
	if accountStatus(acc) == "expired" {
		return nil, accountExpiredError{accountID: acc.ID, openid: acc.OpenID}
	}
	if accountNeedsRescan(acc) {
		return nil, accountExpiredError{accountID: acc.ID, openid: acc.OpenID}
	}
	if op == eventlog.OpGetCode && !a.appIDs.isAllowed(appID) {
		finish, denied := a.dynamicAppIDs.begin(appID)
		if denied != nil {
			return nil, denied
		}
		// Local gating, transport errors and typed business/credential errors
		// do not extend an AppID hold. Only another empty-code outcome does.
		defer func() { finish(errors.Is(errOut, protocol.ErrLoginCodeUnavailable)) }()
	}
	circuitEnabled, err := a.accountCircuitEnabled(ctx, acc.ID)
	if err != nil {
		return nil, fmt.Errorf("read circuit policy: %w", err)
	}
	if circuitEnabled {
		if breakerErr := a.circuit.check(acc.ID, appID, op); breakerErr != nil {
			return nil, breakerErr
		}
	}
	// Held-off requests above never take a slot. Everything that reaches the
	// upstream is spaced per account, so a burst of scripts cannot turn into a
	// burst of logins on one authorization.
	if paceErr := a.paceWXApp(ctx, acc); paceErr != nil {
		return nil, paceErr
	}
	proxyValue, fallbackDirect, err := a.resolveWXAppProxy(ctx, acc.ID)
	if err != nil {
		if protocol.IsTimeoutError(err) && timeoutFailureStage(err) == "" {
			err = &protocol.TimeoutStageError{Stage: "proxy_resolve", Err: err}
		}
		return nil, fmt.Errorf("resolve account proxy: %w", err)
	}
	// Use only the last upstream attempt for health. The error returned to the
	// caller can also contain an earlier ticket rejection or a local failure.
	var lastErr error
	var currentAttempt bool
	attempt := func(used *store.WechatAccount) (map[string]any, error) {
		currentAttempt = false
		result, err := call(ctx, used, appID, payload, proxyValue, fallbackDirect)
		if protocol.IsTimeoutError(err) && timeoutFailureStage(err) == "" {
			err = &protocol.TimeoutStageError{Stage: "request_budget", Err: err}
		}
		if errors.Is(err, store.ErrAccountAuthorizationChanged) || errors.Is(err, store.ErrSessionChanged) {
			return nil, store.ErrAccountAuthorizationChanged
		}
		// No snapshot read is necessary on an ordinary success with no history.
		if err == nil && !(circuitEnabled && a.circuit.tracksResult(used.ID, appID, op)) &&
			!(op == eventlog.OpGetCode && a.dynamicAppIDs.hasHistory(appID)) {
			return result, nil
		}
		current, snapshotErr := a.db.GetAccount(ctx, used.ID)
		if snapshotErr == nil && !current.SameAuthorization(used) {
			return nil, store.ErrAccountAuthorizationChanged
		}
		lastErr, currentAttempt = err, snapshotErr == nil
		return result, err
	}
	defer func() {
		if !currentAttempt || errors.Is(errOut, store.ErrAccountAuthorizationChanged) {
			return
		}
		if op == eventlog.OpGetCode {
			if lastErr == nil {
				a.dynamicAppIDs.recordSuccess(appID)
			} else {
				a.learnDeniedAppID(acc, appID, lastErr)
			}
		}
		if circuitEnabled {
			a.recordCircuitOutcome(ctx, acc, appID, op, lastErr)
		}
	}()
	result, callErr := attempt(acc)
	if callErr == nil || errors.Is(callErr, store.ErrAccountAuthorizationChanged) {
		return result, callErr
	}
	if op == eventlog.OpH5Code && protocol.IsNativeOnlyAccount(acc) {
		// An H5 failure is not an account health check. Leave the native
		// authorization to keepalive instead of expiring it or asking for a ticket.
		return nil, callErr
	}
	if acc.SessionOnly() {
		var aaRejected *protocol.AutoAuthRejectedError
		nativeExpired := errors.Is(callErr, protocol.ErrCachedSessionUnavailable) ||
			(errors.As(callErr, &aaRejected) && aaRejected.Stage == "business" && aaRejected.Code == -13 && !a.pool.HasReusableSession(ctx, acc.ID, proxyValue))
		if nativeExpired {
			applied, err := a.db.ApplyCredentialRefresh(ctx, acc, "", nil, "expired")
			if err != nil {
				return nil, err
			}
			if !applied {
				return nil, store.ErrAccountAuthorizationChanged
			}
			a.notifyOffline(acc, "expired", callErr)
			return nil, accountExpiredError{accountID: acc.ID, openid: acc.OpenID, cause: callErr}
		}
		// A request using the retained PSK cannot trigger OAuth or ManualAuth.
		return nil, callErr
	}
	if protocol.IsNativeOnlyAccount(acc) {
		var aaRejected *protocol.AutoAuthRejectedError
		nativeExhausted := errors.Is(callErr, protocol.ErrCachedSessionUnavailable) ||
			(errors.As(callErr, &aaRejected) && aaRejected.Stage == "business" && aaRejected.Code == -13 && !a.pool.HasReusableSession(ctx, acc.ID, proxyValue))
		if nativeExhausted {
			applied, err := a.db.ApplyCredentialRefresh(ctx, acc, "", nil, "expired")
			if err != nil {
				return nil, err
			}
			if !applied {
				return nil, store.ErrAccountAuthorizationChanged
			}
			a.notifyOffline(acc, "expired", callErr)
			return nil, accountExpiredError{accountID: acc.ID, openid: acc.OpenID, cause: callErr}
		}
		if protocol.ProviderOf(acc) == "ldplayer" {
			var ticket *protocol.ManualAuthRejectedError
			if errors.As(callErr, &ticket) && ticket.Code == -10 {
				// There is no verified ticket reissue endpoint for LDPlayer. Do not
				// replay a definitively rejected scan ticket on every script call.
				status := "expired"
				if a.pool.HasReusableSession(ctx, acc.ID, proxyValue) {
					status = store.StatusSessionOnly
				}
				applied, err := a.db.ApplyCredentialRefresh(ctx, acc, "", nil, status)
				if err != nil {
					return nil, errors.Join(callErr, err)
				}
				if !applied {
					return nil, store.ErrAccountAuthorizationChanged
				}
				a.notifyOffline(acc, status, callErr)
				return nil, accountExpiredError{accountID: acc.ID, openid: acc.OpenID, cause: callErr}
			}
		}
	}
	if op == eventlog.OpH5Code {
		// Before any H5 authorization request has been sent, a stale saved
		// login_buffer returning ManualAuth -10 can safely fetch one fresh
		// login_buffer without rotating OAuth credentials (#178). Once an H5
		// attempt has started (H5AuthorizationAttemptError), never replay.
		var h5Attempt *protocol.H5AuthorizationAttemptError
		var manualRejected *protocol.ManualAuthRejectedError
		if ctx.Err() == nil && !errors.As(callErr, &h5Attempt) && errors.As(callErr, &manualRejected) && manualRejected.Code == -10 {
			if !a.pool.AllowLogin(acc.ID, protocol.ProviderOf(acc)) {
				return nil, errors.Join(callErr, errLoginBudget)
			}
			buffer, bufferErr := a.fetchAccountLoginBuffer(ctx, acc)
			if bufferErr != nil {
				return nil, errors.Join(callErr, fmt.Errorf("fetch fresh login buffer: %w", bufferErr))
			}
			fresh := *acc
			fresh.LoginBuffer = buffer
			result, retryErr := attempt(&fresh)
			if retryErr != nil {
				return nil, errors.Join(callErr, fmt.Errorf("retry with fresh login buffer: %w", retryErr))
			}
			return result, nil
		}
		// An H5 authorization confirmation can issue a one-time code, so a
		// failed request is never replayed after a forced refresh and never
		// touches the account's credentials: whatever happened upstream is
		// reported to the script and the keepalive loop stays in charge of the
		// account's health.
		return nil, callErr
	}
	var codeRecovery *protocol.CodeSessionRecoveryError
	var credentialRecovery *protocol.CodeCredentialRecoveryError
	ticketAccessRejected := errors.As(callErr, &codeRecovery) && errors.As(callErr, &credentialRecovery)
	if errors.Is(callErr, protocol.ErrLoginCodeUnavailable) || errors.Is(callErr, protocol.ErrLoginCodeMalformed) || protocol.IsBusinessResponseRejection(callErr) || protocol.IsApplicationRequestRejection(callErr) || codeRecovery != nil && !ticketAccessRejected {
		// An empty code or a bare authenticated application -14 does not
		// establish account expiry. Other apps may use this same session.
		return nil, callErr
	}
	var rejected *protocol.ManualAuthRejectedError
	bufferRejected := errors.As(callErr, &rejected) && rejected.Code == -10
	var networkErr net.Error
	if ctx.Err() != nil || (!bufferRejected && (errors.Is(callErr, context.Canceled) || protocol.IsTimeoutError(callErr) || errors.As(callErr, &networkErr) || errors.Is(callErr, io.EOF) || errors.Is(callErr, io.ErrUnexpectedEOF))) {
		// A failed transport does not establish that saved credentials expired.
		// Preserve the session and original diagnostic; do not repeat a slow call.
		return nil, callErr
	}
	if bufferRejected && !ticketAccessRejected {
		// ManualAuth rejected the saved buffer before sending the operation.
		// The access token may still be usable: fetch a fresh buffer without
		// rotating tokens or changing scan/expiry timestamps. Pool persists the
		// replacement protocol session, so no account credential write is needed.
		if !a.pool.AllowLogin(acc.ID, protocol.ProviderOf(acc)) {
			return nil, errors.Join(callErr, errLoginBudget)
		}
		buffer, bufferErr := a.fetchAccountLoginBuffer(ctx, acc)
		if bufferErr == nil {
			fresh := *acc
			fresh.LoginBuffer = buffer
			result, retryErr := attempt(&fresh)
			if retryErr != nil {
				return nil, errors.Join(callErr, fmt.Errorf("retry with fresh login buffer: %w", retryErr))
			}
			return result, nil
		}
		callErr = errors.Join(callErr, fmt.Errorf("fetch fresh login buffer: %w", bufferErr))
		var pcRejected *pcmgr.BufferRejectedError
		if errors.As(bufferErr, &pcRejected) && pcRejected.Code == 1 {
			// Native DLL and Go both return this generic ticket refusal even
			// when renewing the account key succeeds. Do not rotate a key on
			// every API test or misclassify it as a revoked account credential.
			return nil, callErr
		}
		if ctx.Err() != nil || errors.Is(bufferErr, context.Canceled) || protocol.IsTimeoutError(bufferErr) || errors.As(bufferErr, &networkErr) || errors.Is(bufferErr, io.EOF) || errors.Is(bufferErr, io.ErrUnexpectedEOF) {
			return nil, callErr
		}
	}
	// A forced refresh is another OAuth-layer call. Past the account's login
	// budget the request fails with the error it has, and the cached session is
	// left alone rather than invalidated for a repair that will not happen.
	if !a.pool.AllowLogin(acc.ID, protocol.ProviderOf(acc)) {
		return nil, errors.Join(callErr, errLoginBudget)
	}
	if !ticketAccessRejected {
		_ = a.db.InvalidateSessionForAccount(ctx, acc, proxyValue)
	}
	// Credential recovery always uses the account's refresh route, even when
	// this protocol call explicitly selected direct egress.
	status, _, refreshErr := a.refreshAccount(withRefreshSource(ctx, eventlog.SourceOnDemand), acc, true)
	status = a.finishLivenessRefresh(ctx, acc, status)
	if status != "alive" {
		if status == "expired" {
			return nil, accountExpiredError{accountID: acc.ID, openid: acc.OpenID, cause: errors.Join(callErr, refreshErr)}
		}
		return nil, errors.Join(callErr, fmt.Errorf("refresh account credentials: %w", refreshErr))
	}
	if refreshErr != nil {
		return nil, errors.Join(callErr, fmt.Errorf("refresh account credentials: %w", refreshErr))
	}
	fresh, err := a.db.GetAccount(ctx, acc.ID)
	if err != nil {
		return nil, fmt.Errorf("read refreshed account: %w", err)
	}
	if fresh == nil || fresh.OpenID != acc.OpenID {
		return nil, store.ErrAccountAuthorizationChanged
	}
	acc = fresh
	return attempt(acc)
}

// A combined refusal is not a bare -14 for retry/expiry decisions. Count the
// observed PCMgr sequence only for the mini-program circuit (#222).
func pcMgrCompositeRefusal(err error) bool {
	var recovery *protocol.CodeSessionRecoveryError
	if !errors.As(err, &recovery) {
		return false
	}
	var application, manual, ticket bool
	for _, d := range credentialDiagnostics(recovery.Cause) {
		switch {
		case d.Stage == "shortlink_application" && d.UpstreamCode == -14:
			application = true
		case d.Stage == "manual_auth" && d.UpstreamCode == -10:
			manual = true
		case d.Stage == "pcmgr_login_buffer" && d.UpstreamCode == 6:
			ticket = true
		}
	}
	return application && manual && ticket
}

func (a *App) recordCircuitOutcome(ctx context.Context, acc *store.WechatAccount, appID, op string, callErr error) {
	if enabled, err := a.accountCircuitEnabled(ctx, acc.ID); err != nil || !enabled {
		return
	}
	outcome := circuitOther
	var loginRejected *protocol.LoginCodeRejectedError
	switch {
	case callErr == nil:
		outcome = circuitOK
	case protocol.IsApplicationRequestRejection(callErr),
		countsTowardSession(op) && acc.ScanProduct() == "pcmgr" && pcMgrCompositeRefusal(callErr):
		outcome = circuitAppReject
	case errors.Is(callErr, protocol.ErrLoginCodeUnavailable):
		outcome = circuitEmptyCode
	case countsTowardSession(op) && errors.As(callErr, &loginRejected) && loginRejected.Stage == "jslogin_business" && (loginRejected.Code == -12030 || loginRejected.Code == -13000):
		outcome = circuitRiskReject
	}
	// Keep recovery and the corresponding notification claim in breaker order.
	// Delivery itself is asynchronous and never holds this lock.
	a.circuitOutcomeMu.Lock()
	scope := a.circuit.record(acc.ID, appID, op, outcome)
	if outcome == circuitOK && countsTowardSession(op) {
		a.notifier.forgetKinds(acc.ID, noticeProtocol)
	} else if scope == "session" && !acc.SessionOnly() {
		a.notifyOffline(acc, protocolWarning, callErr)
	}
	a.circuitOutcomeMu.Unlock()
	if scope != "" {
		fields := eventlog.ForAccount(acc).WithTarget(appID, op, "")
		fields.Rejections = []eventlog.Rejection{{Stage: "circuit_" + scope}}
		a.events.Emit("protocol.circuit_open", fields)
		log.Printf("protocol: account id=%d %s circuit opened to stop repeating a rejected request", acc.ID, scope)
	}
}

func (a *App) fetchAccountLoginBuffer(ctx context.Context, acc *store.WechatAccount) (string, error) {
	// Credential requests follow the account's configured egress, even when
	// protocol calls explicitly use direct networking.
	proxyValue, fallbackDirect, err := a.resolveAccountProxy(ctx, acc.ID)
	if err != nil {
		return "", err
	}
	creds := protocol.CredentialsFromMap(acc.Credentials)
	return a.fetchLoginBufferWithProxy(ctx, creds, proxyValue, fallbackDirect)
}

func (a *App) fetchLoginBufferWithProxy(ctx context.Context, creds protocol.LoginBufferCredentials, proxyValue string, fallbackDirect bool) (string, error) {
	if proxyValue == "" {
		return a.fetchLoginBuffer(ctx, creds)
	}
	client, err := qr.NewClientWithProxy(a.cfg.RequestTimeout, proxyValue, fallbackDirect)
	if err != nil {
		return "", err
	}
	return client.LoginBuffers().FetchLoginBuffer(ctx, creds)
}

// accountNeedsRescan covers accounts whose refresh attempt was inconclusive
// but whose cached credential has already expired. They must not be sent into
// every script invocation until the user scans again.
func accountNeedsRescan(acc *store.WechatAccount) bool {
	if acc == nil || accountStatus(acc) != "unknown" || acc.Credentials == nil {
		return false
	}
	expiresAt := protocol.CredentialsFromMap(acc.Credentials).ExpiresAt
	if protocol.CredentialsFromMap(acc.Credentials).Provider == "pcmgr" {
		return false
	}
	return expiresAt > 0 && expiresAt <= time.Now().Unix()
}

func (a *App) invokeGetCode(ctx context.Context, acc *store.WechatAccount, appID string, _ map[string]any, proxyValue string, fallbackDirect bool) (map[string]any, error) {
	result, err := a.pool.GetCode(ctx, acc.LoginBuffer, appID, acc.ID, proxyValue, fallbackDirect, acc)
	if err == nil || !protocol.IsApplicationRequestRejection(err) {
		return result, err
	}
	return a.pool.RecoverCodeSession(ctx, acc, appID, proxyValue, fallbackDirect, err, func(ctx context.Context) (string, error) {
		return a.fetchAccountLoginBuffer(ctx, acc)
	})
}

func (a *App) h5PreferNonAppstoreEnabled() bool {
	return a.h5PreferNonAppstore.Load()
}

func (a *App) invokeH5Code(ctx context.Context, acc *store.WechatAccount, appID string, payload map[string]any, proxyValue string, fallbackDirect bool) (map[string]any, error) {
	request := h5CodeParams(payload)
	request.AppID = appID
	if request.RedirectURI == "" {
		return nil, fmt.Errorf("h5 code requires redirect_uri (and optional scope, state) inside payload")
	}
	return a.pool.GetH5Code(ctx, acc.LoginBuffer, request, acc.ID, proxyValue, fallbackDirect, acc)
}

// h5CodeParams reads the official-account OAuth parameters scripts send in the
// payload. Empty scope defaults to snsapi_base and an empty state is generated
// inside the protocol layer.
func h5CodeParams(payload map[string]any) oauth.Request {
	field := func(keys ...string) string {
		for _, key := range keys {
			if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
		return ""
	}
	return oauth.Request{
		RedirectURI: field("redirect_uri", "redirect"), Scope: field("scope"),
		State: field("state"), ComponentAppID: field("component_appid"),
	}
}

func (a *App) invokeGetPhoneNumber(ctx context.Context, acc *store.WechatAccount, appID string, _ map[string]any, proxyValue string, fallbackDirect bool) (map[string]any, error) {
	result, err := a.pool.GetPhoneNumber(ctx, acc.LoginBuffer, appID, acc.ID, proxyValue, fallbackDirect, acc)
	if err == nil || !protocol.IsApplicationRequestRejection(err) {
		return result, err
	}
	return a.pool.RecoverPhoneSession(ctx, acc, appID, proxyValue, fallbackDirect, err, func(ctx context.Context) (string, error) {
		return a.fetchAccountLoginBuffer(ctx, acc)
	})
}

func (a *App) invokeOperateWXData(ctx context.Context, acc *store.WechatAccount, appID string, payload map[string]any, proxyValue string, fallbackDirect bool) (map[string]any, error) {
	return a.pool.OperateWXData(ctx, acc.LoginBuffer, appID, payload, acc.ID, proxyValue, fallbackDirect, acc)
}

func (a *App) invokeGetWeRunData(ctx context.Context, acc *store.WechatAccount, appID string, _ map[string]any, proxyValue string, fallbackDirect bool) (map[string]any, error) {
	return a.pool.GetWeRunData(ctx, acc.LoginBuffer, appID, acc.ID, proxyValue, fallbackDirect, acc)
}

func refreshOut(acc *store.WechatAccount, status string, refreshErr error) map[string]any {
	out := map[string]any{
		"id": acc.ID, "openid": acc.OpenID, "uin": acc.UIN, "nickname": acc.Nickname,
		"status": status, "rescan_required": status == "expired" || status == store.StatusSessionOnly,
	}
	if refreshErr != nil {
		out["refresh_error"] = refreshErr.Error()
		if diagnostics := credentialDiagnostics(refreshErr); len(diagnostics) > 0 {
			out["upstream_errors"] = diagnostics
		}
	}
	return out
}

func pickNickname(userInfo map[string]any, fallback string) string {
	if s := stringFromAny(userInfo["nick_name"]); s != "" {
		return s
	}
	return fallback
}

func pickAvatarURL(userInfo map[string]any) string {
	for _, k := range []string{"head_img_url", "head_url", "headimgurl", "avatar"} {
		if s := stringFromAny(userInfo[k]); s != "" {
			return s
		}
	}
	return ""
}

func (a *App) resolveAvatar(ctx context.Context, openid string, userInfo map[string]any) string {
	u := pickAvatarURL(userInfo)
	if u == "" {
		return ""
	}
	dest := a.resources.avatarPath(openid)
	if downloadAvatar(ctx, u, dest, a.cfg.AvatarTimeout) {
		return dest
	}
	return u
}

func downloadAvatar(ctx context.Context, url, dest string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil || resp.StatusCode != 200 || !looksLikeImage(data) {
		return false
	}
	_ = os.MkdirAll(filepath.Dir(dest), 0o755)
	return os.WriteFile(dest, data, 0o644) == nil
}

func looksLikeImage(data []byte) bool {
	if len(data) < 64 {
		return false
	}
	magics := [][]byte{{0xff, 0xd8, 0xff}, {0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("GIF87a"), []byte("GIF89a")}
	for _, m := range magics {
		if strings.HasPrefix(string(data), string(m)) {
			return true
		}
	}
	return false
}

func (a *App) getQRSession(id string) *qrLoginSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.qrSessions[id]
}

func (a *App) dropQRSession(id string) {
	a.mu.Lock()
	login := a.qrSessions[id]
	var unusedProduct, unusedGUID string
	if login != nil {
		login.mu.Lock()
		login.cancelled = true
		if login.Session != nil && login.Session.Credentials == nil && login.Session.ClientGUID != "" {
			unusedProduct = login.Session.Product
			unusedGUID = login.Session.ClientGUID
		}
		login.mu.Unlock()
	}
	delete(a.qrSessions, id)
	a.mu.Unlock()
	_ = os.Remove(a.resources.qrPath(id))
	if unusedGUID != "" {
		a.releaseUnusedDeviceSubscription(context.Background(), unusedProduct, unusedGUID)
	}
}

// retireCallbackFailedQRSession keeps the session cached so repeated poll/confirm
// requests continue returning the sanitized HTTP 422 refusal until TTL expiry,
// while releasing its unused device subscription immediately.
func (a *App) retireCallbackFailedQRSession(login *qrLoginSession) {
	if login == nil {
		return
	}
	var unusedProduct, unusedGUID string
	login.mu.Lock()
	login.callbackRejected = true
	if login.Session != nil && login.Session.Credentials == nil && login.Session.ClientGUID != "" {
		unusedProduct = login.Session.Product
		unusedGUID = login.Session.ClientGUID
	}
	login.mu.Unlock()
	if unusedGUID != "" {
		a.releaseUnusedDeviceSubscription(context.Background(), unusedProduct, unusedGUID)
	}
}

func (a *App) pruneQR() {
	a.mu.Lock()
	var drop []string
	type unusedSub struct{ product, guid string }
	var release []unusedSub
	for sid, sess := range a.qrSessions {
		if sess.Session.Age() > a.cfg.QRSessionTTL {
			sess.mu.Lock()
			sess.cancelled = true
			if sess.Session != nil && sess.Session.Credentials == nil && sess.Session.ClientGUID != "" {
				release = append(release, unusedSub{product: sess.Session.Product, guid: sess.Session.ClientGUID})
			}
			sess.mu.Unlock()
			drop = append(drop, sid)
		}
	}
	for _, sid := range drop {
		delete(a.qrSessions, sid)
	}
	a.mu.Unlock()
	for _, sid := range drop {
		_ = os.Remove(a.resources.qrPath(sid))
	}
	for _, item := range release {
		a.releaseUnusedDeviceSubscription(context.Background(), item.product, item.guid)
	}
}

func (a *App) cleanupQR(keep map[string]bool) {
	files, _ := filepath.Glob(filepath.Join(a.resources.QR, "*.jpg"))
	for _, f := range files {
		sid := strings.TrimSuffix(filepath.Base(f), ".jpg")
		if !keep[sid] {
			_ = os.Remove(f)
		}
	}
}

func terminalQR(status string) bool {
	return status == "expired" || status == "cancelled" || status == "unknown"
}

type apiEnvelope struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data any    `json:"data"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeRawJSON(w, status, apiEnvelope{
		Code: 0,
		Msg:  "success",
		Data: v,
	})
}

func writeRawJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeRawJSON(w, status, apiEnvelope{
		Code: status,
		Msg:  detail,
		Data: nil,
	})
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
	})
}

func serveFileOrText(w http.ResponseWriter, r *http.Request, path, fallback string) {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := os.Stat(path); err == nil {
		http.ServeFile(w, r, path)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(fallback))
}

func stringFromAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func stringPtrMaybe(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func sortedKeys[M ~map[string]V, V any](m M) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
