package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/checkin"
	"github.com/Sunyin0818/forum-keeper/internal/config"
	"github.com/Sunyin0818/forum-keeper/internal/libra"
	"github.com/Sunyin0818/forum-keeper/internal/store"
)

// signSrv serves POST /api/v1/me/sign with the given status and body.
func signSrv(t *testing.T, status int, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path != "/api/v1/me/sign" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

// newLibraSignApp wires an App against srvURL with an OAuth token on disk.
func newLibraSignApp(t *testing.T, srvURL string) *App {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "libra_token.json")
	raw, err := json.Marshal(libra.Token{
		AccessToken:  "at",
		RefreshToken: "rt",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("marshal token: %v", err)
	}
	if err := os.WriteFile(tokenFile, raw, 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	cfg := baseConfig()
	cfg.Libra.BaseURL = srvURL
	cfg.Libra.ClientID = "cid"
	cfg.Libra.ClientSecret = "secret"
	cfg.Libra.RedirectURI = "http://127.0.0.1:8973/callback"
	cfg.Libra.TokenFile = tokenFile

	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	a := NewWithDeps(cfg, nopLogger(), false, nil, st, nil)
	lc, err := libra.New(libra.Config{
		BaseURL:      srvURL,
		ClientID:     "cid",
		ClientSecret: "secret",
		RedirectURI:  "http://127.0.0.1:8973/callback",
		TokenFile:    tokenFile,
		Scopes:       config.DefaultLibraScopes,
		Timeout:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("libra.New: %v", err)
	}
	a.SetLibraClient(lc)
	return a
}

func libraSite(t *testing.T, a *App) checkin.Site {
	t.Helper()
	for _, site := range a.sites {
		if site.Name() == "2libra" {
			return site
		}
	}
	t.Fatal("no 2libra check-in site")
	return nil
}

func TestLibraCheckinUsesOAuthSite(t *testing.T) {
	srv, paths := signSrv(t, http.StatusOK, `{"c":0,"m":"请求成功","d":{"coins":200,"streak":345,"balance":147115},"t":1}`)
	a := newLibraSignApp(t, srv.URL)

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusSuccess {
		t.Fatalf("status = %v (%s), want success", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "+200 金币") || !strings.Contains(res.Detail, "连续 345 天") {
		t.Errorf("detail = %q, want the reward and streak", res.Detail)
	}
	if len(*paths) != 1 || (*paths)[0] != "/api/v1/me/sign" {
		t.Errorf("paths = %v, want only /api/v1/me/sign", *paths)
	}
}

func TestLibraCheckinWithoutTokenAddsNoSite(t *testing.T) {
	dir := t.TempDir()
	cfg := baseConfig()
	cfg.Libra.BaseURL = "https://2libra.invalid"
	cfg.Libra.ClientID = "cid"
	cfg.Libra.RedirectURI = "http://127.0.0.1:8973/callback"
	cfg.Libra.TokenFile = filepath.Join(dir, "libra_token.json") // never written

	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	a := NewWithDeps(cfg, nopLogger(), false, nil, st, nil)
	lc, err := libra.New(libra.Config{
		BaseURL:     cfg.Libra.BaseURL,
		ClientID:    "cid",
		RedirectURI: cfg.Libra.RedirectURI,
		TokenFile:   cfg.Libra.TokenFile,
		Scopes:      config.DefaultLibraScopes,
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("libra.New: %v", err)
	}
	a.SetLibraClient(lc)

	for _, site := range a.sites {
		if site.Name() == "2libra" {
			t.Fatal("2libra site attached without a token; the cookie path is gone")
		}
	}
}

func TestLibraCheckinWithoutScopeFails(t *testing.T) {
	srv, _ := signSrv(t, http.StatusForbidden, `{"c":403,"code":"insufficient_scope","required_scope":["write:economy"],"m":"缺少权限范围：write:economy","d":null,"t":1}`)
	a := newLibraSignApp(t, srv.URL)

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusFailed {
		t.Fatalf("status = %v (%s), want failed", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "write:economy") || !strings.Contains(res.Detail, "--libra-auth") {
		t.Errorf("detail = %q, want the missing scope and the fix named", res.Detail)
	}
}

func TestLibraCheckinRendersCheckData(t *testing.T) {
	srv, _ := signSrv(t, http.StatusOK, `{"c":0,"m":"请求成功","d":{"ok":true,"alreadySigned":false,"checkData":"<p>签到勤勉检定</p><p>+1。</p>","streak":2,"coins":73,"balance":147007},"t":1}`)
	a := newLibraSignApp(t, srv.URL)

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusSuccess {
		t.Fatalf("status = %v (%s), want success", res.Status, res.Detail)
	}
	want := "签到成功（签到勤勉检定+1。，+73 金币，连续 2 天，余额 147007）"
	if res.Detail != want {
		t.Errorf("detail = %q, want %q", res.Detail, want)
	}
}

func TestLibraCheckinRendersCheckDataObject(t *testing.T) {
	srv, _ := signSrv(t, http.StatusOK, `{"c":0,"m":"请求成功","d":{"ok":true,"alreadySigned":false,"checkData":{"text":"签到勤勉检定 +1。","roll":12},"streak":2,"coins":73,"balance":147007},"t":1}`)
	a := newLibraSignApp(t, srv.URL)

	res := libraSite(t, a).SignIn(context.Background())
	if !strings.Contains(res.Detail, "签到勤勉检定 +1。") {
		t.Errorf("detail = %q, want the object's text field", res.Detail)
	}
}

func TestLibraCheckinAlreadySigned(t *testing.T) {
	srv, _ := signSrv(t, http.StatusOK, `{"c":0,"m":"请求成功","d":{"ok":true,"alreadySigned":true,"streak":1,"coins":0,"balance":146965},"t":1}`)
	a := newLibraSignApp(t, srv.URL)

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusAlready {
		t.Fatalf("status = %v (%s), want already", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "连续 1 天") {
		t.Errorf("detail = %q, want the streak", res.Detail)
	}
}
