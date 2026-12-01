package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/ptsite"
	"github.com/Sunyin0818/forum-keeper/internal/store"
)

// TestCheckinDayFollowsCheckinTimezone pins the clock to 23:58 UTC on 11-30,
// which is already 12-01 in Asia/Shanghai. The PT runner writes its terminal
// flag under a day key of its own; if that key came from the host timezone the
// app would read 12-01 while the runner wrote 11-30, and the day would never
// look done. The runner clock is pinned to checkin.timezone for exactly this.
func TestCheckinDayFollowsCheckinTimezone(t *testing.T) {
	// Run the day-key comparison as if the host were 10 hours behind +08, so a
	// runner that formats time.Now() (host timezone) writes a different date
	// than the app reads. 23:58 UTC on 11-30 is already 12-01 in Asia/Shanghai.
	oldLocal := time.Local
	time.Local = time.FixedZone("HST", -10*3600)
	t.Cleanup(func() { time.Local = oldLocal })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body>今日已签到</body></html>`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{Name: "HDSky", URL: srv.URL, Cookie: "session=x"}, nopLogger(), false)
	if err != nil {
		t.Fatalf("NewSite: %v", err)
	}
	site.SetVerifyDelay(0)

	cfg := baseConfig()
	cfg.Checkin.Timezone = "Asia/Shanghai"
	cfg.PT.Retries = 0
	cfg.PT.Concurrency = 1

	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, &fakeNotifier{})
	a.now = func() time.Time { return time.Date(2026, 11, 30, 23, 58, 0, 0, time.UTC) }
	a.SetPTSites([]*ptsite.Site{site})

	if got := a.checkinDay(); got != "2026-12-01" {
		t.Fatalf("checkinDay = %q, want the Asia/Shanghai date", got)
	}
	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if !a.checkedInToday() {
		t.Fatal("day should be done: the runner must key the day in checkin.timezone")
	}
}

// TestCheckinDayIsStableAcrossMidnight checks the same window one minute later:
// both sides of the configured midnight must agree on the day they recorded.
func TestCheckinDayIsStableAcrossMidnight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body>今日已签到</body></html>`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	site, err := ptsite.NewSite(ptsite.SiteConfig{Name: "HDSky", URL: srv.URL, Cookie: "session=x"}, nopLogger(), false)
	if err != nil {
		t.Fatalf("NewSite: %v", err)
	}
	site.SetVerifyDelay(0)

	cfg := baseConfig()
	cfg.Checkin.Timezone = "Asia/Shanghai"
	cfg.PT.Retries = 0
	cfg.PT.Concurrency = 1

	a := NewWithDeps(cfg, nopLogger(), false, &fakeFetcher{}, st, &fakeNotifier{})
	// 15:59 UTC is 23:59 in Asia/Shanghai; 16:01 UTC is 00:01 the next day.
	clock := time.Date(2026, 11, 30, 15, 59, 0, 0, time.UTC)
	a.now = func() time.Time { return clock }
	a.SetPTSites([]*ptsite.Site{site})

	if err := a.RunCheckins(context.Background()); err != nil {
		t.Fatalf("RunCheckins: %v", err)
	}
	if got := a.checkinDay(); got != "2026-11-30" {
		t.Fatalf("checkinDay = %q, want 2026-11-30", got)
	}
	if !a.checkedInToday() {
		t.Fatal("day should be done before the configured midnight")
	}

	clock = time.Date(2026, 11, 30, 16, 1, 0, 0, time.UTC)
	if a.checkedInToday() {
		t.Fatal("a new day in checkin.timezone must not inherit yesterday's terminal flag")
	}
}
