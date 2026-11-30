package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/ptsite"
)

func TestFilterNewMarkAndCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	got, err := s.FilterNew([]int{1, 2, 3})
	if err != nil {
		t.Fatalf("FilterNew: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 new ids, got %v", got)
	}

	if err := s.Mark([]int{1, 3}); err != nil {
		t.Fatalf("Mark: %v", err)
	}

	got, err = s.FilterNew([]int{1, 2, 3, 4})
	if err != nil {
		t.Fatalf("FilterNew: %v", err)
	}
	want := []int{2, 4}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("expected %v, got %v", want, got)
	}

	n, err := s.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected count 2, got %d", n)
	}

	has, err := s.Has(3)
	if err != nil || !has {
		t.Fatalf("Has(3) = %v, %v; want true, nil", has, err)
	}
	if has, err = s.Has(9); err != nil || has {
		t.Fatalf("Has(9) = %v, %v; want false, nil", has, err)
	}
}

func TestOpenCreatesParentDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open with missing parents: %v", err)
	}
	defer s.Close()

	if err := s.Mark([]int{1}); err != nil {
		t.Fatalf("Mark: %v", err)
	}
}

func TestOpenReadIsSideEffectFree(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nested", "state.db")

	s, err := OpenRead(missing)
	if err != nil {
		t.Fatalf("OpenRead on missing file: %v", err)
	}
	defer s.Close()

	// Nothing must be created on disk.
	if _, err := os.Stat(filepath.Join(dir, "nested")); !os.IsNotExist(err) {
		t.Fatalf("OpenRead created directories: %v", err)
	}

	// An empty read-only store reports everything as new and ignores Mark.
	got, err := s.FilterNew([]int{1, 2})
	if err != nil || len(got) != 2 {
		t.Fatalf("FilterNew = %v, %v; want all new", got, err)
	}
	if err := s.Mark([]int{1, 2}); err != nil {
		t.Fatalf("Mark on empty store: %v", err)
	}
	if n, err := s.Count(); err != nil || n != 0 {
		t.Fatalf("Count = %d, %v; want 0", n, err)
	}
}

func TestOpenReadSeesExistingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	w, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := w.Mark([]int{1}); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	r, err := OpenRead(path)
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer r.Close()

	got, err := r.FilterNew([]int{1, 2})
	if err != nil {
		t.Fatalf("FilterNew: %v", err)
	}
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("expected [2], got %v", got)
	}
}

func TestStateSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Mark([]int{42}); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	got, err := s2.FilterNew([]int{42, 43})
	if err != nil {
		t.Fatalf("FilterNew: %v", err)
	}
	if len(got) != 1 || got[0] != 43 {
		t.Fatalf("expected [43] after reopen, got %v", got)
	}
}

func TestStartupTimestampRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if got, err := s.LastStartup(); err != nil || !got.IsZero() {
		t.Fatalf("LastStartup = %v, %v; want zero", got, err)
	}

	want := time.Unix(1759000000, 0)
	if err := s.SetStartup(want); err != nil {
		t.Fatalf("SetStartup: %v", err)
	}

	// The startup marker must not be counted as a seen notification, otherwise
	// it would break first-run detection.
	if n, err := s.Count(); err != nil || n != 0 {
		t.Fatalf("Count = %d, %v; want 0", n, err)
	}

	got, err := s.LastStartup()
	if err != nil {
		t.Fatalf("LastStartup: %v", err)
	}
	if !got.Equal(want) {
		t.Fatalf("LastStartup = %v, want %v", got, want)
	}
}

func TestSetStartupOnEmptyReadOnlyStoreIsNoop(t *testing.T) {
	s, err := OpenRead(filepath.Join(t.TempDir(), "absent", "state.db"))
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer s.Close()

	if err := s.SetStartup(time.Now()); err != nil {
		t.Fatalf("SetStartup on read-only store: %v", err)
	}
	if got, err := s.LastStartup(); err != nil || !got.IsZero() {
		t.Fatalf("LastStartup = %v, %v; want zero", got, err)
	}
}

func TestCheckinTimestampRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if got, err := s.LastCheckin(); err != nil || !got.IsZero() {
		t.Fatalf("LastCheckin = %v, %v; want zero", got, err)
	}

	want := time.Unix(1759384805, 0)
	if err := s.SetCheckin(want); err != nil {
		t.Fatalf("SetCheckin: %v", err)
	}
	got, err := s.LastCheckin()
	if err != nil {
		t.Fatalf("LastCheckin: %v", err)
	}
	if !got.Equal(want) {
		t.Fatalf("LastCheckin = %v, want %v", got, want)
	}

	// The check-in marker is metadata, not a seen notification.
	if n, err := s.Count(); err != nil || n != 0 {
		t.Fatalf("Count = %d, %v; want 0", n, err)
	}
}

func TestSetCheckinOnEmptyReadOnlyStoreIsNoop(t *testing.T) {
	s, err := OpenRead(filepath.Join(t.TempDir(), "absent", "state.db"))
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	defer s.Close()

	if err := s.SetCheckin(time.Now()); err != nil {
		t.Fatalf("SetCheckin on read-only store: %v", err)
	}
	if got, err := s.LastCheckin(); err != nil || !got.IsZero() {
		t.Fatalf("LastCheckin = %v, %v; want zero", got, err)
	}
}

func TestPTCheckinState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	day := "2026-10-23"
	st := ptsite.CheckinState{Day: day, Host: "hdsky.me", Status: "success", Detail: "ok", Terminal: true}
	if err := s.SaveCheckin(day, "hdsky.me", st); err != nil {
		t.Fatalf("SaveCheckin: %v", err)
	}
	got, ok, err := s.LoadCheckin(day, "hdsky.me")
	if err != nil || !ok || !got.Terminal || got.Status != "success" {
		t.Fatalf("LoadCheckin = %+v, %v, %v", got, ok, err)
	}
	if ok, err := s.AllCheckinTerminal(day, []string{"hdsky.me"}); err != nil || !ok {
		t.Fatalf("AllCheckinTerminal = %v, %v", ok, err)
	}
	if ok, err := s.AllCheckinTerminal(day, []string{"hdsky.me", "other"}); err != nil || ok {
		t.Fatalf("AllCheckinTerminal missing site = %v, %v", ok, err)
	}
}

func TestPTMessageDedupeAndPending(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	msg := ptsite.Message{Site: "HDSky", Host: "hdsky.me", ID: "42", Title: "hi", Body: "body", URL: "https://hdsky.me/messages.php?action=viewmessage&id=42"}
	if seen, err := s.MessageSeen(msg.Host, msg.Key()); err != nil || seen {
		t.Fatalf("MessageSeen before = %v, %v", seen, err)
	}
	if err := s.MarkMessage(msg.Host, msg.Key(), msg.Digest); err != nil {
		t.Fatalf("MarkMessage: %v", err)
	}
	if seen, err := s.MessageSeen(msg.Host, msg.Key()); err != nil || !seen {
		t.Fatalf("MessageSeen after = %v, %v", seen, err)
	}
	if err := s.SavePending(msg); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	pending, err := s.PendingMessages()
	if err != nil || len(pending) != 1 || pending[0].ID != "42" {
		t.Fatalf("PendingMessages = %+v, %v", pending, err)
	}
	if err := s.DeletePending(msg.Host, msg.Key()); err != nil {
		t.Fatalf("DeletePending: %v", err)
	}
	if pending, err := s.PendingMessages(); err != nil || len(pending) != 0 {
		t.Fatalf("PendingMessages after delete = %+v, %v", pending, err)
	}
}

func TestPendingCheckinCard(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	raw := []byte(`[{"Site":"HDSky","OK":true,"Detail":"ok","Status":"success"}]`)
	if err := s.SavePendingCheckinCard("pt", raw, true); err != nil {
		t.Fatalf("SavePendingCheckinCard: %v", err)
	}
	got, markDone, found, err := s.PendingCheckinCard("pt")
	if err != nil || !found || !markDone || string(got) != string(raw) {
		t.Fatalf("PendingCheckinCard = %q, %v, %v, %v", got, markDone, found, err)
	}
	if err := s.ClearPendingCheckinCard("pt"); err != nil {
		t.Fatalf("ClearPendingCheckinCard: %v", err)
	}
	if _, _, found, err := s.PendingCheckinCard("pt"); err != nil || found {
		t.Fatalf("after clear found=%v err=%v", found, err)
	}
}

func TestLibraSeenDedupeAndFirstRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	done, err := s.LibraFirstRunDone()
	if err != nil || done {
		t.Fatalf("first run done = %v, %v; want false", done, err)
	}
	if err := s.SetLibraFirstRunDone(); err != nil {
		t.Fatalf("SetLibraFirstRunDone: %v", err)
	}
	if done, err = s.LibraFirstRunDone(); err != nil || !done {
		t.Fatalf("first run done = %v, %v; want true", done, err)
	}

	got, err := s.FilterNewLibra([]string{"n1", "n2"})
	if err != nil || len(got) != 2 {
		t.Fatalf("FilterNewLibra = %v, %v", got, err)
	}
	if err := s.MarkLibra([]string{"n1"}); err != nil {
		t.Fatalf("MarkLibra: %v", err)
	}
	got, err = s.FilterNewLibra([]string{"n1", "n2", "n3"})
	if err != nil {
		t.Fatalf("FilterNewLibra: %v", err)
	}
	if len(got) != 2 || got[0] != "n2" || got[1] != "n3" {
		t.Fatalf("new ids = %v, want [n2 n3]", got)
	}
	if n, err := s.LibraCount(); err != nil || n != 1 {
		t.Fatalf("LibraCount = %d, %v; want 1", n, err)
	}

	if err := s.PruneLibraSeen(time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("PruneLibraSeen: %v", err)
	}
	if n, err := s.LibraCount(); err != nil || n != 0 {
		t.Fatalf("LibraCount after prune = %d, %v; want 0", n, err)
	}
}

func TestLibraFollowState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if done, err := s.LibraFollowsFirstRunDone(); err != nil || done {
		t.Fatalf("follows first run = %v, %v; want false", done, err)
	}
	if err := s.SetLibraFollowsFirstRunDone(); err != nil {
		t.Fatalf("SetLibraFollowsFirstRunDone: %v", err)
	}
	if done, err := s.LibraFollowsFirstRunDone(); err != nil || !done {
		t.Fatalf("follows first run = %v, %v; want true", done, err)
	}

	if at, err := s.LastLibraFollowRead(); err != nil || !at.IsZero() {
		t.Fatalf("last read = %v, %v; want zero", at, err)
	}
	cursor := time.Unix(1_800_000_000, 0)
	if err := s.SetLibraFollowRead(cursor); err != nil {
		t.Fatalf("SetLibraFollowRead: %v", err)
	}
	if at, err := s.LastLibraFollowRead(); err != nil || !at.Equal(cursor) {
		t.Fatalf("last read = %v, %v; want %v", at, err, cursor)
	}

	keys := []string{"post:p1", "comment:c1"}
	got, err := s.FilterNewLibraFollows(keys)
	if err != nil || len(got) != 2 {
		t.Fatalf("FilterNewLibraFollows = %v, %v", got, err)
	}
	if err := s.MarkLibraFollows([]string{"post:p1"}); err != nil {
		t.Fatalf("MarkLibraFollows: %v", err)
	}
	got, err = s.FilterNewLibraFollows(keys)
	if err != nil || len(got) != 1 || got[0] != "comment:c1" {
		t.Fatalf("new follow keys = %v, %v", got, err)
	}
	if err := s.PruneLibraFollowsSeen(time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("PruneLibraFollowsSeen: %v", err)
	}
	got, err = s.FilterNewLibraFollows(keys)
	if err != nil || len(got) != 2 {
		t.Fatalf("after prune = %v, %v; want both keys new", got, err)
	}
}
