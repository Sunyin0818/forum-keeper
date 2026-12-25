// Package app wires the source, state store and notifier together and owns the
// polling loop.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/checkin"
	"github.com/Sunyin0818/forum-keeper/internal/config"
	"github.com/Sunyin0818/forum-keeper/internal/feishu"
	"github.com/Sunyin0818/forum-keeper/internal/libra"
	"github.com/Sunyin0818/forum-keeper/internal/ptsite"
	"github.com/Sunyin0818/forum-keeper/internal/store"
	"github.com/Sunyin0818/forum-keeper/internal/v2ex"
)

const (
	// notificationsPageSize is the page size V2EX uses for /notifications.
	notificationsPageSize = 20
	alertThreshold        = 5
	alertMinInterval      = 30 * time.Minute
	// alertBlockedInterval spaces out Cloudflare-challenge alerts: the block
	// can last hours but may clear, so it is retried quietly instead of
	// hammering the group every 30 minutes.
	alertBlockedInterval = 6 * time.Hour
	// checkinRunTimeout bounds one scheduled run including card retries.
	checkinRunTimeout = 10 * time.Minute
	// v2exRefreshInterval keeps the sliding V2EX session alive: A2O slides to
	// 30 days and V2EX_TAB to 14 on every authenticated visit, so a daily
	// visit renews both with plenty of margin.
	v2exRefreshInterval = 24 * time.Hour
)

// checkinCardAttempts and checkinCardRetryBase bound the retry of the check-in
// card only. Variables so tests can shrink the delays.
var (
	checkinCardAttempts  = 3
	checkinCardRetryBase = time.Minute
)

// Fetcher is the read/write surface of the V2EX API used by the app.
type Fetcher interface {
	Notifications(ctx context.Context, page int) ([]v2ex.Notification, error)
	Topic(ctx context.Context, id int) (*v2ex.Topic, error)
	DeleteNotification(ctx context.Context, id int) error
	Member(ctx context.Context) (*v2ex.Member, error)
}

// pendingCardState stores a check-in card that could not be delivered. It is
// implemented by the bbolt store; tests can omit it.
type pendingCardState interface {
	SavePendingCheckinCard(group string, entries []byte, markDone bool) error
	PendingCheckinCard(group string) ([]byte, bool, bool, error)
	ClearPendingCheckinCard(group string) error
}

// State records which notification IDs have already been handled.
type State interface {
	FilterNew(ids []int) ([]int, error)
	Mark(ids []int) error
	Count() (int, error)
	LastStartup() (time.Time, error)
	SetStartup(at time.Time) error
	LastCheckin() (time.Time, error)
	SetCheckin(at time.Time) error
}

// Notifier delivers messages to the outside world.
type Notifier interface {
	Notify(ctx context.Context, items []v2ex.Notification) error
	Alert(ctx context.Context, text string) error
	Startup(ctx context.Context, lines []string) error
	Checkin(ctx context.Context, entries []feishu.CheckinEntry) error
	CheckinGroup(ctx context.Context, group string, entries []feishu.CheckinEntry) error
	SiteMessages(ctx context.Context, messages []feishu.SiteMessage) error
	LibraNotify(ctx context.Context, items []libra.Notification, webBase string) error
	LibraFollowNotify(ctx context.Context, items []libra.FollowItem, webBase string) error
}

// rateLimiter is implemented by the real client; used only for logging.
type rateLimiter interface {
	RateLimit() v2ex.RateLimit
}

// App is the notification service.
type App struct {
	cfg    *config.Config
	log    *slog.Logger
	src    Fetcher
	state  State
	bot    Notifier
	dryRun bool
	closer func() error

	failures  int
	lastAlert time.Time
	// pollStopped is set when V2EX rejects the API token. Polling is not
	// retried after that: only editing v2ex.token and restarting can fix it,
	// and retrying forever only produces log noise and alert cards.
	pollStopped bool

	// retryAt moves the next scheduled run to a pending site's window (V2EX
	// opens its mission day at 08:00 UTC+8). It is only touched by the check-in
	// path: written while starting up and inside the check-in loop goroutine.
	retryAt time.Time

	version string
	member  *v2ex.Member
	sites   []checkin.Site

	ptRunner       *ptsite.Runner
	ptPollInterval time.Duration

	// libra is nil until an OAuth client is configured. libraStopped is set
	// when the token or scope is terminal: only a new authorization fixes it.
	// The notification stream and the follow-feed loop run concurrently, so
	// the shared stop flag and their failure counters are atomic.
	libra               *libra.Client
	libraStopped        atomic.Bool
	libraFailures       atomic.Int32
	libraFollowFailures atomic.Int32
	// libraPollMu serialises list fetches: the SSE callback and the fallback
	// poller must never diff the same page of notifications at the same time,
	// or both would see the same ids as new and push twice.
	libraPollMu sync.Mutex

	// now is the wall clock used for day keys. It is time.Now in production;
	// tests pin it so a run that straddles midnight (or a host in another
	// timezone) keys the same day everywhere.
	now func() time.Time
}

// New builds an App from configuration, opening the state database and HTTP
// clients.
func New(cfg *config.Config, logger *slog.Logger, dryRun bool) (*App, error) {
	src, err := v2ex.NewClient(cfg.V2EX.Token, cfg.V2EX.APIBaseURL, cfg.Server.HTTPTimeout)
	if err != nil {
		return nil, err
	}
	st, err := openState(cfg.Server.StatePath, dryRun)
	if err != nil {
		return nil, err
	}
	if pruner, ok := st.(interface{ PrunePTSeen(time.Time) error }); ok {
		if err := pruner.PrunePTSeen(time.Now().Add(-90 * 24 * time.Hour)); err != nil {
			logger.Warn("prune PT message state", "err", err)
		}
	}
	if pruner, ok := st.(interface{ PruneLibraSeen(time.Time) error }); ok {
		if err := pruner.PruneLibraSeen(time.Now().Add(-90 * 24 * time.Hour)); err != nil {
			logger.Warn("prune 2libra notification state", "err", err)
		}
	}
	if pruner, ok := st.(interface{ PruneLibraFollowsSeen(time.Time) error }); ok {
		if err := pruner.PruneLibraFollowsSeen(time.Now().Add(-90 * 24 * time.Hour)); err != nil {
			logger.Warn("prune 2libra follow state", "err", err)
		}
	}
	ptSites, err := loadPTSites(cfg, logger, dryRun)
	if err != nil {
		if closer, ok := st.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		return nil, err
	}
	bot := feishu.NewBot(feishu.NewClient(cfg.Feishu.Webhook, cfg.Feishu.Secret, cfg.Server.HTTPTimeout), src)
	a := NewWithDeps(cfg, logger, dryRun, src, st, bot)
	if len(ptSites) > 0 {
		a.SetPTSites(ptSites)
	}
	if cfg.Libra.ClientID != "" {
		lc, err := libra.New(libra.Config{
			BaseURL:      cfg.Libra.BaseURL,
			ClientID:     cfg.Libra.ClientID,
			ClientSecret: cfg.Libra.ClientSecret,
			RedirectURI:  cfg.Libra.RedirectURI,
			TokenFile:    cfg.LibraTokenFile(),
			Scopes:       cfg.Libra.Scopes,
			Timeout:      cfg.Server.HTTPTimeout,
		})
		if err != nil {
			// A missing or corrupt token is fixable with --libra-auth; it must
			// not stop the check-in or V2EX reminders.
			logger.Warn("2libra reminders disabled", "err", err)
		} else {
			a.SetLibraClient(lc)
		}
	}
	return a, nil
}

// SetLibraClient attaches the OAuth client (used by New and tests) and, once a
// token is on disk, routes the 2libra check-in through the open API.
func (a *App) SetLibraClient(c *libra.Client) {
	a.libra = c
	a.useLibraCheckinSite()
}

// useLibraCheckinSite attaches the OAuth signer once a token is on disk. With
// no token there is no 2libra check-in at all: the cookie path is gone.
func (a *App) useLibraCheckinSite() {
	if a.libra == nil || !a.libra.Authorized() {
		return
	}
	for _, site := range a.sites {
		if _, already := site.(*libraCheckinSite); already {
			return
		}
	}
	a.sites = append(a.sites, &libraCheckinSite{client: a.libra, log: a.log})
}

// LibraConfigured reports whether OAuth credentials are present, regardless of
// whether a token has been obtained yet.
func (a *App) LibraConfigured() bool { return a.cfg.Libra.ClientID != "" }

// LibraRemindersEnabled reports whether the 2libra reminder loop can run.
func (a *App) LibraRemindersEnabled() bool {
	return a.cfg.Libra.Reminders && a.libra != nil && a.libra.Authorized()
}

// LibraFollowsEnabled reports whether the follow-feed radar should run.
func (a *App) LibraFollowsEnabled() bool {
	return a.LibraRemindersEnabled() && a.cfg.Libra.Follows.Enabled
}

// loadPTSites builds one client per configured tracker. A malformed site is a
// startup error: silently disabling a tracker would make a missing sign-in
// look like a completed one.
func loadPTSites(cfg *config.Config, logger *slog.Logger, dryRun bool) ([]*ptsite.Site, error) {
	if len(cfg.PT.Sites) == 0 {
		return nil, nil
	}
	sites := make([]*ptsite.Site, 0, len(cfg.PT.Sites))
	for _, sc := range cfg.PT.Sites {
		site, err := ptsite.NewSite(sc, logger, dryRun)
		if err != nil {
			return nil, fmt.Errorf("ptsite %s: %w", sc.Name, err)
		}
		sites = append(sites, site)
	}
	logger.Info("pt sites loaded", "sites", len(sites), "poll", cfg.PT.PollInterval.String())
	return sites, nil
}

// openState opens the state database. Dry runs use a read-only store so they
// never create or modify anything.
func openState(path string, dryRun bool) (State, error) {
	if dryRun {
		return store.OpenRead(path)
	}
	return store.Open(path)
}

// NewWithDeps builds an App with injected dependencies (used by tests).
func NewWithDeps(cfg *config.Config, logger *slog.Logger, dryRun bool, src Fetcher, st State, bot Notifier) *App {
	if logger == nil {
		logger = slog.Default()
	}
	a := &App{cfg: cfg, log: logger, src: src, state: st, bot: bot, dryRun: dryRun, now: time.Now}
	if closer, ok := st.(interface{ Close() error }); ok {
		a.closer = closer.Close
	}
	a.sites = buildCheckinSites(cfg)
	a.restoreV2EXCookie()
	a.ptPollInterval = cfg.PT.PollInterval
	if a.ptPollInterval < time.Minute {
		a.ptPollInterval = 2 * time.Hour
	}
	return a
}

// SetPTSites attaches PT sites. It is called by New after loading the config;
// tests use it to inject a runner backed by an httptest server.
func (a *App) SetPTSites(sites []*ptsite.Site) {
	a.ptPollInterval = a.cfg.PT.PollInterval
	if a.ptPollInterval < time.Minute {
		a.ptPollInterval = 2 * time.Hour
	}
	firstRun := a.cfg.PT.FirstRun
	if firstRun == "" {
		firstRun = ptsite.FirstRunSkip
	}
	state, _ := a.state.(ptsite.State)
	a.ptRunner = ptsite.NewRunner(
		sites, state, a.log, firstRun,
		a.cfg.PT.Retries+1, a.cfg.PT.Concurrency, a.dryRun,
	)
	// The runner formats its own day key; pin it to checkin.timezone so the
	// terminal flag is written and read under the same date on any host
	// timezone.
	loc := a.checkinLoc()
	a.ptRunner.SetNow(func() time.Time { return a.now().In(loc) })
}

// buildCheckinSites turns credentials in the configuration into sites. A site
// is enabled exactly when its credential is present, so an existing deployment
// that never configured check-in keeps working unchanged. The 2libra site is
// attached later by SetLibraClient, once an OAuth token is on disk.
func buildCheckinSites(cfg *config.Config) []checkin.Site {
	var sites []checkin.Site
	if cfg.V2EX.Cookie != "" {
		sites = append(sites, checkin.NewV2EXSite(cfg.V2EX.Cookie, cfg.V2EX.WebBaseURL, cfg.Server.HTTPTimeout))
	}
	return sites
}

// SetCheckinSites overrides the configured sites (used by tests).
func (a *App) SetCheckinSites(sites []checkin.Site) {
	a.sites = sites
}

// libraCheckinSite claims the 2libra daily check-in through the open API
// (POST /api/v1/me/sign) with the OAuth token. There is no cookie signer: the
// site's /api/sign only accepts a browser session, and its cookie expires
// without warning, while the OAuth token refreshes itself.
type libraCheckinSite struct {
	client *libra.Client
	log    *slog.Logger
}

func (s *libraCheckinSite) Name() string { return "2libra" }

func (s *libraCheckinSite) SignIn(ctx context.Context) checkin.Result {
	res, err := s.client.SignIn(ctx)
	now := time.Now()
	if err == nil && !res.Already {
		// The check-in result text is not documented; log the raw payload of a
		// fresh sign so a shape change shows up in the daily log.
		s.log.Info("2libra check-in payload", "checkData", string(res.Check))
	}
	switch {
	case err == nil && res.Already:
		return checkin.Result{Site: s.Name(), Status: checkin.StatusAlready, Detail: libraSignDetail("今日已签过", res), At: now}
	case err == nil:
		return checkin.Result{Site: s.Name(), Status: checkin.StatusSuccess, Detail: libraSignDetail("签到成功", res), At: now}
	case errors.Is(err, libra.ErrInsufficientScope):
		return checkin.Result{Site: s.Name(), Status: checkin.StatusFailed, At: now,
			Detail: "缺少金币权限（write:economy），重新运行 --libra-auth 并勾选"}
	case errors.Is(err, libra.ErrUnauthorized):
		return checkin.Result{Site: s.Name(), Status: checkin.StatusFailed, At: now,
			Detail: "授权已失效，重新运行 --libra-auth"}
	default:
		return checkin.Result{Site: s.Name(), Status: checkin.StatusFailed, Detail: err.Error(), At: now}
	}
}

// libraCheckTags strips HTML from the check-in result text: the payload may
// carry the same fragment the site renders, and the card is plain text.
var libraCheckTags = regexp.MustCompile(`<[^>]*>`)

// libraCheckText flattens d.checkData into one line. The field is null on a
// repeat call and its shape is undocumented, so a string and a handful of
// common object keys are accepted; anything else renders as nothing.
func libraCheckText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	clean := func(s string) string { return strings.TrimSpace(libraCheckTags.ReplaceAllString(s, "")) }
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return clean(text)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	for _, key := range []string{"text", "desc", "label", "title", "message", "result"} {
		if v, ok := fields[key].(string); ok {
			if v = clean(v); v != "" {
				return v
			}
		}
	}
	return ""
}

// libraSignDetail renders "签到成功（签到勤勉检定 +1。，+200 金币，连续 345 天，
// 余额 147115）" and degrades to the bare prefix when the endpoint sent nothing.
func libraSignDetail(prefix string, res libra.SignResult) string {
	parts := make([]string, 0, 4)
	if text := libraCheckText(res.Check); text != "" {
		parts = append(parts, text)
	}
	if res.Coins > 0 {
		parts = append(parts, fmt.Sprintf("+%d 金币", res.Coins))
	}
	if res.Streak > 0 {
		parts = append(parts, fmt.Sprintf("连续 %d 天", res.Streak))
	}
	if res.Balance > 0 {
		parts = append(parts, fmt.Sprintf("余额 %d", res.Balance))
	}
	if len(parts) == 0 {
		return prefix
	}
	return prefix + "（" + strings.Join(parts, "，") + "）"
}

// v2exCookieFile is where the renewed V2EX session cookie lives. The config
// file is mounted read-only in the container, so renewals are written next to
// the state database instead, which is the only writable mount by design.
func v2exCookieFile(cfg *config.Config) string {
	if path := strings.TrimSpace(cfg.V2EX.CookieFile); path != "" {
		return path
	}
	return filepath.Join(filepath.Dir(cfg.Server.StatePath), "v2ex_cookie")
}

// v2exSite returns the V2EX check-in site, or nil when its cookie is not
// configured.
func (a *App) v2exSite() *checkin.V2EXSite {
	for _, site := range a.sites {
		if v2exSite, ok := site.(*checkin.V2EXSite); ok {
			return v2exSite
		}
	}
	return nil
}

// restoreV2EXCookie prefers the cookie the previous process renewed over the
// one in the read-only config file. A missing file is normal: the config
// cookie is the seed. A config file newer than the renewal file means the user
// just pasted a fresh cookie, and that must win over the stale renewal.
func (a *App) restoreV2EXCookie() {
	site := a.v2exSite()
	if site == nil {
		return
	}
	path := v2exCookieFile(a.cfg)
	info, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			a.log.Warn("could not read renewed V2EX cookie", "path", path, "err", err)
		}
		return
	}
	if src := strings.TrimSpace(a.cfg.SourcePath); src != "" {
		if srcInfo, serr := os.Stat(src); serr == nil && srcInfo.ModTime().After(info.ModTime()) {
			a.log.Info("config.yaml is newer than the renewed V2EX cookie; using config",
				"config", src, "cookie_file", path)
			return
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		a.log.Warn("could not read renewed V2EX cookie", "path", path, "err", err)
		return
	}
	cookie := strings.TrimSpace(string(raw))
	if cookie == "" {
		return
	}
	site.SetCookie(cookie)
	a.log.Info("using renewed V2EX session cookie", "path", path)
}

// refreshV2EXSession renews the sliding A2O/V2EX_TAB cookies and persists the
// result. Failures are logged, not fatal: the check-in itself still reports the
// session problem on its card.
func (a *App) refreshV2EXSession(ctx context.Context) {
	site := a.v2exSite()
	if site == nil {
		return
	}
	cookie, err := site.RefreshSession(ctx)
	if err != nil {
		a.log.Warn("V2EX session refresh failed", "err", err)
		return
	}
	if a.dryRun {
		a.log.Info("dry-run: V2EX session refreshed")
		return
	}
	path := v2exCookieFile(a.cfg)
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			a.log.Warn("could not create cookie directory", "path", dir, "err", err)
			return
		}
	}
	if err := os.WriteFile(path, []byte(cookie+"\n"), 0o600); err != nil {
		a.log.Warn("could not persist renewed V2EX cookie", "path", path, "err", err)
		return
	}
	// os.WriteFile keeps the mode of an existing file; force credentials-only.
	if err := os.Chmod(path, 0o600); err != nil {
		a.log.Warn("could not restrict renewed cookie file", "path", path, "err", err)
	}
	a.log.Info("V2EX session refreshed", "path", path)
}

// v2exRefreshLoop keeps the V2EX web session alive. V2EX slides A2O to 30 days
// and V2EX_TAB to 14 days on every authenticated visit, so one request a day
// renews both with margin; the first refresh runs at startup.
func (a *App) v2exRefreshLoop(ctx context.Context) {
	a.refreshV2EXSession(ctx)
	ticker := time.NewTicker(v2exRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.refreshV2EXSession(ctx)
		}
	}
}

// Close releases resources held by the app.
func (a *App) Close() error {
	if a.closer == nil {
		return nil
	}
	return a.closer()
}

// SetVersion records the build version so the startup message can report it.
func (a *App) SetVersion(v string) {
	a.version = v
}

// CheckConfig validates the loaded configuration and prints the resolved
// sites without secrets. It is used by --check-config.
func (a *App) CheckConfig() error {
	for _, site := range a.sites {
		a.log.Info("check-in site", "name", site.Name())
	}
	switch {
	case a.LibraRemindersEnabled():
		a.log.Info("2libra reminders", "status", "authorized")
		if a.LibraFollowsEnabled() {
			a.log.Info("2libra follow feed", "status", "enabled", "interval", a.cfg.Libra.Follows.Interval.String())
		}
	case !a.cfg.Libra.Reminders:
		a.log.Info("2libra reminders", "status", "disabled (libra.reminders=false)")
	case a.LibraConfigured():
		a.log.Info("2libra reminders", "status", "configured, no token (run --libra-auth)")
	default:
		a.log.Info("2libra reminders", "status", "disabled")
	}
	if a.ptRunner == nil {
		a.log.Info("PT sites: disabled (pt.sites is empty)")
		return nil
	}
	for _, site := range a.ptRunner.Sites() {
		cfg := site.Config()
		cookieFrom := "inline"
		if cfg.CookieEnv != "" {
			cookieFrom = "env:" + cfg.CookieEnv
		}
		a.log.Info("PT site",
			"name", cfg.Name,
			"host", cfg.Host(),
			"preset", cfg.Preset,
			"cookie_from", cookieFrom,
			"signin", cfg.Signin.Mode,
			"signin_path", cfg.Signin.Path,
			"messages", cfg.Messages.Engine,
			"messages_mode", cfg.Messages.Mode,
		)
	}
	a.log.Info("config OK", "pt_sites", len(a.ptRunner.Sites()))
	return nil
}

// CheckToken validates the personal access token and logs the identity.
func (a *App) CheckToken(ctx context.Context) error {
	m, err := a.src.Member(ctx)
	if err != nil {
		return err
	}
	a.member = m
	a.log.Info("authenticated with V2EX", "username", m.Username, "member_id", m.ID)
	return nil
}

// RemindersEnabled reports whether V2EX notification polling is configured.
// V2EX_TOKEN is optional: without it the service runs the daily check-in only.
func (a *App) RemindersEnabled() bool { return a.cfg.V2EX.Token != "" }

// NotifyStartup sends the "service started" card.
//
// With force=false it honours NOTIFY_STARTUP and skips the message when one
// was sent within NOTIFY_STARTUP_COOLDOWN (so a restart loop cannot spam the
// group). force=true is used by the --notify-startup flag and bypasses both.
func (a *App) NotifyStartup(ctx context.Context, force bool) error {
	if !force {
		if !a.cfg.Notify.Startup {
			return nil
		}
		if last, err := a.state.LastStartup(); err != nil {
			a.log.Warn("could not read last startup time", "err", err)
		} else if !last.IsZero() && a.cfg.Notify.StartupCooldown > 0 {
			if since := time.Since(last); since < a.cfg.Notify.StartupCooldown {
				a.log.Info("startup message skipped (cooldown)",
					"last_sent", last.Format(time.RFC3339), "ago", since.Round(time.Second))
				return nil
			}
		}
	}

	unread := -1
	if a.LibraRemindersEnabled() {
		// Keep the startup card fast even when 2libra is unreachable.
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		n, err := a.libra.UnreadCount(probeCtx)
		cancel()
		if err != nil {
			a.log.Debug("could not read 2libra unread count", "err", err)
		} else {
			unread = n
		}
	}
	lines := a.startupLines(unread)
	if a.dryRun {
		a.log.Info("dry-run: would send startup message", "lines", lines)
		return nil
	}
	if err := a.bot.Startup(ctx, lines); err != nil {
		return fmt.Errorf("send startup message: %w", err)
	}
	a.log.Info("startup message sent")
	if err := a.state.SetStartup(time.Now()); err != nil {
		a.log.Warn("could not record startup time", "err", err)
	}
	return nil
}

func (a *App) startupLines(unread int) []string {
	version := a.version
	if version == "" {
		version = "dev"
	}
	lines := []string{"版本: " + version}
	if a.member != nil {
		lines = append(lines, fmt.Sprintf("账号: @%s (id %d)", a.member.Username, a.member.ID))
	}
	lines = append(lines, "每日签到: "+a.checkinLabel())
	if a.ptRunner != nil {
		lines = append(lines, fmt.Sprintf("PT 站点: %d 个 · 消息轮询 %s", len(a.ptRunner.Sites()), a.ptPollInterval))
	}
	if a.LibraRemindersEnabled() {
		line := "2libra 提醒: 已授权"
		if unread >= 0 {
			line += fmt.Sprintf(" · 未读 %d", unread)
		}
		if a.LibraFollowsEnabled() {
			line += " · 关注流开"
		}
		lines = append(lines, line)
	} else if a.cfg.Libra.Reminders && a.LibraConfigured() {
		lines = append(lines, "2libra 提醒: 未授权（运行 --libra-auth）")
	}
	if a.RemindersEnabled() {
		lines = append(lines,
			"提醒: V2EX",
			"轮询间隔: "+a.cfg.Reminders.Interval.String(),
			"首轮策略: "+a.cfg.Reminders.FirstRun,
			"标记已读: "+yesNo(a.cfg.Reminders.MarkRead),
			"类型过滤: "+filterLabel(a.cfg.Reminders.FilterTypes),
		)
	} else {
		lines = append(lines, "提醒: 未启用（未设置 V2EX_TOKEN）")
	}
	lines = append(lines,
		"V2EX 代理: "+proxyLabel(),
		"状态文件: "+a.cfg.Server.StatePath,
	)
	return lines
}

// checkinLabel summarises the check-in schedule for the startup card.
func (a *App) checkinLabel() string {
	names := make([]string, 0, len(a.sites))
	for _, s := range a.sites {
		names = append(names, s.Name())
	}
	if a.ptRunner != nil {
		for _, s := range a.ptRunner.Sites() {
			if s.Config().Signin.Mode != "off" {
				names = append(names, s.Name())
			}
		}
	}
	if len(names) == 0 {
		return "未启用"
	}
	loc := a.checkinLoc()
	hour, minute, err := a.cfg.CheckinClock()
	if err != nil {
		hour, minute = 0, 0
	}
	return fmt.Sprintf("%s（每天 %02d:%02d %s）",
		strings.Join(names, " + "), hour, minute, loc)
}

// checkinLoc returns the configured schedule zone, falling back to the process
// zone when it is unset (tests build a Config directly).
func (a *App) checkinLoc() *time.Location {
	if loc, err := a.cfg.Location(); err == nil && loc != nil {
		return loc
	}
	return time.Local
}

// Run polls until the context is cancelled.
func (a *App) Run(ctx context.Context) error {
	a.log.Info("forum-keeper starting",
		"version", a.version,
		"interval", a.cfg.Reminders.Interval.String(),
		"dry_run", a.dryRun,
		"first_run", a.cfg.Reminders.FirstRun,
		"mark_read", a.cfg.Reminders.MarkRead,
		"state", a.cfg.Server.StatePath,
		"filter_types", a.cfg.Reminders.FilterTypes,
	)
	if err := a.NotifyStartup(ctx, false); err != nil {
		// A failed startup message must not stop the service.
		a.log.Warn("startup message failed", "err", err)
	}
	pendingForums := false
	if _, _, pending := a.loadPendingCheckinCard(feishu.CheckinGroupForums); pending {
		pendingForums = true
	}
	if _, _, pending := a.loadPendingCheckinCard(feishu.CheckinGroupPT); pending {
		pendingForums = true
	}
	if pendingForums {
		// A card from the previous process was never delivered; retry it even
		// when CHECKIN_ON_START is disabled.
		a.retryAt = time.Now().Add(time.Minute)
	}
	if a.v2exSite() != nil {
		// Keep the web session's A2O/V2EX_TAB sliding; the first refresh runs
		// immediately, so a restart picks up a renewed cookie right away.
		go a.v2exRefreshLoop(ctx)
	}
	if len(a.sites) > 0 || a.ptRunner != nil {
		a.maybeCheckinOnStart(ctx)
		go a.checkinLoop(ctx)
	}
	if a.ptMessageEnabled() {
		go a.ptMessageLoop(ctx)
	}
	if a.LibraRemindersEnabled() {
		go a.libraStreamLoop(ctx)
		go a.libraFallbackLoop(ctx)
		if a.LibraFollowsEnabled() {
			go a.libraFollowsLoop(ctx)
		}
	} else if a.cfg.Libra.Reminders && a.LibraConfigured() {
		a.log.Warn("2libra OAuth is configured but no token is stored; run --libra-auth")
	}

	if !a.RemindersEnabled() {
		if !a.LibraRemindersEnabled() {
			a.log.Info("V2EX and 2libra reminders disabled; running check-in only")
		}
		<-ctx.Done()
		a.log.Info("shutting down")
		return ctx.Err()
	}

	a.pollAndLog(ctx)

	ticker := time.NewTicker(a.cfg.Reminders.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			a.log.Info("shutting down")
			return ctx.Err()
		case <-ticker.C:
			a.pollAndLog(ctx)
		}
	}
}

// RunCheckins signs in to every configured site once and reports the outcome as
// a single Feishu card. It is safe to call repeatedly: every site treats
// "already signed in today" as a success.
func (a *App) RunCheckins(ctx context.Context) error {
	return a.runCheckins(ctx, true)
}

// runCheckins is the scheduled path when force is false: a legacy site that
// already reported today is not asked again just because a PT retry woke the
// loop. The public RunCheckins (CLI / startup) keeps the historical
// "always run" behaviour.
func (a *App) runCheckins(ctx context.Context, force bool) error {
	// A one-shot --checkin must renew the session too: cron-style deployments
	// never start the long-running refresh loop. The mutex inside the site
	// serialises this against the daemon's own refresh.
	a.refreshV2EXSession(ctx)
	var forumResults, ptResults []checkin.Result
	if len(a.sites) > 0 && (force || !a.legacyCheckinDoneToday()) {
		forumResults = checkin.Run(ctx, a.log, a.sites)
	}
	if a.ptRunner != nil {
		ptResults = a.ptRunner.RunDue(ctx)
		if force {
			ptResults = mergeCheckinResults(ptResults, a.ptRunner.TerminalResults(a.checkinDay()))
		}
	}

	a.retryAt = time.Time{}
	if retry := pendingRetry(forumResults); !retry.IsZero() {
		a.retryAt = retry
		a.log.Info("check-in deferred until the site's daily window opens",
			"at", retry.Format("2006-01-02 15:04:05"),
			"in", time.Until(retry).Round(time.Second).String())
	}
	if a.ptRunner != nil {
		if retry := a.ptRunner.NextRetry(); !retry.IsZero() {
			if a.retryAt.IsZero() || retry.Before(a.retryAt) {
				a.retryAt = retry
			}
			a.log.Info("PT check-in retry scheduled",
				"at", retry.Format("2006-01-02 15:04:05"),
				"in", time.Until(retry).Round(time.Second).String())
		}
	}

	// Do not mark the whole day done while a forum site still has an open
	// daily window; the PT card may be sent first, but the day stays open.
	allowMarkDone := pendingRetry(forumResults).IsZero()
	var firstErr error
	if err := a.deliverCheckinGroup(ctx, feishu.CheckinGroupForums, forumResults, allowMarkDone); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := a.deliverCheckinGroup(ctx, feishu.CheckinGroupPT, ptResults, allowMarkDone); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// deliverCheckinGroup sends one group's card (forums or PT) and keeps its
// pending card separate, so a failed PT card never blocks the forum card and
// vice versa.
func (a *App) deliverCheckinGroup(ctx context.Context, group string, results []checkin.Result, allowMarkDone bool) error {
	pendingEntries, pendingMarkDone, hasPending := a.loadPendingCheckinCard(group)
	if len(results) == 0 && !hasPending {
		a.log.Info("check-in group skipped", "group", group)
		return nil
	}

	ok := 0
	for _, r := range results {
		if r.OK() {
			ok++
		}
	}
	a.log.Info("check-in group finished", "group", group, "ok", ok, "total", len(results), "pending_card", hasPending)

	if a.dryRun {
		for _, r := range results {
			a.log.Info("dry-run: check-in result", "group", group, "site", r.Site, "status", string(r.Status), "detail", r.Detail)
		}
		if hasPending {
			a.log.Info("dry-run: would resend a pending check-in card", "group", group, "entries", len(pendingEntries))
		}
		return nil
	}

	legacyPending := false
	if retry := pendingRetry(results); !retry.IsZero() {
		legacyPending = true
	}
	fresh := make([]feishu.CheckinEntry, 0, len(results))
	for _, r := range results {
		if r.Pending() {
			continue
		}
		fresh = append(fresh, feishu.CheckinEntry{
			Site:   r.Site,
			OK:     r.OK(),
			Detail: r.Detail,
			Status: string(r.Status),
		})
	}
	entries := mergeCheckinEntries(pendingEntries, fresh)
	if len(entries) == 0 {
		return nil
	}
	markDone := allowMarkDone && !legacyPending
	if len(fresh) == 0 && hasPending {
		markDone = allowMarkDone && pendingMarkDone
	}
	err := a.sendCheckinCard(ctx, group, entries, markDone)
	if err != nil {
		// The card is persisted by sendCheckinCard; wake the loop soon instead
		// of waiting for tomorrow's schedule.
		a.retryAt = time.Now().Add(10 * time.Minute)
	}
	return err
}

func (a *App) loadPendingCheckinCard(group string) ([]feishu.CheckinEntry, bool, bool) {
	state, ok := a.state.(pendingCardState)
	if !ok {
		return nil, false, false
	}
	raw, markDone, found, err := state.PendingCheckinCard(group)
	if err != nil {
		a.log.Warn("could not read pending check-in card", "err", err)
		return nil, false, false
	}
	if !found {
		return nil, false, false
	}
	var entries []feishu.CheckinEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		a.log.Warn("could not decode pending check-in card", "err", err)
		return nil, false, false
	}
	return entries, markDone, true
}

// mergeCheckinEntries keeps the pending card's order and replaces a site with
// its fresher result when the retry ran it again.
func mergeCheckinResults(base, extra []checkin.Result) []checkin.Result {
	out := make([]checkin.Result, 0, len(base)+len(extra))
	index := make(map[string]int, len(base)+len(extra))
	add := func(r checkin.Result) {
		if i, ok := index[r.Site]; ok {
			out[i] = r
			return
		}
		index[r.Site] = len(out)
		out = append(out, r)
	}
	for _, r := range base {
		add(r)
	}
	for _, r := range extra {
		add(r)
	}
	return out
}

func mergeCheckinEntries(base, fresh []feishu.CheckinEntry) []feishu.CheckinEntry {
	out := make([]feishu.CheckinEntry, 0, len(base)+len(fresh))
	index := make(map[string]int, len(base)+len(fresh))
	add := func(e feishu.CheckinEntry) {
		if i, ok := index[e.Site]; ok {
			out[i] = e
			return
		}
		index[e.Site] = len(out)
		out = append(out, e)
	}
	for _, e := range base {
		add(e)
	}
	for _, e := range fresh {
		add(e)
	}
	return out
}

// pendingRetry returns the earliest moment a pending site can be retried, or
// the zero time when no site deferred.
func pendingRetry(results []checkin.Result) time.Time {
	var earliest time.Time
	for _, r := range results {
		if !r.Pending() {
			continue
		}
		at := r.RetryAfter
		if at.IsZero() {
			at = time.Now().Add(30 * time.Minute)
		}
		if earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	return earliest
}

// sendCheckinCard delivers the check-in card and retries only the delivery.
//
// The sign-in itself has already happened and every site reports a repeat as
// "already signed in", but re-running the sign-in to resend the card would
// waste a request and report a less useful result. A rejected card (Feishu
// throttling, transient outage) must not silently cost the whole day's report.
//
// The day is only marked as done once the card is accepted, so a send that
// never succeeds still lets CHECKIN_ON_START catch up after a restart.
func (a *App) sendCheckinCard(ctx context.Context, group string, entries []feishu.CheckinEntry, markDone bool) error {
	var err error
	for attempt := 1; attempt <= checkinCardAttempts; attempt++ {
		if attempt > 1 {
			delay := time.Duration(attempt-1) * checkinCardRetryBase
			a.log.Info("retrying check-in card", "attempt", attempt, "in", delay.Round(time.Second).String())
			select {
			case <-ctx.Done():
				a.savePendingCheckinCard(group, entries, markDone)
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		if err = a.bot.CheckinGroup(ctx, group, entries); err == nil {
			a.clearPendingCheckinCard(group)
			if markDone {
				if rerr := a.state.SetCheckin(a.now()); rerr != nil {
					a.log.Warn("could not record check-in time", "err", rerr)
				}
			}
			return nil
		}
		a.log.Warn("check-in card rejected", "attempt", attempt, "err", err)
	}
	a.savePendingCheckinCard(group, entries, markDone)
	return fmt.Errorf("send %s check-in card: %w", group, err)
}

func (a *App) savePendingCheckinCard(group string, entries []feishu.CheckinEntry, markDone bool) {
	state, ok := a.state.(pendingCardState)
	if !ok {
		return
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		a.log.Warn("could not encode pending check-in card", "err", err)
		return
	}
	if err := state.SavePendingCheckinCard(group, raw, markDone); err != nil {
		a.log.Warn("could not save pending check-in card", "err", err)
	}
}

func (a *App) clearPendingCheckinCard(group string) {
	state, ok := a.state.(pendingCardState)
	if !ok {
		return
	}
	if err := state.ClearPendingCheckinCard(group); err != nil {
		a.log.Warn("could not clear pending check-in card", "err", err)
	}
}

// ptMessageEnabled reports whether any configured PT site has inbox reading
// turned on.
func (a *App) ptMessageEnabled() bool {
	if a.ptRunner == nil {
		return false
	}
	for _, site := range a.ptRunner.Sites() {
		if site.Config().Messages.Engine != "off" {
			return true
		}
	}
	return false
}

// ptMessageLoop polls tracker inboxes. The first poll runs shortly after
// startup; with PT_FIRST_RUN=skip it only records existing unread messages.
func (a *App) ptMessageLoop(ctx context.Context) {
	delay := 10 * time.Second
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := a.pollPTMessages(ctx); err != nil {
			a.log.Warn("PT message poll failed", "err", err)
		}
		delay = a.ptPollInterval
		if delay < time.Minute {
			delay = 2 * time.Hour
		}
		// Spread requests over a small window so several instances or a
		// restart do not hit every tracker at the same second.
		if spread := int64(delay / 10); spread > 0 {
			delay += time.Duration(time.Now().UnixNano() % spread)
		}
	}
}

// PollPTMessages runs one inbox poll. It is used by the --pt-messages flag.
func (a *App) PollPTMessages(ctx context.Context) error {
	if a.ptRunner == nil {
		a.log.Info("PT message poll skipped: PT is not configured")
		return nil
	}
	return a.pollPTMessages(ctx)
}

// pollPTMessages delivers pending messages first, then fetches new unread
// entries. A message is marked seen only after the card is accepted.
func (a *App) pollPTMessages(ctx context.Context) error {
	if a.ptRunner == nil {
		return nil
	}
	pending, err := a.ptRunner.Pending()
	if err != nil {
		return fmt.Errorf("load pending PT messages: %w", err)
	}
	if len(pending) > 0 {
		if a.dryRun {
			a.log.Info("dry-run: would resend pending PT messages", "count", len(pending))
		} else {
			if err := a.bot.SiteMessages(ctx, toSiteMessages(pending)); err != nil {
				return fmt.Errorf("send pending PT messages: %w", err)
			}
			a.ptRunner.MarkSent(pending)
			a.log.Info("pending PT messages delivered", "count", len(pending))
		}
	}

	msgs, err := a.ptRunner.FetchNew(ctx)
	if err != nil {
		return fmt.Errorf("fetch PT messages: %w", err)
	}
	if len(msgs) == 0 {
		return nil
	}
	if a.dryRun {
		for _, m := range msgs {
			a.log.Info("dry-run: would push PT message", "site", m.Site, "id", m.ID, "title", m.Title)
		}
		return nil
	}
	if err := a.bot.SiteMessages(ctx, toSiteMessages(msgs)); err != nil {
		return fmt.Errorf("send PT messages: %w", err)
	}
	a.ptRunner.MarkSent(msgs)
	a.log.Info("PT messages pushed", "count", len(msgs))
	return nil
}

func toSiteMessages(msgs []ptsite.Message) []feishu.SiteMessage {
	out := make([]feishu.SiteMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, feishu.SiteMessage{
			Site:  m.Site,
			Title: m.Title,
			Date:  m.Date,
			Body:  m.Body,
			URL:   m.URL,
		})
	}
	return out
}

// maybeCheckinOnStart catches up at startup when CHECKIN_ON_START is enabled:
// if today's sign-in has not happened yet (the container was down or restarting
// across the scheduled time), it runs immediately. The per-day guard matters
// because containers restart often and a restart loop must not spam the group.
func (a *App) maybeCheckinOnStart(ctx context.Context) {
	if !a.cfg.Checkin.OnStart {
		return
	}
	if a.checkedInToday() {
		a.log.Info("check-in on start skipped: already ran today")
		return
	}
	a.log.Info("running check-in on start (catch-up)")
	if err := a.RunCheckins(ctx); err != nil {
		a.log.Warn("check-in on start failed", "err", err)
	}
}

// checkedInToday reports whether a check-in already ran on the current
// calendar day in the configured zone.
func (a *App) legacyCheckinDoneToday() bool {
	if len(a.sites) == 0 {
		return true
	}
	last, err := a.state.LastCheckin()
	if err != nil {
		a.log.Warn("could not read last check-in time", "err", err)
		return false
	}
	return !last.IsZero() && checkin.SameLocalDay(last, a.now(), a.checkinLoc())
}

// checkinDay is the day key for daily check-ins: it uses checkin.timezone, not
// the host's timezone, so the same date is written and read everywhere.
func (a *App) checkinDay() string {
	return a.now().In(a.checkinLoc()).Format("2006-01-02")
}

func (a *App) checkedInToday() bool {
	if _, _, pending := a.loadPendingCheckinCard(feishu.CheckinGroupForums); pending {
		return false
	}
	if _, _, pending := a.loadPendingCheckinCard(feishu.CheckinGroupPT); pending {
		return false
	}
	if !a.legacyCheckinDoneToday() {
		return false
	}
	if a.ptRunner == nil {
		return true
	}
	return a.ptRunner.AllTerminal(a.checkinDay())
}

// checkinLoop sleeps until the configured wall-clock time and then signs in.
func (a *App) checkinLoop(ctx context.Context) {
	for {
		now := time.Now()
		retry := a.retryAt
		if a.ptRunner != nil {
			if next := a.ptRunner.NextRetry(); !next.IsZero() && (retry.IsZero() || next.Before(retry)) {
				retry = next
			}
		}
		var delay time.Duration
		if !retry.IsZero() && retry.After(now) {
			delay = retry.Sub(now)
			a.log.Info("check-in retry scheduled",
				"at", retry.Format("2006-01-02 15:04:05"),
				"in", delay.Round(time.Second).String())
		} else {
			a.retryAt = time.Time{}
			hour, minute, err := a.cfg.CheckinClock()
			if err != nil {
				return
			}
			delay = checkin.UntilNext(now, hour, minute, a.checkinLoc())
			next := now.Add(delay).In(a.checkinLoc())
			a.log.Info("next check-in scheduled",
				"at", next.Format("2006-01-02 15:04:05"),
				"in", delay.Round(time.Second).String())
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		// A start-up catch-up (or an earlier run today) may already have signed
		// in; do not send a second card.
		if a.checkedInToday() {
			a.log.Info("scheduled check-in skipped: already ran today")
			a.retryAt = time.Time{}
			continue
		}

		runCtx, cancel := context.WithTimeout(ctx, checkinRunTimeout)
		err := a.runCheckins(runCtx, false)
		cancel()
		if err != nil {
			a.log.Error("check-in failed", "err", err)
		}
	}
}

// PollOnce performs a single fetch/diff/push cycle and returns how many
// notifications were pushed.
func (a *App) PollOnce(ctx context.Context) (int, error) {
	items, err := a.fetch(ctx)
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		a.log.Debug("no notifications returned")
		return 0, nil
	}

	ids := make([]int, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}

	newIDs, err := a.state.FilterNew(ids)
	if err != nil {
		return 0, err
	}
	if len(newIDs) == 0 {
		a.log.Debug("no new notifications", "fetched", len(items))
		return 0, nil
	}

	count, err := a.state.Count()
	if err != nil {
		return 0, err
	}

	// On the very first ever run the store is empty. By default we only record
	// the current notifications so a fresh deploy does not spam the group.
	if count == 0 && a.cfg.Reminders.FirstRun == config.FirstRunSkip {
		if a.dryRun {
			a.log.Info("dry-run: first run would record existing notifications without pushing", "count", len(ids))
			for _, it := range items {
				a.log.Info("dry-run: would record (not push)",
					"id", it.ID,
					"member", it.Member.Username,
					"text", it.Text,
					"topic", feishu.TopicID(it),
					"created", time.Unix(it.Created, 0).Format(time.RFC3339),
				)
			}
			return 0, nil
		}
		a.log.Info("first run: recording existing notifications without pushing", "count", len(ids))
		if err := a.state.Mark(ids); err != nil {
			return 0, err
		}
		return 0, nil
	}

	isNew := make(map[int]struct{}, len(newIDs))
	for _, id := range newIDs {
		isNew[id] = struct{}{}
	}

	fresh := make([]v2ex.Notification, 0, len(newIDs))
	for _, it := range items {
		if _, ok := isNew[it.ID]; !ok {
			continue
		}
		if !a.passFilter(it) {
			continue
		}
		fresh = append(fresh, it)
	}

	if a.dryRun {
		for _, it := range fresh {
			a.log.Info("dry-run: would push",
				"id", it.ID,
				"member", it.Member.Username,
				"text", it.Text,
				"topic", feishu.TopicID(it),
				"snippet", feishu.Snippet(it),
			)
		}
		if len(fresh) == 0 {
			a.log.Info("dry-run: filtered out all new notifications", "new", len(newIDs))
		}
		return len(fresh), nil
	}

	if len(fresh) == 0 {
		// Everything new was filtered out. Remember it so we do not re-evaluate
		// the same entries on every poll.
		if err := a.state.Mark(newIDs); err != nil {
			return 0, err
		}
		return 0, nil
	}

	if err := a.bot.Notify(ctx, fresh); err != nil {
		return 0, fmt.Errorf("push notifications: %w", err)
	}

	// Log here rather than in pollAndLog so --once reports pushes too.
	a.log.Info("pushed notifications", "count", len(fresh))

	// Persist only after a successful push: a failing webhook is retried on the
	// next poll instead of being silently dropped.
	if err := a.state.Mark(newIDs); err != nil {
		return len(fresh), err
	}

	if a.cfg.Reminders.MarkRead {
		for _, it := range fresh {
			if err := a.src.DeleteNotification(ctx, it.ID); err != nil {
				a.log.Warn("mark read failed", "id", it.ID, "err", err)
			}
		}
	}
	return len(fresh), nil
}

// fetch walks notification pages (newest first) until it has seen everything
// worth looking at.
func (a *App) fetch(ctx context.Context) ([]v2ex.Notification, error) {
	var all []v2ex.Notification
	seen := make(map[int]struct{})

	for page := 1; page <= a.cfg.Reminders.MaxPages; page++ {
		items, err := a.src.Notifications(ctx, page)
		if err != nil {
			return nil, fmt.Errorf("fetch notifications page %d: %w", page, err)
		}
		if len(items) == 0 {
			break
		}

		pageIDs := make([]int, 0, len(items))
		for _, it := range items {
			if _, dup := seen[it.ID]; dup {
				continue
			}
			seen[it.ID] = struct{}{}
			all = append(all, it)
			pageIDs = append(pageIDs, it.ID)
		}

		if len(items) < notificationsPageSize {
			break
		}
		// Notifications are ordered newest first, so an entirely-known page
		// means every following page is known too.
		newOnPage, err := a.state.FilterNew(pageIDs)
		if err != nil {
			return nil, err
		}
		if len(newOnPage) == 0 {
			break
		}
	}
	return all, nil
}

func (a *App) passFilter(it v2ex.Notification) bool {
	if len(a.cfg.Reminders.FilterTypes) == 0 {
		return true
	}
	kind := feishu.KindOf(it.Text)
	for _, f := range a.cfg.Reminders.FilterTypes {
		if strings.EqualFold(f, kind) {
			return true
		}
	}
	return false
}

// libraState is the optional dedupe surface for 2libra notifications. It is
// separate from State so existing test fakes keep compiling.
type libraState interface {
	FilterNewLibra(ids []string) ([]string, error)
	MarkLibra(ids []string) error
	LibraFirstRunDone() (bool, error)
	SetLibraFirstRunDone() error
}

// libraFollowState is the dedupe and cursor surface for the follow-feed radar.
type libraFollowState interface {
	FilterNewLibraFollows(ids []string) ([]string, error)
	MarkLibraFollows(ids []string) error
	LibraFollowsFirstRunDone() (bool, error)
	SetLibraFollowsFirstRunDone() error
	LastLibraFollowRead() (time.Time, error)
	SetLibraFollowRead(at time.Time) error
}

// libraPageSize is the maximum limit accepted by the 2libra list endpoints.
const libraPageSize = 50

// PollLibraOnce fetches the newest notification pages, pushes the unseen ones
// and marks them only after the card was accepted. It mirrors PollOnce's
// first-run and dedupe rules.
func (a *App) PollLibraOnce(ctx context.Context) (int, error) {
	if a.libra == nil {
		return 0, errors.New("2libra reminders are not configured")
	}
	st, ok := a.state.(libraState)
	if !ok {
		return 0, errors.New("state store does not support 2libra notifications")
	}

	items, err := a.fetchLibra(ctx)
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		a.log.Debug("no 2libra notifications returned")
		if !a.dryRun {
			if done, _ := st.LibraFirstRunDone(); !done {
				_ = st.SetLibraFirstRunDone()
			}
		}
		return 0, nil
	}

	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	newIDs, err := st.FilterNewLibra(ids)
	if err != nil {
		return 0, err
	}
	if len(newIDs) == 0 {
		a.log.Debug("no new 2libra notifications", "fetched", len(items))
		return 0, nil
	}

	firstRunDone, err := st.LibraFirstRunDone()
	if err != nil {
		return 0, err
	}
	if !firstRunDone && a.cfg.Reminders.FirstRun == config.FirstRunSkip {
		if a.dryRun {
			a.log.Info("dry-run: first 2libra run would record existing notifications without pushing", "count", len(ids))
			for _, it := range items {
				a.log.Info("dry-run: would record (not push)",
					"id", it.ID, "type", it.Type, "actor", it.Actor())
			}
			return 0, nil
		}
		a.log.Info("first 2libra run: recording existing notifications without pushing", "count", len(ids))
		if err := st.MarkLibra(ids); err != nil {
			return 0, err
		}
		if err := st.SetLibraFirstRunDone(); err != nil {
			return 0, err
		}
		return 0, nil
	}

	// Only unseen notifications can be pushed; the filter is applied after
	// that so filtering one kind does not keep it "new" forever.
	isNew := make(map[string]struct{}, len(newIDs))
	for _, id := range newIDs {
		isNew[id] = struct{}{}
	}
	fresh := make([]libra.Notification, 0, len(newIDs))
	for _, it := range items {
		if _, ok := isNew[it.ID]; !ok {
			continue
		}
		if !a.passLibraFilter(it) {
			continue
		}
		fresh = append(fresh, it)
	}

	if a.dryRun {
		for _, it := range fresh {
			a.log.Info("dry-run: would push 2libra notification",
				"id", it.ID, "type", it.Type, "actor", it.Actor(), "title", it.Payload.PostTitle)
		}
		if len(fresh) == 0 {
			a.log.Info("dry-run: filtered out all new 2libra notifications", "new", len(newIDs))
		}
		return len(fresh), nil
	}

	if len(fresh) == 0 {
		if err := st.MarkLibra(newIDs); err != nil {
			return 0, err
		}
		if !firstRunDone {
			if err := st.SetLibraFirstRunDone(); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}

	if err := a.bot.LibraNotify(ctx, fresh, a.libra.WebBase()); err != nil {
		return 0, fmt.Errorf("push 2libra notifications: %w", err)
	}
	a.log.Info("pushed 2libra notifications", "count", len(fresh), "lag", newestLag(fresh).Round(time.Second))

	if a.cfg.Libra.MarkRead {
		ids := make([]string, 0, len(fresh))
		for _, it := range fresh {
			ids = append(ids, it.ID)
		}
		if err := a.libra.MarkNotificationsRead(ctx, ids); err != nil {
			// The card is already delivered; a failed badge update must not
			// make the same notifications get pushed again.
			a.log.Warn("could not mark 2libra notifications read", "err", err)
		}
	}

	if err := st.MarkLibra(newIDs); err != nil {
		return len(fresh), err
	}
	if !firstRunDone {
		if err := st.SetLibraFirstRunDone(); err != nil {
			return len(fresh), err
		}
	}
	return len(fresh), nil
}

// fetchLibra walks the newest pages until one is short or the page budget is
// exhausted, de-duplicating by the notification uuid.
func (a *App) fetchLibra(ctx context.Context) ([]libra.Notification, error) {
	maxPages := a.cfg.Reminders.MaxPages
	if maxPages < 1 {
		maxPages = 1
	}
	var all []libra.Notification
	seen := make(map[string]struct{})
	for page := 1; page <= maxPages; page++ {
		res, err := a.libra.Notifications(ctx, page, libraPageSize)
		if err != nil {
			return nil, err
		}
		if len(res.List) == 0 {
			break
		}
		for _, it := range res.List {
			if _, ok := seen[it.ID]; ok {
				continue
			}
			seen[it.ID] = struct{}{}
			all = append(all, it)
		}
		if len(res.List) < libraPageSize {
			break
		}
	}
	return all, nil
}

func (a *App) passLibraFilter(it libra.Notification) bool {
	if len(a.cfg.Libra.FilterTypes) == 0 {
		return true
	}
	for _, f := range a.cfg.Libra.FilterTypes {
		if strings.EqualFold(f, it.Type) {
			return true
		}
	}
	return false
}

// PollLibraFollowsOnce checks the follow-feed unread count, fetches the first
// page when it changed, and pushes the unseen activities. It advances the
// read cursor only after the card was accepted.
func (a *App) PollLibraFollowsOnce(ctx context.Context) (int, error) {
	if a.libra == nil {
		return 0, errors.New("2libra reminders are not configured")
	}
	st, ok := a.state.(libraFollowState)
	if !ok {
		return 0, errors.New("state store does not support the 2libra follow feed")
	}

	lastRead, err := st.LastLibraFollowRead()
	if err != nil {
		return 0, err
	}
	if !lastRead.IsZero() {
		unread, err := a.libra.FollowsUnreadCount(ctx, lastRead)
		if err != nil {
			return 0, err
		}
		if unread == 0 {
			return 0, nil
		}
	}

	feed, err := a.libra.FollowsTimeline(ctx, 1, libraPageSize)
	if err != nil {
		return 0, err
	}
	items := feed.Items
	keys := make([]string, 0, len(items))
	for _, it := range items {
		if key := it.Key(); key != "" {
			keys = append(keys, key)
		}
	}
	cursor := followCursor(items, lastRead, time.Now())

	firstRunDone, err := st.LibraFollowsFirstRunDone()
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		if a.dryRun {
			a.log.Debug("dry-run: no 2libra follow activity")
			return 0, nil
		}
		if err := st.MarkLibraFollows(keys); err != nil {
			return 0, err
		}
		if !firstRunDone {
			if err := st.SetLibraFollowsFirstRunDone(); err != nil {
				return 0, err
			}
		}
		return 0, st.SetLibraFollowRead(cursor)
	}

	newKeys, err := st.FilterNewLibraFollows(keys)
	if err != nil {
		return 0, err
	}
	if !firstRunDone && a.cfg.Libra.Follows.FirstRun == config.FirstRunSkip {
		if a.dryRun {
			a.log.Info("dry-run: first 2libra follow run would record existing activity without pushing", "count", len(keys))
			for _, it := range items {
				a.log.Info("dry-run: would record follow activity",
					"key", it.Key(), "kind", it.Kind(), "actor", it.Actor(), "title", it.Title())
			}
			return 0, nil
		}
		a.log.Info("first 2libra follow run: recording existing activity without pushing", "count", len(keys))
		if err := st.MarkLibraFollows(keys); err != nil {
			return 0, err
		}
		if err := st.SetLibraFollowsFirstRunDone(); err != nil {
			return 0, err
		}
		// Baseline at now: existing activity is deliberately skipped, so an
		// item timestamp would leave the unread count permanently non-zero.
		return 0, st.SetLibraFollowRead(time.Now())
	}

	isNew := make(map[string]struct{}, len(newKeys))
	for _, key := range newKeys {
		isNew[key] = struct{}{}
	}
	fresh := make([]libra.FollowItem, 0, len(newKeys))
	for _, it := range items {
		if _, ok := isNew[it.Key()]; ok {
			fresh = append(fresh, it)
		}
	}

	if a.dryRun {
		for _, it := range fresh {
			a.log.Info("dry-run: would push 2libra follow activity",
				"key", it.Key(), "kind", it.Kind(), "actor", it.Actor(), "title", it.Title())
		}
		return len(fresh), nil
	}

	if len(fresh) > 0 {
		if err := a.bot.LibraFollowNotify(ctx, fresh, a.libra.WebBase()); err != nil {
			return 0, fmt.Errorf("push 2libra follow activity: %w", err)
		}
		a.log.Info("pushed 2libra follow activity", "count", len(fresh))
	}

	if err := st.MarkLibraFollows(keys); err != nil {
		return len(fresh), err
	}
	if !firstRunDone {
		if err := st.SetLibraFollowsFirstRunDone(); err != nil {
			return len(fresh), err
		}
	}
	if err := st.SetLibraFollowRead(cursor); err != nil {
		return len(fresh), err
	}
	return len(fresh), nil
}

// followCursor advances to the newest item the server returned. Using the
// item timestamp instead of wall-clock now keeps activities that arrive while
// the card is being sent from being skipped.
func followCursor(items []libra.FollowItem, lastRead, now time.Time) time.Time {
	var latest time.Time
	for _, it := range items {
		if t := it.Created(); t.After(latest) {
			latest = t
		}
	}
	switch {
	case latest.IsZero():
		return now
	case latest.Before(lastRead):
		return now
	case latest.After(now):
		return now
	default:
		return latest.Add(time.Second)
	}
}

// libraStreamMinBackoff / libraStreamMaxBackoff are the documented reconnect
// schedule for the notification stream (5s doubling to 60s).
const (
	libraStreamMinBackoff = 5 * time.Second
	libraStreamMaxBackoff = 60 * time.Second
)

// libraStreamLoop keeps the SSE connection open. The frame carries no content,
// so a ready/reconnect or notification_update triggers one list fetch. Every
// reconnect also fetches once to cover events missed while disconnected.
func (a *App) libraStreamLoop(ctx context.Context) {
	_ = a.pollLibraAndLog(ctx)
	backoff := libraStreamMinBackoff
	for {
		if a.libraStopped.Load() || ctx.Err() != nil {
			return
		}
		started := time.Now()
		var pollErr error
		err := a.libra.Stream(ctx, func(ev libra.StreamEvent) bool {
			switch ev {
			case libra.StreamReady, libra.StreamNotificationUpdate:
				if pollErr = a.pollLibraAndLog(ctx); pollErr != nil {
					// Keep the stream from spinning on updates we cannot
					// fetch: drop it and use the reconnect backoff to retry.
					return false
				}
			}
			return !a.libraStopped.Load() && ctx.Err() == nil
		})
		if a.libraStopped.Load() || ctx.Err() != nil {
			return
		}
		if pollErr != nil {
			err = pollErr
		}
		if err == nil {
			return
		}
		if errors.Is(err, libra.ErrUnauthorized) || errors.Is(err, libra.ErrInsufficientScope) {
			a.stopLibraPolling(ctx, err)
			return
		}
		if time.Since(started) >= time.Minute {
			backoff = libraStreamMinBackoff
		}
		wait := backoff
		var apiErr *libra.APIError
		if errors.As(err, &apiErr) && apiErr.RetryAfter > wait {
			wait = apiErr.RetryAfter
		}
		if errors.Is(err, libra.ErrStreamReconnect) {
			a.log.Debug("2libra stream reconnect", "retry_in", wait)
		} else {
			a.log.Warn("2libra stream disconnected", "err", err, "retry_in", wait)
		}
		if backoff < libraStreamMaxBackoff {
			backoff *= 2
			if backoff > libraStreamMaxBackoff {
				backoff = libraStreamMaxBackoff
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// libraFallbackLoop polls the notification list on the reminder interval even
// while the SSE stream is connected. The stream is the fast path, but it is not
// a delivery guarantee: 2libra has been observed emitting the
// notification_update frame for a batch-generated (pandora) notification
// minutes after created_at, which left the card that late. Polling caps that
// lag at reminders.interval and also covers events lost while the stream is
// being re-established.
func (a *App) libraFallbackLoop(ctx context.Context) {
	interval := a.cfg.Reminders.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.libraStopped.Load() {
				return
			}
			_ = a.pollLibraAndLog(ctx)
		}
	}
}

// newestLag reports how long the newest pushed notification waited between
// created_at and delivery. A large value points at the source (late SSE frame
// or late list insert), not at the webhook.
func newestLag(items []libra.Notification) time.Duration {
	var lag time.Duration
	now := time.Now()
	for _, it := range items {
		created := it.Created()
		if created.IsZero() {
			continue
		}
		if d := now.Sub(created); d > lag {
			lag = d
		}
	}
	return lag
}

func (a *App) pollLibraAndLog(ctx context.Context) error {
	a.libraPollMu.Lock()
	defer a.libraPollMu.Unlock()
	if a.libra == nil || a.libraStopped.Load() {
		return nil
	}
	n, err := a.PollLibraOnce(ctx)
	if err == nil {
		a.libraFailures.Store(0)
		if n > 0 {
			a.log.Info("2libra poll pushed", "count", n)
		}
		return nil
	}
	if errors.Is(err, libra.ErrUnauthorized) || errors.Is(err, libra.ErrInsufficientScope) {
		a.stopLibraPolling(ctx, err)
		return err
	}
	fails := a.libraFailures.Add(1)
	if fails == 1 || fails%10 == 0 {
		a.log.Error("2libra poll failed", "err", err, "consecutive_failures", fails)
	}
	return err
}

// libraFollowsLoop polls the follow-feed unread count. The list is only
// fetched when something new is waiting, so a quiet feed costs one request per
// interval.
func (a *App) libraFollowsLoop(ctx context.Context) {
	_ = a.pollLibraFollowsAndLog(ctx)
	interval := a.cfg.Libra.Follows.Interval
	if interval < time.Minute {
		interval = 10 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.libraStopped.Load() {
				return
			}
			_ = a.pollLibraFollowsAndLog(ctx)
		}
	}
}

func (a *App) pollLibraFollowsAndLog(ctx context.Context) error {
	if a.libra == nil || a.libraStopped.Load() {
		return nil
	}
	n, err := a.PollLibraFollowsOnce(ctx)
	if err == nil {
		a.libraFollowFailures.Store(0)
		if n > 0 {
			a.log.Info("2libra follow poll pushed", "count", n)
		}
		return nil
	}
	if errors.Is(err, libra.ErrUnauthorized) || errors.Is(err, libra.ErrInsufficientScope) {
		a.stopLibraPolling(ctx, err)
		return err
	}
	nFailures := a.libraFollowFailures.Add(1)
	if nFailures == 1 || nFailures%10 == 0 {
		a.log.Error("2libra follow poll failed", "err", err, "consecutive_failures", nFailures)
	}
	return err
}

// stopLibraPolling reports the one failure retrying cannot fix and leaves the
// loop. Only a new authorization (and a restart) restores reminders.
func (a *App) stopLibraPolling(ctx context.Context, cause error) {
	if !a.libraStopped.CompareAndSwap(false, true) {
		return
	}
	text := "2libra 提醒已停止：授权已失效。请运行 --libra-auth 重新授权后重启。"
	if errors.Is(cause, libra.ErrInsufficientScope) {
		text = "2libra 提醒已停止：授权缺少 read:me 权限。请在 2libra「授权应用」重新授权后运行 --libra-auth，再重启。"
	}
	a.log.Error("2libra reminders stopped", "err", cause)
	if a.dryRun {
		return
	}
	alertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := a.bot.Alert(alertCtx, text); err != nil {
		a.log.Warn("could not send 2libra alert", "err", err)
	}
}

func (a *App) pollAndLog(ctx context.Context) {
	if !a.RemindersEnabled() {
		return
	}
	if a.pollStopped {
		return
	}
	_, err := a.PollOnce(ctx)
	if err != nil {
		a.failures++
		a.log.Error("poll failed", "err", err, "consecutive_failures", a.failures)
		switch {
		case errors.Is(err, v2ex.ErrUnauthorized):
			a.stopPollingOnRejectedToken(ctx, err)
		case errors.Is(err, v2ex.ErrBlocked):
			a.maybeAlert(ctx, err, alertBlockedInterval)
		default:
			a.maybeAlert(ctx, err, alertMinInterval)
		}
		return
	}
	if a.failures > 0 {
		a.log.Info("recovered after failures", "previous_failures", a.failures)
		a.failures = 0
	}
	if rl, ok := a.src.(rateLimiter); ok {
		if r := rl.RateLimit(); r.Limit > 0 {
			a.log.Debug("rate limit", "remaining", r.Remaining, "limit", r.Limit, "reset", r.Reset.Format(time.RFC3339))
		}
	}
}

// stopPollingOnRejectedToken handles the one error that retrying cannot fix: a
// token V2EX has rejected. The group gets one final card naming the fix, then
// polling stops until the process restarts with a new token. Without this the
// account receives an alert every alertMinInterval for as long as the token
// stays broken.
func (a *App) stopPollingOnRejectedToken(ctx context.Context, cause error) {
	a.pollStopped = true
	a.log.Error("polling stopped: V2EX rejected the token; update v2ex.token and restart",
		"err", cause)
	if !a.cfg.Notify.AlertOnError {
		return
	}
	text := fmt.Sprintf("⚠️ V2EX 通知已停止\n令牌被拒绝（%s）\n不会继续重试；更新 v2ex.token 并重启后恢复",
		feishu.RedactWebhook(truncateErr(cause, 300)))
	a.sendAlert(ctx, text)
}

func (a *App) maybeAlert(ctx context.Context, cause error, interval time.Duration) {
	if !a.cfg.Notify.AlertOnError || a.failures < alertThreshold {
		return
	}
	if time.Since(a.lastAlert) < interval {
		return
	}
	text := fmt.Sprintf("⚠️ V2EX 通知服务异常\n连续失败 %d 次\n最近错误: %s",
		a.failures, feishu.RedactWebhook(truncateErr(cause, 300)))
	a.sendAlert(ctx, text)
}

// sendAlert records the attempt and delivers one card. The alert must still go
// out even if the parent context is cancelled.
func (a *App) sendAlert(ctx context.Context, text string) {
	a.lastAlert = time.Now()
	alertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := a.bot.Alert(alertCtx, text); err != nil {
		a.log.Error("failed to send alert", "err", err)
	}
}

func truncateErr(err error, max int) string {
	s := err.Error()
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max])) + "…"
}

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

func filterLabel(types []string) string {
	if len(types) == 0 {
		return "全部"
	}
	return strings.Join(types, ", ")
}

// proxyLabel reports whether a proxy is configured for outgoing V2EX requests,
// and which standard variable supplied it. Only the variable *name* is reported:
// its value may embed credentials and would otherwise end up in the Feishu
// message as plain text.
func proxyLabel() string {
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return "已设置（" + key + "）"
		}
	}
	return "未设置（直连）"
}
