package libra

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
	"testing"
	"time"
)

func newTestClient(t *testing.T, base string) *Client {
	t.Helper()
	dir := t.TempDir()
	c, err := New(Config{
		BaseURL:      base,
		ClientID:     "cid",
		ClientSecret: "secret",
		RedirectURI:  "http://127.0.0.1:8973/callback",
		TokenFile:    filepath.Join(dir, "libra_token.json"),
		Scopes:       "profile read:me",
		Timeout:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestBeginAuthBuildsPKCEURL(t *testing.T) {
	c := newTestClient(t, "https://2libra.com")
	req, err := c.BeginAuth()
	if err != nil {
		t.Fatalf("BeginAuth: %v", err)
	}
	for _, want := range []string{
		"client_id=cid",
		"response_type=code",
		"code_challenge_method=S256",
		"scope=profile+read%3Ame",
		"redirect_uri=http%3A%2F%2F127.0.0.1%3A8973%2Fcallback",
		"state=" + req.State,
	} {
		if !strings.Contains(req.URL, want) {
			t.Errorf("authorize URL missing %q:\n%s", want, req.URL)
		}
	}
	if len(req.Verifier) < 43 || len(req.Verifier) > 128 {
		t.Errorf("verifier length = %d, want 43..128", len(req.Verifier))
	}
}

func TestExchangePersistsToken(t *testing.T) {
	var form map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/oauth/token" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		form = map[string]string{
			"grant":    r.Form.Get("grant_type"),
			"code":     r.Form.Get("code"),
			"verifier": r.Form.Get("code_verifier"),
			"secret":   r.Form.Get("client_secret"),
			"redirect": r.Form.Get("redirect_uri"),
		}
		w.Write([]byte(`{"c":0,"m":"ok","d":{"access_token":"at1","refresh_token":"rt1","token_type":"Bearer","expires_in":3600,"scope":"profile read:me"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	if err := c.Exchange(context.Background(), "code1", "verifier1"); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if form["grant"] != "authorization_code" || form["code"] != "code1" || form["verifier"] != "verifier1" {
		t.Fatalf("unexpected form: %+v", form)
	}
	if form["secret"] != "secret" || form["redirect"] != "http://127.0.0.1:8973/callback" {
		t.Fatalf("missing client credentials: %+v", form)
	}
	if !c.Authorized() {
		t.Fatal("client should be authorized")
	}

	raw, err := os.ReadFile(c.cfg.TokenFile)
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	var tok Token
	if err := json.Unmarshal(raw, &tok); err != nil {
		t.Fatalf("decode token file: %v", err)
	}
	if tok.AccessToken != "at1" || tok.RefreshToken != "rt1" {
		t.Fatalf("stored token = %+v", tok)
	}
	if info, err := os.Stat(c.cfg.TokenFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %v, %v", info.Mode(), err)
	}
}

func TestGetRefreshesRejectedTokenOnce(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/oauth/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("refresh_token") != "rt1" {
				t.Errorf("refresh_token = %q", r.Form.Get("refresh_token"))
			}
			w.Write([]byte(`{"c":0,"d":{"access_token":"at2","refresh_token":"rt2","expires_in":3600,"scope":"profile read:me"}}`))
		case "/api/v1/me/summary":
			calls++
			if r.Header.Get("Authorization") != "Bearer at2" {
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"c":401,"code":"unauthorized","m":"令牌无效","d":null}`))
				return
			}
			w.Write([]byte(`{"c":0,"d":{"id":"u1","username":"alice"},"m":"ok"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(time.Hour)}

	id, err := c.Summary(context.Background())
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if id.Username != "alice" || calls != 2 {
		t.Fatalf("identity = %+v, calls = %d", id, calls)
	}
	if c.token.RefreshToken != "rt2" {
		t.Fatalf("rotated refresh token not kept: %+v", c.token)
	}
}

func TestInsufficientScopeIsTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"c":403,"code":"insufficient_scope","m":"缺少权限范围：read:me","d":null}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	_, err := c.Summary(context.Background())
	if !errors.Is(err, ErrInsufficientScope) {
		t.Fatalf("err = %v, want ErrInsufficientScope", err)
	}
}

func TestNotificationToleratesOddPayload(t *testing.T) {
	var n Notification
	if err := json.Unmarshal([]byte(`{"id":"x","type":"system","payload":"oops"}`), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if n.ID != "x" || n.Type != "system" {
		t.Fatalf("notification = %+v", n)
	}
	if n.Payload.PostTitle != "" {
		t.Fatalf("payload should be empty, got %+v", n.Payload)
	}
}

func TestPublicClientOmitsSecret(t *testing.T) {
	var exchangeSecret, refreshSecret bool
	var sawExchange, sawRefresh bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/me/summary" {
			if r.Header.Get("Authorization") != "Bearer at2" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			w.Write([]byte(`{"c":0,"d":{"id":"u1","username":"alice"},"m":"ok"}`))
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		_, hasSecret := r.Form["client_secret"]
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sawExchange = true
			exchangeSecret = hasSecret
			w.Write([]byte(`{"c":0,"d":{"access_token":"at1","refresh_token":"rt1","expires_in":3600,"scope":"profile read:me"}}`))
		case "refresh_token":
			sawRefresh = true
			refreshSecret = hasSecret
			w.Write([]byte(`{"c":0,"d":{"access_token":"at2","refresh_token":"rt2","expires_in":3600,"scope":"profile read:me"}}`))
		default:
			t.Errorf("grant_type = %q", r.Form.Get("grant_type"))
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.cfg.ClientSecret = ""
	if err := c.Exchange(context.Background(), "code1", "verifier1"); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	c.mu.Lock()
	c.token.ExpiresAt = time.Now().Add(-time.Minute)
	c.mu.Unlock()
	if _, err := c.Summary(context.Background()); err != nil {
		t.Fatalf("Summary after forced refresh: %v", err)
	}
	if !sawExchange || !sawRefresh {
		t.Fatalf("requests: exchange=%v refresh=%v", sawExchange, sawRefresh)
	}
	if exchangeSecret || refreshSecret {
		t.Fatalf("public client sent client_secret: exchange=%v refresh=%v", exchangeSecret, refreshSecret)
	}
}

func TestStreamReportsFramesAndReconnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/me/notifications/stream" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("access_token") != "" {
			t.Error("token must not be sent in the query")
		}
		if r.Header.Get("Authorization") != "Bearer at" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"type\":\"ready\"}\n\n"))
		w.Write([]byte("retry: 25000\n\n"))
		w.Write([]byte("data: {\"type\":\"notification_update\"}\n\n"))
		w.Write([]byte("data: {\"type\":\"unknown\"}\n\n"))
		w.Write([]byte("data: {\"type\":\"reconnect\"}\n\n"))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	var got []StreamEvent
	err := c.Stream(context.Background(), func(ev StreamEvent) bool {
		got = append(got, ev)
		return true
	})
	if !errors.Is(err, ErrStreamReconnect) {
		t.Fatalf("Stream err = %v, want ErrStreamReconnect", err)
	}
	want := []StreamEvent{StreamReady, StreamNotificationUpdate, StreamReconnect}
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
}

func TestStreamRetryAfterOnRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"c":429,"code":"rate_limited","m":"too many","d":null,"retry_after":37}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	err := c.Stream(context.Background(), nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "rate_limited" || apiErr.RetryAfter != 37*time.Second {
		t.Fatalf("err = %#v", err)
	}
}

func TestFollowsTimelineParsesItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/me/follows/timeline" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("page") != "1" || r.URL.Query().Get("limit") != "50" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		w.Write([]byte(`{"c":0,"d":{"items":[
			{"type":"post","created_at":"2026-11-15T10:00:00.000Z",
			 "post":{"id":"p1","short_id":"s1","title":"新帖子","author":{"id":"u1","username":"alice"},"node":{"slug":"work","name":"职场"}}},
			{"type":"comment","created_at":"2026-11-15T11:00:00.000Z",
			 "comment":{"id":"c1","content":"评论正文","author":{"id":"u2","username":"bob"},
			   "post":{"id":"p2","short_id":"s2","title":"被评论的帖子","node":{"slug":"life","name":"生活"}}}}
		],"unread_count":2,"total":2,"page":1,"limit":50}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	feed, err := c.FollowsTimeline(context.Background(), 1, 50)
	if err != nil {
		t.Fatalf("FollowsTimeline: %v", err)
	}
	if len(feed.Items) != 2 || feed.UnreadCount != 2 {
		t.Fatalf("feed = %+v", feed)
	}
	post, comment := feed.Items[0], feed.Items[1]
	if post.Key() != "post:p1" || post.Actor() != "alice" || post.Kind() != "post" {
		t.Errorf("post = %+v key=%q actor=%q kind=%q", post, post.Key(), post.Actor(), post.Kind())
	}
	if got, want := post.Link("https://2libra.com"), "https://2libra.com/post/work/s1"; got != want {
		t.Errorf("post link = %q, want %q", got, want)
	}
	if comment.Key() != "comment:c1" || comment.Actor() != "bob" || comment.Body() != "评论正文" {
		t.Errorf("comment = %+v", comment)
	}
	if got, want := comment.Link("https://2libra.com"), "https://2libra.com/post/life/s2?commentId=c1"; got != want {
		t.Errorf("comment link = %q, want %q", got, want)
	}
	if comment.Created().IsZero() {
		t.Error("comment created_at was not parsed")
	}
}

func TestFollowsUnreadCountAndNotificationCount(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/me/follows/unread-count":
			query = r.URL.Query().Get("last_read_at")
			w.Write([]byte(`{"c":0,"d":{"unread_count":3}}`))
		case "/api/v1/me/notifications/unread-count":
			w.Write([]byte(`{"c":0,"d":{"unread_count":7}}`))
		default:
			t.Errorf("path = %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	lastRead := time.Date(2026, 11, 15, 9, 30, 0, 0, time.UTC)
	n, err := c.FollowsUnreadCount(context.Background(), lastRead)
	if err != nil || n != 3 {
		t.Fatalf("FollowsUnreadCount = %d, %v", n, err)
	}
	if query != "2026-11-15T09:30:00Z" {
		t.Fatalf("last_read_at = %q", query)
	}
	unread, err := c.UnreadCount(context.Background())
	if err != nil || unread != 7 {
		t.Fatalf("UnreadCount = %d, %v", unread, err)
	}
}

func TestMarkNotificationsReadChunks(t *testing.T) {
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/me/notifications/read" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		var body struct {
			ID []string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(body.ID))
		w.Write([]byte(`{"c":0,"d":{"ok":true}}`))
	}))
	defer srv.Close()

	ids := make([]string, 150)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	if err := c.MarkNotificationsRead(context.Background(), ids); err != nil {
		t.Fatalf("MarkNotificationsRead: %v", err)
	}
	if len(sizes) != 2 || sizes[0] != 100 || sizes[1] != 50 {
		t.Fatalf("chunk sizes = %v", sizes)
	}
}

func TestNotificationsEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/me/notifications" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("page") != "1" || r.URL.Query().Get("limit") != "50" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		w.Write([]byte(`{"c":0,"d":{"list":[
			{"id":"n1","type":"reply","is_read":false,"created_at":"2026-11-11T10:00:00.000Z",
			 "from_user":{"id":"u1","username":"bob"},
			 "payload":{"postTitle":"标题","postShortId":"a1b2c3d4","postNodeSlug":"work","commentId":"c1","commentText":"正文","commentLevel":1}}
		],"total":1,"page":1,"limit":50}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	page, err := c.Notifications(context.Background(), 1, 50)
	if err != nil {
		t.Fatalf("Notifications: %v", err)
	}
	if len(page.List) != 1 || page.List[0].Payload.PostTitle != "标题" {
		t.Fatalf("page = %+v", page)
	}
	n := page.List[0]
	if n.Actor() != "bob" {
		t.Errorf("actor = %q", n.Actor())
	}
	if got, want := n.Link("https://2libra.com"), "https://2libra.com/post/work/a1b2c3d4?commentId=c1"; got != want {
		t.Errorf("link = %q, want %q", got, want)
	}
	if n.Created().IsZero() {
		t.Error("created_at was not parsed")
	}
}
