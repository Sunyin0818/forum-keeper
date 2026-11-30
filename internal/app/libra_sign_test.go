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

// signSrv serves the v1 check-in with the given status/body and the legacy
// cookie check-in with a successful payload, recording which paths were hit.
func signSrv(t *testing.T, status int, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/me/sign":
			w.WriteHeader(status)
			io.WriteString(w, body)
		case "/api/sign":
			io.WriteString(w, `{"c":200,"m":"请求成功","d":{"ok":true,"alreadySigned":false,"coins":110,"streak":345,"balance":147115},"t":1}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

// newLibraSignApp wires an App with the v1 sign endpoint pointing at srvURL and
// the given cookie (empty disables the fallback signer).
func newLibraSignApp(t *testing.T, srvURL, cookie string) *App {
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
	cfg.Libra.Cookie = cookie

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
	a := newLibraSignApp(t, srv.URL, "")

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

func TestLibraCheckinFallsBackToCookieWithoutScope(t *testing.T) {
	srv, paths := signSrv(t, http.StatusForbidden, `{"c":403,"code":"insufficient_scope","required_scope":["write:economy"],"m":"缺少权限范围：write:economy","d":null,"t":1}`)
	a := newLibraSignApp(t, srv.URL, "access_token=stale")

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusSuccess {
		t.Fatalf("status = %v (%s), want cookie fallback success", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "+110 金币") {
		t.Errorf("detail = %q, want the cookie signer's reward", res.Detail)
	}
	if len(*paths) != 2 || (*paths)[0] != "/api/v1/me/sign" || (*paths)[1] != "/api/sign" {
		t.Errorf("paths = %v, want v1 then cookie", *paths)
	}
}

func TestLibraCheckinWithoutScopeAndCookieFails(t *testing.T) {
	srv, _ := signSrv(t, http.StatusForbidden, `{"c":403,"code":"insufficient_scope","required_scope":["write:economy"],"m":"缺少权限范围：write:economy","d":null,"t":1}`)
	a := newLibraSignApp(t, srv.URL, "")

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusFailed {
		t.Fatalf("status = %v (%s), want failed", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "write:economy") {
		t.Errorf("detail = %q, want the missing scope named", res.Detail)
	}
}

func TestLibraCheckinReportsMissingScopeWhenCookieAlsoFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/me/sign" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"c":403,"code":"insufficient_scope","required_scope":["write:economy"],"m":"缺少权限范围：write:economy","d":null,"t":1}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"c":401,"m":"Unauthorized","d":null,"t":1}`)
	}))
	t.Cleanup(srv.Close)
	a := newLibraSignApp(t, srv.URL, "access_token=stale")

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusFailed {
		t.Fatalf("status = %v (%s), want failed", res.Status, res.Detail)
	}
	if !strings.Contains(res.Detail, "write:economy") || !strings.Contains(res.Detail, "--libra-auth") {
		t.Errorf("detail = %q, want the missing scope and the fix named", res.Detail)
	}
}

func TestLibraCheckinAlreadySigned(t *testing.T) {
	srv, _ := signSrv(t, http.StatusConflict, `{"c":409,"code":"conflict","m":"今日已签到","d":null,"t":1}`)
	a := newLibraSignApp(t, srv.URL, "")

	res := libraSite(t, a).SignIn(context.Background())
	if res.Status != checkin.StatusAlready {
		t.Fatalf("status = %v (%s), want already", res.Status, res.Detail)
	}
}
