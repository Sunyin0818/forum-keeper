package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/config"
	"github.com/Sunyin0818/forum-keeper/internal/libra"
	"github.com/Sunyin0818/forum-keeper/internal/store"
)

type libraFeed struct {
	mu           sync.Mutex
	items        []libra.Notification
	followItems  []libra.FollowItem
	followUnread int
	readIDs      []string
	err          error
	ready        chan struct{}
	update       chan struct{}
}

func (f *libraFeed) set(items ...libra.Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = items
}

func (f *libraFeed) add(n ...libra.Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(n, f.items...)
}

func (f *libraFeed) setFollows(items []libra.FollowItem, unread int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.followItems = items
	f.followUnread = unread
}

func (f *libraFeed) setFollowUnread(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.followUnread = n
}

func (f *libraFeed) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/me/notifications/stream" {
		f.serveStream(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"c":403,"code":"insufficient_scope","m":"缺少权限范围：read:me","d":null}`))
		return
	}
	switch r.URL.Path {
	case "/api/v1/me/follows/unread-count":
		json.NewEncoder(w).Encode(map[string]any{"c": 0, "d": map[string]any{"unread_count": f.followUnread}})
	case "/api/v1/me/follows/timeline":
		json.NewEncoder(w).Encode(map[string]any{"c": 0, "d": map[string]any{
			"items": f.followItems, "unread_count": f.followUnread, "total": len(f.followItems),
		}})
	case "/api/v1/me/notifications/unread-count":
		json.NewEncoder(w).Encode(map[string]any{"c": 0, "d": map[string]any{"unread_count": len(f.items)}})
	case "/api/v1/me/notifications/read":
		var body struct {
			ID []string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.readIDs = append(f.readIDs, body.ID...)
		json.NewEncoder(w).Encode(map[string]any{"c": 0, "d": map[string]any{"ok": true}})
	default:
		body := map[string]any{"c": 0, "d": map[string]any{"list": f.items, "total": len(f.items)}}
		json.NewEncoder(w).Encode(body)
	}
}

// serveStream holds the SSE connection open and sends one update per signal.
func (f *libraFeed) serveStream(w http.ResponseWriter, r *http.Request) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "data: {\"type\":\"ready\"}\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	select {
	case f.ready <- struct{}{}:
	default:
	}
	select {
	case <-f.update:
		fmt.Fprint(w, "data: {\"type\":\"notification_update\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	case <-r.Context().Done():
		return
	}
	<-r.Context().Done()
}

func newLibraTestApp(t *testing.T, feed *libraFeed, bot *fakeNotifier, firstRun string) (*App, *store.Store) {
	t.Helper()
	if feed.ready == nil {
		feed.ready = make(chan struct{}, 1)
	}
	if feed.update == nil {
		feed.update = make(chan struct{}, 1)
	}
	srv := httptest.NewServer(http.HandlerFunc(feed.handler))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "libra_token.json")
	raw, _ := json.Marshal(libra.Token{
		AccessToken:  "at",
		RefreshToken: "rt",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(time.Hour),
	})
	if err := os.WriteFile(tokenFile, raw, 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	cfg := baseConfig()
	cfg.Libra.BaseURL = srv.URL
	cfg.Libra.ClientID = "cid"
	cfg.Libra.ClientSecret = "secret"
	cfg.Libra.RedirectURI = "http://127.0.0.1:8973/callback"
	cfg.Libra.TokenFile = tokenFile
	cfg.Reminders.FirstRun = firstRun

	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	a := NewWithDeps(cfg, nopLogger(), false, nil, st, bot)
	lc, err := libra.New(libra.Config{
		BaseURL:      srv.URL,
		ClientID:     "cid",
		ClientSecret: "secret",
		RedirectURI:  "http://127.0.0.1:8973/callback",
		TokenFile:    tokenFile,
		Scopes:       "profile read:me",
		Timeout:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("libra.New: %v", err)
	}
	a.SetLibraClient(lc)
	return a, st
}

func libraNotif(id, typ string) libra.Notification {
	return libra.Notification{
		ID:       id,
		Type:     typ,
		FromUser: &libra.User{Username: "alice"},
		Payload:  libra.NotificationPayload{PostTitle: "标题", PostShortID: "s1", PostNodeSlug: "work"},
	}
}

func TestLibraRemindersDisabledKeepsCheckin(t *testing.T) {
	feed := &libraFeed{}
	bot := &fakeNotifier{}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunSkip)
	a.cfg.Libra.Reminders = false

	if a.LibraRemindersEnabled() {
		t.Fatal("LibraRemindersEnabled should be false with libra.reminders=false")
	}
	found := false
	for _, s := range a.sites {
		if _, ok := s.(*libraCheckinSite); ok {
			found = true
		}
	}
	if !found {
		t.Fatal("2libra check-in site should stay attached when reminders are disabled")
	}
}

func TestPollLibraOnceFirstRunSkipThenPush(t *testing.T) {
	feed := &libraFeed{}
	feed.set(libraNotif("n1", "reply"), libraNotif("n2", "mention"))
	bot := &fakeNotifier{}
	a, st := newLibraTestApp(t, feed, bot, config.FirstRunSkip)

	n, err := a.PollLibraOnce(context.Background())
	if err != nil {
		t.Fatalf("PollLibraOnce: %v", err)
	}
	if n != 0 || len(bot.libraBatches) != 0 {
		t.Fatalf("first run pushed %d/%d, want 0", n, len(bot.libraBatches))
	}
	if done, err := st.LibraFirstRunDone(); err != nil || !done {
		t.Fatalf("first run flag = %v, %v; want true", done, err)
	}

	feed.add(libraNotif("n3", "reply"))
	n, err = a.PollLibraOnce(context.Background())
	if err != nil {
		t.Fatalf("PollLibraOnce: %v", err)
	}
	if n != 1 || len(bot.libraBatches) != 1 || len(bot.libraBatches[0]) != 1 || bot.libraBatches[0][0].ID != "n3" {
		t.Fatalf("second run = %d, batches %+v", n, bot.libraBatches)
	}

	if n, err = a.PollLibraOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("third run = %d, %v; want 0", n, err)
	}
}

func TestPollLibraOnceFirstRunPush(t *testing.T) {
	feed := &libraFeed{}
	feed.set(libraNotif("n1", "reply"))
	bot := &fakeNotifier{}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunPush)

	n, err := a.PollLibraOnce(context.Background())
	if err != nil {
		t.Fatalf("PollLibraOnce: %v", err)
	}
	if n != 1 || len(bot.libraBatches) != 1 {
		t.Fatalf("pushed = %d, batches = %d", n, len(bot.libraBatches))
	}
}

func TestPollLibraOnceDoesNotMarkOnPushFailure(t *testing.T) {
	feed := &libraFeed{}
	feed.set(libraNotif("n1", "reply"))
	bot := &fakeNotifier{err: errors.New("webhook down")}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunPush)

	if _, err := a.PollLibraOnce(context.Background()); err == nil {
		t.Fatal("expected push failure")
	}
	bot.err = nil
	n, err := a.PollLibraOnce(context.Background())
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if n != 1 {
		t.Fatalf("retry pushed %d, want 1", n)
	}
}

func TestLibraStreamPushesOnUpdate(t *testing.T) {
	feed := &libraFeed{}
	bot := &fakeNotifier{libraNotify: make(chan []libra.Notification, 1)}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunPush)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.libraStreamLoop(ctx)

	select {
	case <-feed.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("stream never connected")
	}

	feed.add(libraNotif("n1", "reply"))
	feed.update <- struct{}{}

	select {
	case batch := <-bot.libraNotify:
		if len(batch) != 1 || batch[0].ID != "n1" {
			t.Fatalf("batch = %+v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("notification_update did not push the new notification")
	}
}

func TestLibraFallbackPollPushesWithoutStreamEvent(t *testing.T) {
	feed := &libraFeed{}
	bot := &fakeNotifier{libraNotify: make(chan []libra.Notification, 1)}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunPush)
	a.cfg.Reminders.Interval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.libraFallbackLoop(ctx)

	// The SSE stream is never started: only the periodic poll can find this.
	feed.add(libraNotif("n1", "pandora"))

	select {
	case batch := <-bot.libraNotify:
		if len(batch) != 1 || batch[0].ID != "n1" {
			t.Fatalf("batch = %+v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fallback poll did not push the new notification")
	}
}

func TestPollLibraStopsOnInsufficientScope(t *testing.T) {
	feed := &libraFeed{err: errors.New("scope revoked")}
	bot := &fakeNotifier{}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunSkip)

	a.pollLibraAndLog(context.Background())
	if !a.libraStopped.Load() {
		t.Fatal("libra polling should stop on insufficient_scope")
	}
	if len(bot.alerts) != 1 || !strings.Contains(bot.alerts[0], "read:me") {
		t.Fatalf("alerts = %v", bot.alerts)
	}
}

func followPost(id, actor, title, shortID, node string) libra.FollowItem {
	return libra.FollowItem{
		Type: "post",
		Post: &libra.FollowPost{
			ID: id, ShortID: shortID, Title: title,
			Author: &libra.User{Username: actor},
			Node:   &libra.FollowNode{Slug: node},
		},
	}
}

func (f *libraFeed) readSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.readIDs))
	copy(out, f.readIDs)
	return out
}

func TestPollLibraFollowsFirstRunSkipThenPush(t *testing.T) {
	feed := &libraFeed{}
	old := followPost("p1", "alice", "标题一", "s1", "work")
	old.CreatedAt = "2020-01-01T00:00:00.000Z"
	feed.setFollows([]libra.FollowItem{old}, 1)
	bot := &fakeNotifier{}
	a, st := newLibraTestApp(t, feed, bot, config.FirstRunSkip)

	n, err := a.PollLibraFollowsOnce(context.Background())
	if err != nil {
		t.Fatalf("first PollLibraFollowsOnce: %v", err)
	}
	if n != 0 || len(bot.libraFollowBatches) != 0 {
		t.Fatalf("first run pushed %d/%d, want 0", n, len(bot.libraFollowBatches))
	}
	if cursor, err := st.LastLibraFollowRead(); err != nil || cursor.Before(time.Now().Add(-time.Minute)) {
		t.Fatalf("first-run cursor = %v, %v; want approximately now", cursor, err)
	}

	feed.setFollows([]libra.FollowItem{
		followPost("p2", "bob", "标题二", "s2", "life"),
		followPost("p1", "alice", "标题一", "s1", "work"),
	}, 1)
	n, err = a.PollLibraFollowsOnce(context.Background())
	if err != nil {
		t.Fatalf("second PollLibraFollowsOnce: %v", err)
	}
	if n != 1 || len(bot.libraFollowBatches) != 1 || bot.libraFollowBatches[0][0].Post.ID != "p2" {
		t.Fatalf("second run = %d, batches %+v", n, bot.libraFollowBatches)
	}

	if n, err = a.PollLibraFollowsOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("third run = %d, %v; want 0", n, err)
	}
}

func TestNotifyStartupShowsLibraUnread(t *testing.T) {
	feed := &libraFeed{}
	feed.set(libraNotif("n1", "reply"), libraNotif("n2", "mention"))
	bot := &fakeNotifier{}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunSkip)

	if err := a.NotifyStartup(context.Background(), true); err != nil {
		t.Fatalf("NotifyStartup: %v", err)
	}
	if len(bot.startups) != 1 {
		t.Fatalf("startups = %d", len(bot.startups))
	}
	joined := strings.Join(bot.startups[0], "\n")
	if !strings.Contains(joined, "2libra 提醒: 已授权 · 未读 2") {
		t.Fatalf("startup card missing unread count:\n%s", joined)
	}
}

func TestPollLibraMarksReadWhenEnabled(t *testing.T) {
	feed := &libraFeed{}
	feed.set(libraNotif("n1", "reply"), libraNotif("n2", "mention"))
	bot := &fakeNotifier{}
	a, _ := newLibraTestApp(t, feed, bot, config.FirstRunPush)
	a.cfg.Libra.MarkRead = true

	if _, err := a.PollLibraOnce(context.Background()); err != nil {
		t.Fatalf("PollLibraOnce: %v", err)
	}
	got := feed.readSnapshot()
	if len(got) != 2 || got[0] != "n1" || got[1] != "n2" {
		t.Fatalf("marked read = %v", got)
	}
}
