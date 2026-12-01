package libra

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func signClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := newTestClient(t, srv.URL)
	c.token = Token{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour)}
	return c
}

func TestSignInClaimsToday(t *testing.T) {
	var method, path, auth, bodyType string
	var bodyLen int64
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		method, path, auth, bodyType = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		bodyLen = r.ContentLength
		io.WriteString(w, `{"c":0,"m":"请求成功","d":{"coins":200,"streak":345,"balance":147115},"t":1}`)
	})

	res, err := c.SignIn(context.Background())
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if method != http.MethodPost || path != "/api/v1/me/sign" {
		t.Errorf("request = %s %s, want POST /api/v1/me/sign", method, path)
	}
	if auth != "Bearer at" {
		t.Errorf("Authorization = %q, want %q", auth, "Bearer at")
	}
	if bodyLen > 0 || bodyType != "" {
		t.Errorf("sent a body (len=%d type=%q), want none", bodyLen, bodyType)
	}
	if res.Already {
		t.Error("Already = true, want false")
	}
	if res.Coins != 200 || res.Streak != 345 || res.Balance != 147115 {
		t.Errorf("result = %+v, want coins=200 streak=345 balance=147115", res)
	}
}

func TestSignInAlreadySignedIsNotAnError(t *testing.T) {
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"c":409,"code":"conflict","m":"今日已签到","d":null,"t":1}`)
	})

	res, err := c.SignIn(context.Background())
	if err != nil {
		t.Fatalf("SignIn on 409: %v, want nil", err)
	}
	if !res.Already {
		t.Errorf("Already = false, want true (result %+v)", res)
	}
}

func TestSignInWithoutEconomyScope(t *testing.T) {
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"c":403,"code":"insufficient_scope","required_scope":["write:economy"],"m":"缺少权限范围：write:economy","d":null,"t":1}`)
	})

	_, err := c.SignIn(context.Background())
	if !errors.Is(err, ErrInsufficientScope) {
		t.Fatalf("err = %v, want ErrInsufficientScope", err)
	}
}

func TestSignInAlreadySignedInPayload(t *testing.T) {
	// Live behaviour (2026-11-30): a repeat POST answers 200 with
	// alreadySigned=true, not the 409 the documentation describes.
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"c":0,"m":"请求成功","d":{"ok":true,"alreadySigned":true,"checkData":null,"streak":1,"coins":0,"balance":146965},"t":1}`)
	})

	res, err := c.SignIn(context.Background())
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if !res.Already {
		t.Errorf("Already = false, want true (result %+v)", res)
	}
	if res.Coins != 0 || res.Streak != 1 || res.Balance != 146965 {
		t.Errorf("result = %+v, want coins=0 streak=1 balance=146965", res)
	}
}

func TestSignInKeepsCheckData(t *testing.T) {
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"c":0,"m":"请求成功","d":{"ok":true,"alreadySigned":false,"checkData":"签到勤勉检定 +1。","streak":2,"coins":73,"balance":147007},"t":1}`)
	})

	res, err := c.SignIn(context.Background())
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if got, want := string(res.Check), `"签到勤勉检定 +1。"`; got != want {
		t.Errorf("Check = %s, want %s", got, want)
	}
	if res.Already || res.Coins != 73 || res.Streak != 2 {
		t.Errorf("result = %+v, want a fresh sign of +73 over 2 days", res)
	}
}

func TestSignInDropsNullCheckData(t *testing.T) {
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"c":0,"m":"请求成功","d":{"ok":true,"alreadySigned":true,"checkData":null,"streak":1,"coins":0,"balance":146965},"t":1}`)
	})

	res, err := c.SignIn(context.Background())
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if res.Check != nil {
		t.Errorf("Check = %s, want nil for a null checkData", res.Check)
	}
}

func TestSignInToleratesUnknownPayload(t *testing.T) {
	c := signClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"c":0,"m":"请求成功","d":{"already_signed":true},"t":1}`)
	})

	res, err := c.SignIn(context.Background())
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if res.Coins != 0 || res.Streak != 0 || res.Balance != 0 {
		t.Errorf("result = %+v, want zero numbers when the payload has none", res)
	}
}
