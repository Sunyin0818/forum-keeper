package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/checkin"
	"github.com/Sunyin0818/forum-keeper/internal/config"
	"github.com/Sunyin0818/forum-keeper/internal/feishu"
	"github.com/Sunyin0818/forum-keeper/internal/libra"
	"github.com/Sunyin0818/forum-keeper/internal/ptsite"
	"github.com/Sunyin0818/forum-keeper/internal/store"
	"github.com/Sunyin0818/forum-keeper/internal/v2ex"
)

// --- test doubles ----------------------------------------------------------

func nopLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func baseConfig() *config.Config {
	cfg := config.Default()
	cfg.V2EX.Token = "test-token"
	cfg.V2EX.APIBaseURL = "https://example.invalid/api/v2"
	return &cfg
}

type fakeFetcher struct {
	pages   map[int][]v2ex.Notification
	topics  map[int]*v2ex.Topic
	deleted []int
	calls   []int
	err     error
}

func (f *fakeFetcher) Notifications(_ context.Context, page int) ([]v2ex.Notification, error) {
	f.calls = append(f.calls, page)
	if f.err != nil {
		return nil, f.err
	}
	return f.pages[page], nil
}

func (f *fakeFetcher) Topic(_ context.Context, id int) (*v2ex.Topic, error) {
	if t, ok := f.topics[id]; ok {
		return t, nil
	}
	return nil, errors.New("topic not found")
}

func (f *fakeFetcher) DeleteNotification(_ context.Context, id int) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeFetcher) Member(context.Context) (*v2ex.Member, error) {
	return &v2ex.Member{ID: 1, Username: "me"}, nil
}

type fakeState struct {
	seen    map[int]bool
	markErr error
	startup time.Time
	checkin time.Time
}

func newFakeState() *fakeState { return &fakeState{seen: map[int]bool{}} }

func (s *fakeState) LastStartup() (time.Time, error) { return s.startup, nil }

func (s *fakeState) SetStartup(at time.Time) error {
	s.startup = at
	return nil
}

func (s *fakeState) LastCheckin() (time.Time, error) { return s.checkin, nil }

func (s *fakeState) SetCheckin(at time.Time) error {
	s.checkin = at
	return nil
}

func (s *fakeState) FilterNew(ids []int) ([]int, error) {
	var out []int
	for _, id := range ids {
		if !s.seen[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *fakeState) Mark(ids []int) error {
	if s.markErr != nil {
		return s.markErr
	}
	for _, id := range ids {
		s.seen[id] = true
	}
	return nil
}

func (s *fakeState) Count() (int, error) { return len(s.seen), nil }

type fakeNotifier struct {
	batches            [][]int
	alerts             []string
	startups           [][]string
	checkins           [][]feishu.CheckinEntry
	groups             []string
	siteMessages       [][]feishu.SiteMessage
	libraBatches       [][]libra.Notification
	libraNotify        chan []libra.Notification
	libraFollowBatches [][]libra.FollowItem
	libraFollowNotify  chan []libra.FollowItem
	err                error

	// checkinCalls counts every Checkin attempt, including rejected ones.
	checkinCalls int
	// checkinFail rejects the first N attempts before succeeding.
	checkinFail int
}

func (n *fakeNotifier) Notify(_ context.Context, items []v2ex.Notification) error {
	if n.err != nil {
		return n.err
	}
	ids := make([]int, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	n.batches = append(n.batches, ids)
	return nil
}

func (n *fakeNotifier) Alert(_ context.Context, text string) error {
	n.alerts = append(n.alerts, text)
	return nil
}

func (n *fakeNotifier) Startup(_ context.Context, lines []string) error {
	if n.err != nil {
		return n.err
	}
	n.startups = append(n.startups, lines)
	return nil
}

func (n *fakeNotifier) Checkin(ctx context.Context, entries []feishu.CheckinEntry) error {
	return n.CheckinGroup(ctx, "default", entries)
}

func (n *fakeNotifier) CheckinGroup(_ context.Context, group string, entries []feishu.CheckinEntry) error {
	n.checkinCalls++
	if n.err != nil {
		return n.err
	}
	if n.checkinCalls <= n.checkinFail {
		return errors.New("check-in card rejected")
	}
	n.groups = append(n.groups, group)
	n.checkins = append(n.checkins, entries)
	return nil
}

func (n *fakeNotifier) SiteMessages(_ context.Context, messages []feishu.SiteMessage) error {
	if n.err != nil {
		return n.err
	}
	n.siteMessages = append(n.siteMessages, messages)
	return nil
}

func (n *fakeNotifier) LibraNotify(_ context.Context, items []libra.Notification, _ string) error {
	if n.err != nil {
		return n.err
	}
	n.libraBatches = append(n.libraBatches, items)
	if n.libraNotify != nil {
		select {
		case n.libraNotify <- items:
		default:
		}
	}
	return nil
}

func (n *fakeNotifier) LibraFollowNotify(_ context.Context, items []libra.FollowItem, _ string) error {
	if n.err != nil {
		return n.err
	}
	n.libraFollowBatches = append(n.libraFollowBatches, items)
	if n.libraFollowNotify != nil {
		select {
		case n.libraFollowNotify <- items:
		default:
		}
	}
	return nil
}

// --- helpers ---------------------------------------------------------------

func notifs(ids ...int) []v2ex.Notification {
	out := make([]v2ex.Notification, 0, len(ids))
	for _, id := range ids {
		out = append(out, v2ex.Notification{
			ID:     id,
			Text:   "回复了你的主题",
			Member: v2ex.Member{Username: "alice"},
		})
	}
	return out
}

func fullPage(start, n int) []v2ex.Notification {
	ids := make([]int, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, start+i)
	}
	return notifs(ids...)
}

// --- tests -----------------------------------------------------------------

func TestOpenStateDryRunIsSideEffectFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.db")

	s, err := openState(path, true)
	if err != nil {
		t.Fatalf("openState(dry-run): %v", err)
	}
	if err := s.(interface{ Close() error }).Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("dry-run created state directory: %v", err)
	}

	s2, err := openState(path, false)
	if err != nil {
		t.Fatalf("openState(normal): %v", err)
	}
	if err := s2.(interface{ Close() error }).Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("normal run should create the database: %v", err)
	}
}

func TestFirstRunRecordsWithoutPushing(t *testing.T) {
	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: notifs(1, 2)}}
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, st, n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 0 {
		t.Fatalf("pushes = %d, want 0", got)
	}
	if len(n.batches) != 0 {
		t.Fatalf("unexpected pushes: %v", n.batches)
	}
	if len(st.seen) != 2 {
		t.Fatalf("expected 2 recorded ids, got %v", st.seen)
	}
}

func TestFirstRunPushMode(t *testing.T) {
	cfg := baseConfig()
	cfg.Reminders.FirstRun = config.FirstRunPush

	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: notifs(1, 2)}}
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, f, newFakeState(), n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 2 || len(n.batches) != 1 || n.batches[0][0] != 1 || n.batches[0][1] != 2 {
		t.Fatalf("unexpected result: pushes=%d batches=%v", got, n.batches)
	}
}

func TestPushesOnlyNewNotifications(t *testing.T) {
	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: notifs(2, 1)}}
	st := newFakeState()
	st.seen[1] = true
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, st, n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 1 || len(n.batches) != 1 || n.batches[0][0] != 2 {
		t.Fatalf("unexpected result: pushes=%d batches=%v", got, n.batches)
	}
}

func TestPushFailureDoesNotMarkSeen(t *testing.T) {
	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: notifs(1)}}
	st := newFakeState()
	st.seen[999] = true // a previous run already happened
	n := &fakeNotifier{err: errors.New("webhook down")}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, st, n)

	if _, err := a.PollOnce(context.Background()); err == nil {
		t.Fatal("expected push error")
	}
	if st.seen[1] {
		t.Fatal("state must not record the notification after a failed push")
	}

	// Recover: the notification must be retried, not lost.
	n.err = nil
	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 1 {
		t.Fatalf("expected retry to push 1, got %d", got)
	}
}

func TestFilterTypesPushesMatchingButMarksAll(t *testing.T) {
	cfg := baseConfig()
	cfg.Reminders.FilterTypes = []string{"mention"}

	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: {
		{ID: 1, Text: "回复了你的主题"},
		{ID: 2, Text: "在回复中提到了你"},
		{ID: 3, Text: "感谢了你的主题"},
	}}}
	st := newFakeState()
	st.seen[999] = true // a previous run already happened
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, f, st, n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 1 || len(n.batches) != 1 || n.batches[0][0] != 2 {
		t.Fatalf("unexpected result: pushes=%d batches=%v", got, n.batches)
	}
	for _, id := range []int{1, 2, 3} {
		if !st.seen[id] {
			t.Fatalf("id %d should be marked seen, got %v", id, st.seen)
		}
	}
}

func TestMarkReadDeletesPushedNotifications(t *testing.T) {
	cfg := baseConfig()
	cfg.Reminders.MarkRead = true

	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: notifs(1, 2)}}
	st := newFakeState()
	st.seen[999] = true // a previous run already happened
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, f, st, n)

	if _, err := a.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(f.deleted) != 2 {
		t.Fatalf("expected 2 deletes, got %v", f.deleted)
	}
}

func TestPaginationStopsWhenPageFullyKnown(t *testing.T) {
	f := &fakeFetcher{pages: map[int][]v2ex.Notification{
		1: fullPage(100, notificationsPageSize),
		2: fullPage(200, notificationsPageSize),
	}}
	st := newFakeState()
	for _, it := range f.pages[1] {
		st.seen[it.ID] = true
	}
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, st, n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 0 {
		t.Fatalf("pushes = %d, want 0", got)
	}
	if len(f.calls) != 1 || f.calls[0] != 1 {
		t.Fatalf("expected only page 1 to be fetched, got %v", f.calls)
	}
}

func TestPaginationRespectsMaxPages(t *testing.T) {
	cfg := baseConfig()
	cfg.Reminders.MaxPages = 2
	cfg.Reminders.FirstRun = config.FirstRunPush

	f := &fakeFetcher{pages: map[int][]v2ex.Notification{
		1: fullPage(100, notificationsPageSize),
		2: fullPage(200, notificationsPageSize),
		3: fullPage(300, notificationsPageSize),
	}}
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, f, newFakeState(), n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 2*notificationsPageSize {
		t.Fatalf("pushes = %d, want %d", got, 2*notificationsPageSize)
	}
	if len(f.calls) != 2 {
		t.Fatalf("expected 2 page fetches, got %v", f.calls)
	}
}

func TestDryRunNeitherPushesNorMarks(t *testing.T) {
	cfg := baseConfig()
	cfg.Reminders.FirstRun = config.FirstRunPush

	f := &fakeFetcher{pages: map[int][]v2ex.Notification{1: notifs(1, 2)}}
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), true, f, st, n)

	got, err := a.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got != 2 {
		t.Fatalf("dry-run should report 2, got %d", got)
	}
	if len(n.batches) != 0 || len(st.seen) != 0 {
		t.Fatalf("dry-run mutated state: batches=%v seen=%v", n.batches, st.seen)
	}
}

func TestAlertsAfterRepeatedFailures(t *testing.T) {
	f := &fakeFetcher{err: errors.New("proxy unreachable")}
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, newFakeState(), n)
	ctx := context.Background()

	for i := 0; i < alertThreshold; i++ {
		a.pollAndLog(ctx)
	}
	if len(n.alerts) != 1 {
		t.Fatalf("expected exactly 1 alert, got %d (%v)", len(n.alerts), n.alerts)
	}

	// Further failures within the throttle window must not spam.
	a.pollAndLog(ctx)
	if len(n.alerts) != 1 {
		t.Fatalf("expected alert throttling, got %d alerts", len(n.alerts))
	}
}

// --- startup message -------------------------------------------------------

func TestNotifyStartupSendsCard(t *testing.T) {
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetVersion("1.2.3")

	if err := a.NotifyStartup(context.Background(), false); err != nil {
		t.Fatalf("NotifyStartup: %v", err)
	}
	if len(n.startups) != 1 {
		t.Fatalf("expected 1 startup message, got %d", len(n.startups))
	}
	lines := strings.Join(n.startups[0], "\n")
	for _, want := range []string{"1.2.3", "轮询间隔", "首轮策略", "状态文件"} {
		if !strings.Contains(lines, want) {
			t.Errorf("startup message missing %q:\n%s", want, lines)
		}
	}
	if st.startup.IsZero() {
		t.Fatal("startup time was not recorded")
	}
}

func TestNotifyStartupRespectsCooldown(t *testing.T) {
	st := newFakeState()
	st.startup = time.Now().Add(-time.Minute) // a restart loop, not a real start
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)

	if err := a.NotifyStartup(context.Background(), false); err != nil {
		t.Fatalf("NotifyStartup: %v", err)
	}
	if len(n.startups) != 0 {
		t.Fatalf("cooldown must suppress the message, got %d", len(n.startups))
	}
}

func TestNotifyStartupForceBypassesCooldownAndToggle(t *testing.T) {
	cfg := baseConfig()
	cfg.Notify.Startup = false

	st := newFakeState()
	st.startup = time.Now()
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, n)

	if err := a.NotifyStartup(context.Background(), true); err != nil {
		t.Fatalf("NotifyStartup(force): %v", err)
	}
	if len(n.startups) != 1 {
		t.Fatalf("force must send regardless, got %d", len(n.startups))
	}
}

func TestNotifyStartupDisabled(t *testing.T) {
	cfg := baseConfig()
	cfg.Notify.Startup = false

	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, newFakeState(), n)

	if err := a.NotifyStartup(context.Background(), false); err != nil {
		t.Fatalf("NotifyStartup: %v", err)
	}
	if len(n.startups) != 0 {
		t.Fatalf("NOTIFY_STARTUP=false must not send, got %d", len(n.startups))
	}
}

func TestNotifyStartupDryRunSendsNothing(t *testing.T) {
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), true, &fakeFetcher{}, st, n)

	if err := a.NotifyStartup(context.Background(), false); err != nil {
		t.Fatalf("NotifyStartup: %v", err)
	}
	if len(n.startups) != 0 {
		t.Fatalf("dry-run must not send, got %d", len(n.startups))
	}
	if !st.startup.IsZero() {
		t.Fatal("dry-run must not record a startup time")
	}
}

func TestStartupLinesDoNotLeakProxyCredentials(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://alice:s3cret@proxy.internal:7897")

	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, newFakeState(), &fakeNotifier{})
	lines := strings.Join(a.startupLines(-1), "\n")

	for _, secret := range []string{"alice", "s3cret", "proxy.internal"} {
		if strings.Contains(lines, secret) {
			t.Fatalf("startup message leaked %q:\n%s", secret, lines)
		}
	}
	if !strings.Contains(lines, "V2EX 代理: 已设置") {
		t.Fatalf("proxy should be reported as configured:\n%s", lines)
	}
	// Report which variable supplied it - the name is useful, the value is not.
	if !strings.Contains(lines, "HTTPS_PROXY") {
		t.Fatalf("proxy label should name the variable:\n%s", lines)
	}
}

// --- daily check-in --------------------------------------------------------

type fakeSite struct {
	name   string
	result checkin.Result
	calls  int
}

// shrinkCheckinCardRetry removes the real retry delays so tests stay fast.
func shrinkCheckinCardRetry(t *testing.T) {
	t.Helper()
	oldAttempts, oldBase := checkinCardAttempts, checkinCardRetryBase
	checkinCardAttempts, checkinCardRetryBase = 3, time.Millisecond
	t.Cleanup(func() { checkinCardAttempts, checkinCardRetryBase = oldAttempts, oldBase })
}

func (s *fakeSite) Name() string { return s.name }

func (s *fakeSite) SignIn(context.Context) checkin.Result {
	s.calls++
	res := s.result
	res.Site = s.name
	res.At = time.Now()
	return res
}

func TestRunCheckinsReportsEverySite(t *testing.T) {
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)

	v2 := &fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusSuccess, Detail: "获得 18 铜币"}}
	libra := &fakeSite{name: "2libra", result: checkin.Result{Status: checkin.StatusFailed, Detail: "Cookie 已失效"}}
	a.SetCheckinSites([]checkin.Site{v2, libra})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if v2.calls != 1 || libra.calls != 1 {
		t.Fatalf("each site must run once: v2=%d libra=%d", v2.calls, libra.calls)
	}
	if len(n.checkins) != 1 {
		t.Fatalf("expected one check-in card, got %d", len(n.checkins))
	}
	entries := n.checkins[0]
	if len(entries) != 2 || entries[0].Site != "V2EX" || entries[1].Site != "2libra" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if !entries[0].OK || entries[1].OK {
		t.Fatalf("OK flags wrong: %+v", entries)
	}
	if st.checkin.IsZero() {
		t.Fatal("check-in time should be recorded after a successful send")
	}
}

func TestRunCheckinsRecordsNothingWhenCardFails(t *testing.T) {
	shrinkCheckinCardRetry(t)

	st := newFakeState()
	n := &fakeNotifier{err: errors.New("webhook down")}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetCheckinSites([]checkin.Site{&fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusSuccess}}})

	if err := a.RunCheckins(context.Background()); err == nil {
		t.Fatal("expected a send error")
	}
	if n.checkinCalls != checkinCardAttempts {
		t.Fatalf("every attempt should be made, calls=%d want=%d", n.checkinCalls, checkinCardAttempts)
	}
	if !st.checkin.IsZero() {
		t.Fatal("a failed card must not be recorded as done")
	}
}

// A rejected card must be retried without signing in again: the sign-in already
// happened, and a second card describing "already signed in" is misleading.
func TestRunCheckinsRetriesCardWithoutResigning(t *testing.T) {
	shrinkCheckinCardRetry(t)

	st := newFakeState()
	n := &fakeNotifier{checkinFail: 1}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)
	s := &fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusSuccess}}
	a.SetCheckinSites([]checkin.Site{s})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if s.calls != 1 {
		t.Fatalf("the site must sign in exactly once, calls=%d", s.calls)
	}
	if n.checkinCalls != 2 {
		t.Fatalf("expected one retry, calls=%d", n.checkinCalls)
	}
	if len(n.checkins) != 1 {
		t.Fatalf("expected one delivered card, got %d", len(n.checkins))
	}
	if st.checkin.IsZero() {
		t.Fatal("check-in time should be recorded after the retry succeeds")
	}
}

func TestRunCheckinsNoSitesIsNoop(t *testing.T) {
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if len(n.checkins) != 0 || !st.checkin.IsZero() {
		t.Fatalf("no sites should do nothing: checkins=%d recorded=%v", len(n.checkins), st.checkin)
	}
}

func TestCheckinOnStartIsGuardedPerDay(t *testing.T) {
	cfg := baseConfig()
	cfg.Checkin.OnStart = true
	cfg.Checkin.Timezone = "UTC"

	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, n)
	s := &fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusSuccess}}
	a.SetCheckinSites([]checkin.Site{s})

	a.maybeCheckinOnStart(context.Background())
	if s.calls != 1 {
		t.Fatalf("first start should run the check-in, calls=%d", s.calls)
	}

	// A restart later the same day must not sign in (or notify) again.
	a.maybeCheckinOnStart(context.Background())
	if s.calls != 1 {
		t.Fatalf("same-day restart re-ran the check-in, calls=%d", s.calls)
	}
	if len(n.checkins) != 1 {
		t.Fatalf("expected exactly one card, got %d", len(n.checkins))
	}
}

func TestCheckinOnStartSkippedYesterdayRuns(t *testing.T) {
	cfg := baseConfig()
	cfg.Checkin.OnStart = true
	cfg.Checkin.Timezone = "UTC"

	st := newFakeState()
	st.checkin = time.Now().UTC().Add(-25 * time.Hour)
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, n)
	s := &fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusAlready}}
	a.SetCheckinSites([]checkin.Site{s})

	a.maybeCheckinOnStart(context.Background())
	if s.calls != 1 {
		t.Fatalf("yesterday's run must not block today, calls=%d", s.calls)
	}
}

func TestCheckinOnStartDisabled(t *testing.T) {
	cfg := baseConfig()
	cfg.Checkin.OnStart = false

	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, newFakeState(), n)
	s := &fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusSuccess}}
	a.SetCheckinSites([]checkin.Site{s})

	a.maybeCheckinOnStart(context.Background())
	if s.calls != 0 {
		t.Fatalf("CHECKIN_ON_START=false must not run, calls=%d", s.calls)
	}
}

func TestRemindersDisabledStartupLines(t *testing.T) {
	cfg := baseConfig()
	cfg.V2EX.Token = ""

	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, newFakeState(), &fakeNotifier{})
	if a.RemindersEnabled() {
		t.Fatal("RemindersEnabled should be false without V2EX_TOKEN")
	}

	lines := strings.Join(a.startupLines(-1), "\n")
	if !strings.Contains(lines, "提醒: 未启用") {
		t.Fatalf("startup lines should say reminders are off:\n%s", lines)
	}
	if strings.Contains(lines, "轮询间隔") {
		t.Fatalf("reminder tuning should be hidden when disabled:\n%s", lines)
	}
}

func TestBuildCheckinSitesHonoursCredentials(t *testing.T) {
	none := buildCheckinSites(&config.Config{})
	if len(none) != 0 {
		t.Fatalf("no credentials should yield no sites, got %d", len(none))
	}

	v2only := buildCheckinSites(&config.Config{V2EX: config.V2EXConfig{Cookie: "A2=x"}})
	if len(v2only) != 1 {
		t.Fatalf("expected 1 site, got %d", len(v2only))
	}

	// The 2libra site comes from the OAuth token (SetLibraClient), never from
	// the configuration: no credential here may add one.
	withLibraCreds := buildCheckinSites(&config.Config{
		V2EX:  config.V2EXConfig{Cookie: "A2=x"},
		Libra: config.LibraConfig{ClientID: "cid", RedirectURI: "http://127.0.0.1:8973/callback"},
	})
	if len(withLibraCreds) != 1 {
		t.Fatalf("expected 1 site from config alone, got %d", len(withLibraCreds))
	}
}

// A pending site (V2EX before its 08:00 UTC+8 window) must not produce a card or
// be recorded as done; the run is repeated at the window instead.
func TestRunCheckinsDefersPendingSite(t *testing.T) {
	st := newFakeState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)
	retry := time.Now().Add(2 * time.Hour)
	s := &fakeSite{name: "V2EX", result: checkin.Result{
		Status:     checkin.StatusPending,
		Detail:     "V2EX 当日奖励 08:00 后开放",
		RetryAfter: retry,
	}}
	a.SetCheckinSites([]checkin.Site{s})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if len(n.checkins) != 0 {
		t.Fatalf("a pending run must not send a card, got %d", len(n.checkins))
	}
	if !st.checkin.IsZero() {
		t.Fatal("a pending run must not be recorded as done")
	}
	if !a.retryAt.Equal(retry) {
		t.Fatalf("retryAt = %v, want %v", a.retryAt, retry)
	}
}

func TestPendingRetryPicksEarliestWindow(t *testing.T) {
	early := time.Now().Add(time.Hour)
	late := time.Now().Add(3 * time.Hour)

	got := pendingRetry([]checkin.Result{
		{Status: checkin.StatusSuccess},
		{Status: checkin.StatusPending, RetryAfter: late},
		{Status: checkin.StatusPending, RetryAfter: early},
	})
	if !got.Equal(early) {
		t.Fatalf("pendingRetry = %v, want %v", got, early)
	}
	if got := pendingRetry([]checkin.Result{{Status: checkin.StatusAlready}}); !got.IsZero() {
		t.Fatalf("pendingRetry = %v, want zero when nothing is pending", got)
	}
}

type fakePTState struct {
	*fakeState
	*ptsite.MemoryState
}

func newFakePTState() *fakePTState {
	return &fakePTState{fakeState: newFakeState(), MemoryState: ptsite.NewMemoryState()}
}

func TestRunCheckinsWithPTSite(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body>今日已签到</body></html>`)
	}))
	defer srv.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{
		Name: "HDSky", URL: srv.URL, Cookie: "session=x",
	}, nopLogger(), false)
	if err != nil {
		t.Fatalf("NewSite: %v", err)
	}
	site.SetVerifyDelay(0)

	cfg := baseConfig()
	cfg.PT.Retries = 0
	cfg.PT.Concurrency = 1
	st := newFakePTState()
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetPTSites([]*ptsite.Site{site})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if len(n.checkins) != 1 || len(n.checkins[0]) != 1 {
		t.Fatalf("cards = %+v", n.checkins)
	}
	entry := n.checkins[0][0]
	if entry.Site != "HDSky" || !entry.OK || entry.Status != string(checkin.StatusAlready) {
		t.Fatalf("entry = %+v", entry)
	}
	if !a.checkedInToday() {
		t.Fatal("successful site should be done for today")
	}

	// A manual re-run still lists the site even though it is already terminal.
	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("second RunCheckins: %v", err)
	}
	if len(n.checkins) != 2 || len(n.checkins[1]) != 1 || n.checkins[1][0].Site != "HDSky" {
		t.Fatalf("second card = %+v", n.checkins)
	}
}

func TestPollPTMessagesFirstRunAndDedupe(t *testing.T) {
	unread := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/index.php":
			fmt.Fprintf(w, `<html><body><a href="messages.php">消息 (%d)</a></body></html>`, unread)
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmailbox":
			fmt.Fprint(w, `<html><body><table>`)
			for i := 1; i <= unread; i++ {
				fmt.Fprintf(w, `<tr><td><img class="unreadpm" alt="Unread"></td><td><a href="messages.php?action=viewmessage&id=%d">Msg %d</a></td><td>2026-10-23 09:00:00</td></tr>`, i, i)
			}
			fmt.Fprint(w, `</table></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{
		Name: "HDSky", URL: srv.URL, Cookie: "session=x",
		Signin:   ptsite.SigninConfig{Mode: "off"},
		Messages: ptsite.MessagesConfig{Mode: "list"},
	}, nopLogger(), false)
	if err != nil {
		t.Fatalf("NewSite: %v", err)
	}

	cfg := baseConfig()
	st := newFakePTState()
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetPTSites([]*ptsite.Site{site})

	// The first poll records the existing unread message without pushing it.
	if err := a.pollPTMessages(context.Background()); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if len(n.siteMessages) != 0 {
		t.Fatalf("first run pushed %+v", n.siteMessages)
	}

	// A new message arrives and is pushed once.
	unread = 2
	if err := a.pollPTMessages(context.Background()); err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if len(n.siteMessages) != 1 || len(n.siteMessages[0]) != 1 || n.siteMessages[0][0].Title != "Msg 2" {
		t.Fatalf("site messages = %+v", n.siteMessages)
	}
	if err := a.pollPTMessages(context.Background()); err != nil {
		t.Fatalf("third poll: %v", err)
	}
	if len(n.siteMessages) != 1 {
		t.Fatalf("duplicate push: %+v", n.siteMessages)
	}
}

func TestLegacyPendingDoesNotMarkDayDoneWhenPTSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body>今日已签到</body></html>`)
	}))
	defer srv.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{Name: "HDSky", URL: srv.URL, Cookie: "session=x"}, nopLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	site.SetVerifyDelay(0)

	st := newFakePTState()
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetCheckinSites([]checkin.Site{&fakeSite{
		name: "V2EX",
		result: checkin.Result{
			Status:     checkin.StatusPending,
			Detail:     "08:00 后开放",
			RetryAfter: time.Now().Add(time.Hour),
		},
	}})
	a.SetPTSites([]*ptsite.Site{site})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if len(n.checkins) != 1 || len(n.checkins[0]) != 1 || n.checkins[0][0].Site != "HDSky" {
		t.Fatalf("cards = %+v", n.checkins)
	}
	if !st.checkin.IsZero() {
		t.Fatal("a pending legacy site must keep the day open")
	}
	if a.checkedInToday() {
		t.Fatal("day must not be marked done while V2EX is pending")
	}
}

func TestPendingCheckinCardIsResentAfterFailure(t *testing.T) {
	shrinkCheckinCardRetry(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body>今日已签到</body></html>`)
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{Name: "HDSky", URL: srv.URL, Cookie: "session=x"}, nopLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	site.SetVerifyDelay(0)

	n := &fakeNotifier{err: errors.New("webhook down")}
	a := NewWithDeps(baseConfig(), nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetPTSites([]*ptsite.Site{site})

	if err := a.RunCheckins(context.Background()); err == nil {
		t.Fatal("expected the first card to fail")
	}
	if a.checkedInToday() {
		t.Fatal("an undelivered card must keep the day open")
	}

	n.err = nil
	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("resend: %v", err)
	}
	if len(n.checkins) != 1 || len(n.checkins[0]) != 1 || n.checkins[0][0].Site != "HDSky" {
		t.Fatalf("resend cards = %+v", n.checkins)
	}
	if !a.checkedInToday() {
		t.Fatal("day should be done after the card is delivered")
	}
}

func TestRunCheckinsSplitsForumAndPTCards(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body>今日已签到</body></html>`)
	}))
	defer srv.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{Name: "PTOne", URL: srv.URL, Cookie: "session=x"}, nopLogger(), false)
	if err != nil {
		t.Fatal(err)
	}
	site.SetVerifyDelay(0)

	cfg := baseConfig()
	cfg.PT.Retries = 0
	cfg.PT.Concurrency = 1
	st := newFakePTState()
	n := &fakeNotifier{}
	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, n)
	a.SetCheckinSites([]checkin.Site{&fakeSite{name: "V2EX", result: checkin.Result{Status: checkin.StatusSuccess, Detail: "ok"}}})
	a.SetPTSites([]*ptsite.Site{site})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if len(n.checkins) != 2 {
		t.Fatalf("expected forum + PT cards, got %d", len(n.checkins))
	}
	if len(n.groups) != 2 || n.groups[0] != "forums" || n.groups[1] != "pt" {
		t.Fatalf("groups = %v", n.groups)
	}
	if len(n.checkins[0]) != 1 || n.checkins[0][0].Site != "V2EX" {
		t.Fatalf("forum card = %+v", n.checkins[0])
	}
	if len(n.checkins[1]) != 1 || n.checkins[1][0].Site != "PTOne" {
		t.Fatalf("PT card = %+v", n.checkins[1])
	}
}

// The V2EX session cookie slides forward on every authenticated visit. A
// previous process may have renewed it while the config file stayed stale, so
// the renewed file must win at startup and be rewritten after each refresh.
func TestV2EXCookieRenewalIsRestoredAndPersisted(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: "A2O", Value: "renewed-a2o", Path: "/"})
		_, _ = w.Write([]byte(`<html>home</html>`))
	}))
	defer srv.Close()

	cfg := baseConfig()
	cfg.V2EX.Cookie = "A2=config-a2; A2O=stale-a2o"
	cfg.V2EX.WebBaseURL = srv.URL
	cfg.Server.StatePath = filepath.Join(dir, "state.db")

	path := filepath.Join(dir, "v2ex_cookie")
	if err := os.WriteFile(path, []byte("A2=config-a2; A2O=stored-a2o\n"), 0o600); err != nil {
		t.Fatalf("seed renewed cookie: %v", err)
	}

	a := NewWithDeps(cfg, nopLogger(), false, nil, nil, nil)
	a.refreshV2EXSession(context.Background())

	if len(sent) != 1 || !strings.Contains(sent[0], "A2O=stored-a2o") {
		t.Fatalf("refresh did not use the restored cookie: %v", sent)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read renewed cookie: %v", err)
	}
	if !strings.Contains(string(raw), "A2O=renewed-a2o") {
		t.Fatalf("renewed cookie not persisted: %q", raw)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat renewed cookie: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("renewed cookie perm = %o, want 600", perm)
	}
}

// Editing config.yaml with a fresh cookie must win over a renewal file left by
// the previous process, otherwise the user's paste would be shadowed.
func TestV2EXCookieConfigWinsWhenNewer(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Cookie"))
		_, _ = w.Write([]byte(`<html>home</html>`))
	}))
	defer srv.Close()

	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("v2ex: {}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg := baseConfig()
	cfg.SourcePath = cfgFile
	cfg.V2EX.Cookie = "A2=config-a2; A2O=new-config"
	cfg.V2EX.WebBaseURL = srv.URL
	cfg.Server.StatePath = filepath.Join(dir, "state.db")

	path := filepath.Join(dir, "v2ex_cookie")
	if err := os.WriteFile(path, []byte("A2=config-a2; A2O=old-file\n"), 0o600); err != nil {
		t.Fatalf("seed renewed cookie: %v", err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatalf("age renewal file: %v", err)
	}

	a := NewWithDeps(cfg, nopLogger(), false, nil, nil, nil)
	a.refreshV2EXSession(context.Background())

	if len(sent) != 1 || !strings.Contains(sent[0], "A2O=new-config") {
		t.Fatalf("config cookie should win after an edit: %v", sent)
	}
}

// A rejected API token cannot heal by retrying. One card names the fix, then
// polling stops: otherwise the group gets an alert every 30 minutes forever.
func TestRejectedTokenStopsPollingAfterOneAlert(t *testing.T) {
	f := &fakeFetcher{err: fmt.Errorf("%w: HTTP 401", v2ex.ErrUnauthorized)}
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, newFakeState(), n)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		a.pollAndLog(ctx)
	}
	if len(f.calls) != 1 {
		t.Fatalf("polling continued after a rejected token: %d calls", len(f.calls))
	}
	if len(n.alerts) != 1 {
		t.Fatalf("expected exactly 1 alert, got %d (%v)", len(n.alerts), n.alerts)
	}
	if !strings.Contains(n.alerts[0], "v2ex.token") {
		t.Fatalf("alert must name the fix: %q", n.alerts[0])
	}
}

// A Cloudflare block may clear on its own, so polling continues, but the group
// is only told every alertBlockedInterval instead of every 30 minutes.
func TestBlockedAlertsAreBackedOff(t *testing.T) {
	f := &fakeFetcher{err: fmt.Errorf("%w: HTTP 403", v2ex.ErrBlocked)}
	n := &fakeNotifier{}
	a := NewWithDeps(baseConfig(), nopLogger(), false, f, newFakeState(), n)
	ctx := context.Background()

	for i := 0; i < alertThreshold+2; i++ {
		a.pollAndLog(ctx)
	}
	if len(n.alerts) != 1 {
		t.Fatalf("expected 1 alert inside the backoff window, got %d", len(n.alerts))
	}
	if len(f.calls) != alertThreshold+2 {
		t.Fatalf("a block must keep retrying quietly, calls=%d", len(f.calls))
	}

	a.lastAlert = time.Now().Add(-alertBlockedInterval - time.Minute)
	a.pollAndLog(ctx)
	if len(n.alerts) != 2 {
		t.Fatalf("expected a second alert after the backoff, got %d", len(n.alerts))
	}
}
