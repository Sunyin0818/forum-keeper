package checkin

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURLV2EX is the web origin (not the API base). The daily-bonus
// mission is a normal web page that authenticates with the A2 session cookie;
// the API token used for notifications does not work here.
const DefaultBaseURLV2EX = "https://www.v2ex.com"

var (
	// onceRe captures the one-time token embedded in the mission page.
	// Example: <a href="/mission/daily/redeem?once=123456">领取</a>
	onceRe = regexp.MustCompile(`/mission/daily/redeem\?once=(\d+)`)
	// rewardRe matches the explicit confirmation shown right after claiming.
	rewardRe = regexp.MustCompile(`已成功领取每日登录奖励\s*(\d+)\s*(铜币|银币|金币)`)
	// anyRewardRe is the loose fallback used on the claim pages when the
	// explicit confirmation is missing or malformed.
	anyRewardRe = regexp.MustCompile(`(\d+)\s*(铜币|银币|金币)`)
	// coinImgRe reads the balance widget: a number followed by a coin icon.
	// alt B = 铜币, S = 银币, G = 金币 (1 金币 = 100 银币 = 10000 铜币).
	coinImgRe = regexp.MustCompile(`(\d+)\s*<img[^>]*alt="([BSG])"`)
	// ledgerRewardRe matches the /balance ledger row V2EX writes for the daily
	// bonus, e.g. "20261007 的每日登录奖励 8 铜币". The ledger is written
	// server-side, so it is a more reliable source for the day's reward than the
	// claim page's flash message. The leading date is captured so a row from a
	// previous day is never mistaken for today's.
	ledgerRewardRe = regexp.MustCompile(`(\d{8})\s*的每日登录奖励\s*(\d+)\s*(铜币|银币|金币)`)
	// missionDayRe captures the mission day key V2EX stamps into the daily page,
	// e.g. "20261009" from "v2ex:member:123456:20261009". The mission day runs
	// 08:00-08:00 UTC+8, so before 08:00 the key is still yesterday's date.
	missionDayRe = regexp.MustCompile(`v2ex:member:\d+:(\d{8})`)
	// titleRe reads the page title, which is the cheapest way to name a page
	// the claim flow did not expect (a login or challenge screen).
	titleRe = regexp.MustCompile(`(?is)<title>\s*(.*?)\s*</title>`)
	// flashRe captures one flash message, which is where V2EX explains a claim
	// it did not perform ("请重新点击一次…", "领取失败…").
	flashRe = regexp.MustCompile(`(?is)<div class="message"[^>]*>(.*?)</div>`)
	// htmlScriptRe and htmlTagRe flatten a page to text for diagnostics.
	htmlScriptRe = regexp.MustCompile(`(?is)<script.*?</script>|<style.*?</style>`)
	htmlTagRe    = regexp.MustCompile(`<[^>]+>`)
)

const (
	// v2exWindowHour is when V2EX opens a new mission day: 08:00 UTC+8, i.e.
	// 00:00 UTC. Nothing can be claimed before it.
	v2exWindowHour = 8
	// v2exRetryInterval backs off when the mission day has still not rolled over
	// after its window (V2EX is sometimes late).
	v2exRetryInterval = 30 * time.Minute
	// v2exClaimAttempts bounds how often one run asks V2EX to pay the bonus.
	// The redeem endpoint answers 2xx even when it credits nothing, and a token
	// mismatch is answered with "请重新点击一次", so a single attempt can lose
	// the day over something a repeat fixes. Repeated claims are safe: the
	// bonus is once per mission day.
	v2exClaimAttempts = 3
)

// V2EXSite claims the V2EX daily login bonus.
//
// Flow (see https://www.v2ex.com/mission/daily):
//
//	GET /mission/daily            -> already claimed, or a once token
//	GET /mission/daily/redeem?once=<token>
//	GET /mission/daily            -> "每日登录奖励已领取" confirms success
type V2EXSite struct {
	mu      sync.Mutex // guards cookie and hc.Jar against the renewal loop
	baseURL string
	cookie  string
	timeout time.Duration
	hc      *http.Client
}

// NewV2EXSite builds a V2EX signer. cookie is the full Cookie header value,
// normally "A2=..."; accounts with 2FA enabled must include A2O as well.
//
// The cookie is loaded into a jar so everyday cookies V2EX sets while browsing
// (PB3_SESSION in particular) are carried into the claim request, as a browser
// would. A claim issued with a bare A2 has been observed to 302 without
// crediting, while the same account signed in via a browser works.
//
// PB3_SESSION is deliberately taken from the site, not from the config: V2EX
// issues it with a five-day expiry and only when the request does not already
// carry one, so a value copied from a browser shadows the fresh cookie and
// leaves the claim running on a session the site no longer hands out.
//
// V2EX_TAB must come from the config. Measured 2026-10-29: without that cookie
// the redeem answers "你的浏览器有一些奇奇怪怪的设置" and credits nothing,
// while the same request with A2, A2O and V2EX_TAB pays out.
func NewV2EXSite(cookie, baseURL string, timeout time.Duration) *V2EXSite {
	if baseURL == "" {
		baseURL = DefaultBaseURLV2EX
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	s := &V2EXSite{
		baseURL: trimBaseURL(baseURL),
		timeout: timeout,
		hc:      newHTTPClient(timeout),
	}
	s.setCookie(cookie)
	return s
}

// SetCookie replaces the session cookie, e.g. with the renewed value the
// previous process persisted.
func (s *V2EXSite) SetCookie(cookie string) { s.setCookie(cookie) }

// setCookie seeds a fresh jar with the given Cookie header. The jar is rebuilt
// from scratch so a renewed A2O never coexists with the expired host-only copy
// the old jar would still send.
func (s *V2EXSite) setCookie(cookie string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setCookieLocked(cookie)
}

func (s *V2EXSite) setCookieLocked(cookie string) {
	s.cookie = strings.TrimSpace(cookie)
	s.hc.Jar = nil
	if s.cookie == "" {
		return
	}
	if u, err := url.Parse(s.baseURL); err == nil {
		jar, _ := cookiejar.New(nil)
		jar.SetCookies(u, sessionCookies(s.cookie))
		s.hc.Jar = jar
	}
}

// sessionCookies parses the configured Cookie header and drops PB3_SESSION,
// which V2EX issues itself on the first response of a run.
func sessionCookies(header string) []*http.Cookie {
	cookies := parseCookieHeader(header)
	kept := cookies[:0]
	for _, c := range cookies {
		if strings.EqualFold(c.Name, "PB3_SESSION") {
			continue
		}
		kept = append(kept, c)
	}
	return kept
}

// parseCookieHeader turns a Cookie request header into cookies, stripping the
// surrounding quotes V2EX uses around its signed values.
func parseCookieHeader(header string) []*http.Cookie {
	var out []*http.Cookie
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		out = append(out, &http.Cookie{Name: name, Value: strings.Trim(strings.TrimSpace(value), `"`)})
	}
	return out
}

// Name implements Site.
func (s *V2EXSite) Name() string { return "V2EX" }

// SignIn implements Site. After a claim it also reads /balance once: the widget
// supplies the current coins, and the ledger row "YYYYMMDD 的每日登录奖励 N 铜币"
// supplies the reward the site actually paid today. The claim page only surfaces
// that reward in a flash message, so the ledger wins whenever both are present -
// it also lets an "already signed" run report what today's sign-in earned.
//
// A fresh claim is only a success when it can be seen landing: V2EX answers the
// redeem endpoint with 302 even when it credits nothing, so the optimistic
// "200 means success" shortcut would report a sign-in that never happened. The
// claim is therefore repeated a few times before the ledger is consulted, and
// the claim page is named in the failure detail when nothing explains it.
func (s *V2EXSite) SignIn(ctx context.Context) Result {
	out := s.claim(ctx)
	res, reward, confirmed := out.res, out.reward, out.confirmed
	if !res.OK() {
		return res
	}

	page, hasBalance := s.balancePage(ctx)
	todayReward := ""
	if hasBalance {
		todayReward = parseTodayLedgerReward(page, time.Now())
		if todayReward != "" {
			reward = todayReward
		}
	}

	switch {
	case res.Status == StatusSuccess && !confirmed && todayReward == "":
		detail := "签到未生效（签到页仍可领取，余额没有今天的奖励流水）"
		if out.hint != "" {
			detail += "；领取页：" + out.hint
		}
		res = failure(s.Name(), detail)
	case reward != "":
		res.Detail = withReward(res.Detail, reward)
	case res.Status == StatusSuccess:
		// Claimed, but neither the flash nor the ledger named an amount.
		res.Detail += "（奖励信息未识别）"
	}
	if hasBalance {
		if bal := parseCoinBalance(page); bal != "" {
			res.Detail = joinDetail(res.Detail, "余额 "+bal)
		}
	}
	return res
}

// claimOutcome is one run's claim evidence. hint names the claim page when it
// showed no usable confirmation, so an unexplained failure stays diagnosable.
type claimOutcome struct {
	res       Result
	reward    string
	confirmed bool
	hint      string
	// retry marks an attempt worth repeating: either V2EX answered the redeem
	// without confirming it, or it asked for the token to be sent again.
	retry bool
}

// claim runs the mission flow until an attempt is confirmed or conclusive.
func (s *V2EXSite) claim(ctx context.Context) claimOutcome {
	var out claimOutcome
	for attempt := 1; attempt <= v2exClaimAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				// The previous attempt may still have landed; the ledger is
				// the only judge, so hand its evidence back unchanged.
				return out
			case <-time.After(retryBase):
			}
		}
		out = s.signInOnce(ctx)
		if !out.retry {
			return out
		}
	}
	return out
}

// signInOnce performs the mission flow and returns the reward it could read
// from the claim pages (a flash message), if any, plus whether the claim was
// positively confirmed by those pages. The caller resolves the reward against
// the /balance ledger and decides the final status.
func (s *V2EXSite) signInOnce(ctx context.Context) claimOutcome {
	daily, finalURL, status, err := s.get(ctx, s.baseURL+"/mission/daily")
	if err != nil {
		return claimOutcome{res: failure(s.Name(), httpError(err))}
	}
	if isLoginRedirect(finalURL) || strings.Contains(daily, "You need to sign in") || strings.Contains(daily, "请先登录") {
		return claimOutcome{res: failure(s.Name(), "Cookie 已失效或未登录（需要 A2，2FA 账号还需 A2O）")}
	}
	// An expired A2O (the two-step verification session) lands here: A2 still
	// names the account, but V2EX refuses the mission page until the second
	// factor is passed again.
	if isTwoFactorRedirect(finalURL) || strings.Contains(daily, "两步验证") {
		return claimOutcome{res: failure(s.Name(),
			"两步验证未通过（A2O 已失效），请重新登录后更新 cookie（A2、A2O、V2EX_TAB 整串复制）")}
	}
	if status != http.StatusOK {
		if isChallengePage(daily) {
			return claimOutcome{res: failure(s.Name(), fmt.Sprintf(
				"V2EX 被 Cloudflare 人机验证拦截（签到页 HTTP %d），请求未到达站点；换出口 IP 或稍后重试，刷新 cookie 无效", status))}
		}
		return claimOutcome{res: failure(s.Name(), fmt.Sprintf("签到页返回 HTTP %d", status))}
	}

	// Before 08:00 UTC+8 the page still carries the previous mission day and,
	// when that day was already claimed, looks exactly like "today is done".
	// Claiming then would target the wrong day, and reporting it as a success
	// would mark the local day as finished - so wait for the window instead.
	if day := missionDay(daily); day != "" && day != time.Now().Format("20060102") {
		return claimOutcome{res: Result{
			Site:       s.Name(),
			Status:     StatusPending,
			Detail:     fmt.Sprintf("V2EX 当日奖励 08:00 后开放（当前任务日 %s）", day),
			At:         time.Now(),
			RetryAfter: nextV2EXWindow(time.Now()),
		}}
	}

	if strings.Contains(daily, "每日登录奖励已领取") {
		return claimOutcome{
			res: Result{
				Site:   s.Name(),
				Status: StatusAlready,
				Detail: "今日已签过",
				At:     time.Now(),
			},
			reward:    extractReward(daily),
			confirmed: true,
		}
	}

	m := onceRe.FindStringSubmatch(daily)
	if m == nil {
		return claimOutcome{res: failure(s.Name(), "未找到签到 token，页面结构可能已变化")}
	}

	redeemURL := fmt.Sprintf("%s/mission/daily/redeem?once=%s", s.baseURL, url.QueryEscape(m[1]))
	redeem, redeemURLFinal, redeemStatus, err := s.get(ctx, redeemURL)
	if err != nil {
		return claimOutcome{res: failure(s.Name(), httpError(err))}
	}
	if isLoginRedirect(redeemURLFinal) {
		return claimOutcome{res: failure(s.Name(), "领取时被要求登录（Cookie 已失效，请重新取 A2 与 A2O）")}
	}
	if isTwoFactorRedirect(redeemURLFinal) {
		return claimOutcome{res: failure(s.Name(),
			"领取时被要求两步验证（A2O 已失效），请重新登录后更新 cookie")}
	}
	if redeemStatus != http.StatusOK {
		if isChallengePage(redeem) {
			return claimOutcome{res: failure(s.Name(), fmt.Sprintf(
				"领取奖励被 Cloudflare 人机验证拦截（HTTP %d），请求未到达站点", redeemStatus))}
		}
		return claimOutcome{res: failure(s.Name(), fmt.Sprintf("领取奖励返回 HTTP %d", redeemStatus))}
	}
	// V2EX refuses a claim it reads as automated with a flash about the
	// browser. Measured 2026-10-29: the trigger is a missing V2EX_TAB cookie
	// (the site's own tab state), which hand-trimmed cookies lose; A2, A2O and
	// V2EX_TAB are the set that works. Repeating the claim cannot fix this.
	if strings.Contains(redeem, "奇奇怪怪的设置") {
		return claimOutcome{res: failure(s.Name(),
			"Cookie 不完整（V2EX 提示浏览器设置异常，领取需要 A2、A2O、V2EX_TAB，请整串复制）")}
	}
	// A stale token is reported with HTTP 200 plus "请重新点击一次", which is
	// V2EX telling us to repeat the claim with the token it now hands out.
	if strings.Contains(redeem, "请重新点击一次") {
		return claimOutcome{
			res:   failure(s.Name(), "token 已失效（请重新点击一次以领取每日登录奖励）"),
			hint:  claimPageDetail(redeem),
			retry: true,
		}
	}

	// The "已成功领取" hint only exists on the redeem response, so check both.
	again, _, _, againErr := s.get(ctx, s.baseURL+"/mission/daily")
	pages := []string{redeem}
	if againErr == nil {
		pages = append(pages, again)
	}
	for _, page := range pages {
		if strings.Contains(page, "每日登录奖励已领取") || rewardRe.MatchString(page) {
			return claimOutcome{
				res:       Result{Site: s.Name(), Status: StatusSuccess, Detail: "签到成功", At: time.Now()},
				reward:    extractReward(pages...),
				confirmed: true,
			}
		}
	}
	// The redeem endpoint answered 2xx but the pages show no confirmation. This
	// is what a no-op redeem looks like: repeat it, then let the ledger reject
	// the claim when today's reward is still missing. The page is logged with
	// its flash text so the reason survives even when the card stays short.
	hint := claimPageDetail(pages...)
	slog.Default().Warn("v2ex: claim not confirmed",
		"redeem_status", redeemStatus,
		"final_url", redactURLQuery(redeemURLFinal),
		"page", hint,
		"excerpt", textExcerpt(redeem, 240),
	)
	return claimOutcome{
		res:    Result{Site: s.Name(), Status: StatusSuccess, Detail: "签到成功", At: time.Now()},
		reward: extractReward(pages...),
		hint:   hint,
		retry:  true,
	}
}

// claimPageDetail names the page a claim ended on: the flash message when V2EX
// rendered one, otherwise its title. An empty string means no page carried
// either.
func claimPageDetail(pages ...string) string {
	for _, page := range pages {
		if flash := flashText(page); flash != "" {
			return fmt.Sprintf("提示「%s」", flash)
		}
	}
	for _, page := range pages {
		if m := titleRe.FindStringSubmatch(page); m != nil {
			if title := strings.TrimSpace(m[1]); title != "" {
				return fmt.Sprintf("标题「%s」", title)
			}
		}
	}
	return ""
}

// flashText reads the first flash message V2EX renders, e.g. "请重新点击一次
// 以领取每日登录奖励". It is plain text with tags stripped.
func flashText(page string) string {
	for _, m := range flashRe.FindAllStringSubmatch(page, -1) {
		if text := textExcerpt(m[1], 120); text != "" {
			return text
		}
	}
	return ""
}

// textExcerpt flattens html to plain text and returns at most limit runes,
// preferring the stretch around the daily-bonus wording.
func textExcerpt(page string, limit int) string {
	text := htmlTagRe.ReplaceAllString(htmlScriptRe.ReplaceAllString(page, " "), " ")
	text = strings.Join(strings.Fields(html.UnescapeString(text)), " ")
	if text == "" {
		return ""
	}
	if i := strings.Index(text, "每日登录奖励"); i > 0 {
		start := i - 40
		if start < 0 {
			start = 0
		}
		text = text[start:]
	}
	if limit <= 0 {
		return ""
	}
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

// get performs one GET with the session cookie, following redirects. It
// returns the body, the final URL (to detect a redirect to /signin) and the
// final status code.
func (s *V2EXSite) get(ctx context.Context, rawURL string) (body, finalURL string, status int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp, err := doWithRetry(ctx, s.hc, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", browserUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
		req.Header.Set("Referer", s.baseURL+"/mission/daily")
		// Sec-Fetch-* and sec-ch-ua are deliberately absent. They made the
		// request look like a browser to V2EX itself, but since 2026-11-09
		// Cloudflare's bot rules in front of V2EX challenge exactly this
		// combination (Go's TLS fingerprint plus browser hint headers) with a
		// 403 before the request reaches the site. The plain navigation header
		// set below is accepted; the claim's real requirements are the cookies
		// (A2, A2O, V2EX_TAB).
		req.Header.Set("Upgrade-Insecure-Requests", "1")
		// The jar already carries the configured cookies once seeded; fall back
		// to the raw header only when it could not be built.
		if s.hc.Jar == nil && s.cookie != "" {
			req.Header.Set("Cookie", s.cookie)
		}
		return req, nil
	})
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", resp.Request.URL.String(), resp.StatusCode, err
	}
	return string(b), resp.Request.URL.String(), resp.StatusCode, nil
}

// RefreshSession renews the sliding session cookies. V2EX answers an
// authenticated homepage visit with fresh A2O (30 days) and V2EX_TAB (14 days)
// values, but the daily-bonus pages do not, so a service that only opens
// /mission/daily watches A2O die and then bounces every request to /2fa.
//
// The request carries the cookie explicitly instead of going through the jar:
// renewal replaces the whole session cookie, and merging values from a jar
// that already holds host-only copies of the same names is how duplicate A2O
// headers appear. The merged header is returned and kept for later requests.
func (s *V2EXSite) RefreshSession(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cookie == "" {
		return "", fmt.Errorf("v2ex: no cookie configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", s.baseURL+"/")
	req.Header.Set("Cookie", s.cookie)

	client := &http.Client{
		Timeout: s.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New(httpError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("v2ex: read homepage: %w", err)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		path := loc
		if u, perr := url.Parse(loc); perr == nil {
			path = u.Path
		}
		switch {
		case strings.HasPrefix(path, "/2fa"):
			return "", fmt.Errorf("V2EX 会话需要重新过两步验证（A2O 已过期），请重新登录后更新 cookie")
		case strings.HasPrefix(path, "/signin"):
			return "", fmt.Errorf("V2EX 登录已过期，请重新登录后更新 cookie")
		}
		return "", fmt.Errorf("V2EX 首页重定向到 %s", path)
	}
	if resp.StatusCode != http.StatusOK {
		if isChallengePage(string(body)) {
			return "", fmt.Errorf("V2EX 被 Cloudflare 人机验证拦截（HTTP %d）", resp.StatusCode)
		}
		return "", fmt.Errorf("V2EX 首页返回 HTTP %d", resp.StatusCode)
	}

	merged := mergeSessionCookies(s.cookie, resp.Cookies())
	s.setCookieLocked(merged)
	return s.cookie, nil
}

// renewCookieNames maps the lowercase cookie names V2EX refreshes on an
// authenticated visit to their canonical spelling. A2 is included because the
// site sometimes renews it too; it is not part of every response.
var renewCookieNames = map[string]string{
	"a2":       "A2",
	"a2o":      "A2O",
	"v2ex_tab": "V2EX_TAB",
}

// mergeSessionCookies replaces the renewable cookies in header with the values
// V2EX just sent, keeping every other cookie and the original order. A cookie
// that is renewed but not already present is appended.
func mergeSessionCookies(header string, updates []*http.Cookie) string {
	renewed := make(map[string]string, len(updates))
	for _, c := range updates {
		if canonical, ok := renewCookieNames[strings.ToLower(c.Name)]; ok && c.Value != "" {
			renewed[canonical] = c.Value
		}
	}
	parts := make([]string, 0, len(updates)+4)
	seen := make(map[string]bool, len(renewed))
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, _, ok := strings.Cut(part, "=")
		if !ok {
			parts = append(parts, part)
			continue
		}
		if canonical, ok := renewCookieNames[strings.ToLower(strings.TrimSpace(name))]; ok {
			if value, ok := renewed[canonical]; ok {
				parts = append(parts, canonical+"="+value)
				seen[canonical] = true
				continue
			}
		}
		parts = append(parts, part)
	}
	for _, canonical := range []string{"A2", "A2O", "V2EX_TAB"} {
		if value, ok := renewed[canonical]; ok && !seen[canonical] {
			parts = append(parts, canonical+"="+value)
		}
	}
	return strings.Join(parts, "; ")
}

// balancePage fetches /balance, which carries both the current coins widget and
// the reward ledger. It is best-effort: any failure just omits those lines from
// the card.
func (s *V2EXSite) balancePage(ctx context.Context) (string, bool) {
	body, _, status, err := s.get(ctx, s.baseURL+"/balance")
	if err != nil || status != http.StatusOK {
		return "", false
	}
	return body, true
}

// parseTodayLedgerReward extracts "获得 8 铜币" from the daily-bonus row of the
// /balance ledger dated today, or "" when there is none. The ledger is newest
// first, but the date is checked explicitly so a previous day's reward is never
// reported as today's. now is interpreted in its own location, which is the
// container's TZ (Asia/Shanghai).
func parseTodayLedgerReward(html string, now time.Time) string {
	day := now.Format("20060102")
	for _, m := range ledgerRewardRe.FindAllStringSubmatch(html, -1) {
		if m[1] == day {
			return fmt.Sprintf("获得 %s %s", m[2], m[3])
		}
	}
	return ""
}

// missionDay returns the mission day key V2EX stamps into the daily page, e.g.
// "20261009" from "v2ex:member:123456:20261009". It returns "" when the page
// carries no key, in which case the caller keeps the previous behaviour.
func missionDay(html string) string {
	if m := missionDayRe.FindStringSubmatch(html); m != nil {
		return m[1]
	}
	return ""
}

// nextV2EXWindow returns when the current mission day may be claimed: 08:01
// local on the same day, or a short backoff when that window has already
// passed (V2EX rolls the day over late often enough to be worth another try).
func nextV2EXWindow(now time.Time) time.Time {
	w := time.Date(now.Year(), now.Month(), now.Day(), v2exWindowHour, 1, 0, 0, now.Location())
	if w.After(now) {
		return w
	}
	return now.Add(v2exRetryInterval)
}

// parseCoinBalance extracts "29 银币 69 铜币" from the balance widget.
func parseCoinBalance(html string) string {
	idx := strings.Index(html, `id="money"`)
	if idx < 0 {
		return ""
	}
	block := html[idx:]
	if end := strings.Index(block, "</div>"); end >= 0 {
		block = block[:end]
	}

	amounts := make(map[string]string)
	for _, m := range coinImgRe.FindAllStringSubmatch(block, -1) {
		if _, seen := amounts[m[2]]; !seen {
			amounts[m[2]] = m[1]
		}
	}

	parts := make([]string, 0, 3)
	for _, coin := range []struct{ alt, name string }{{"G", "金币"}, {"S", "银币"}, {"B", "铜币"}} {
		if v, ok := amounts[coin.alt]; ok {
			parts = append(parts, v+" "+coin.name)
		}
	}
	return strings.Join(parts, " ")
}

// joinDetail appends detail b to a with a separator, skipping empty parts.
func joinDetail(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "，" + b
	}
}

// redactURLQuery drops query and fragment so a one-time claim token is never
// written to logs.
func redactURLQuery(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<redacted>"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func isLoginRedirect(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.HasPrefix(u.Path, "/signin")
}

// isTwoFactorRedirect reports whether the request landed on V2EX's two-step
// verification page. V2EX sends a session whose A2O cookie has expired there
// while A2 still identifies the account, so this is not a cookie syntax error
// but a second factor that must be passed again.
func isTwoFactorRedirect(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.HasPrefix(u.Path, "/2fa")
}

// isChallengePage reports whether body is Cloudflare's challenge interstitial,
// which V2EX's edge serves before the request reaches the site. Its title and
// challenge script are stable markers; looking at the page is enough because
// get() does not hand back response headers.
func isChallengePage(body string) bool {
	return strings.Contains(body, "<title>Just a moment...</title>") ||
		strings.Contains(body, "Attention Required! | Cloudflare") ||
		strings.Contains(body, "window._cf_chl_opt")
}

// withReward renders detail with the reward as a parenthesised suffix, e.g.
// "签到成功（获得 8 铜币）". An empty reward leaves the detail untouched.
func withReward(prefix, reward string) string {
	if reward == "" {
		return prefix
	}
	return fmt.Sprintf("%s（%s）", prefix, reward)
}

func extractReward(pages ...string) string {
	for _, p := range pages {
		if m := rewardRe.FindStringSubmatch(p); m != nil {
			return fmt.Sprintf("获得 %s %s", m[1], m[2])
		}
	}
	for _, p := range pages {
		if m := anyRewardRe.FindStringSubmatch(p); m != nil {
			return fmt.Sprintf("获得 %s %s", m[1], m[2])
		}
	}
	return ""
}
