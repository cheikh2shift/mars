package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/mars-mail/mars/internal/marc"
	_ "modernc.org/sqlite"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return s
}

func TestStoreMARCCursorAndCooldown(t *testing.T) {
	st := openTestStore(t)

	rule := &marc.MARC{
		Name:     "Support Triage",
		Slug:     "support-triage",
		Keywords: []string{"invoice", "billing"},
		Enabled:  true,
	}
	if err := st.UpsertMARC(rule, "/tmp/support-triage.marc"); err != nil {
		t.Fatalf("UpsertMARC: %v", err)
	}

	list, err := st.ListMARCs()
	if err != nil || len(list) != 1 || list[0].Slug != "support-triage" {
		t.Fatalf("unexpected MARC list: %+v err=%v", list, err)
	}

	cur, err := st.GetCursor("imap", "imap.example.com", "INBOX")
	if err != nil || cur.LastUID != 0 {
		t.Fatalf("expected empty cursor, got %+v err=%v", cur, err)
	}
	cur.LastUID = 42
	cur.UIDValidity = 999
	cur.LastMessageID = "<abc@example.com>"
	if err := st.SaveCursor(cur); err != nil {
		t.Fatalf("SaveCursor: %v", err)
	}
	gotCur, err := st.GetCursor("imap", "imap.example.com", "INBOX")
	if err != nil || gotCur.LastUID != 42 || gotCur.UIDValidity != 999 {
		t.Fatalf("unexpected saved cursor: %+v err=%v", gotCur, err)
	}

	replied, err := st.WasReplied("support-triage", "alice@example.com", 24)
	if err != nil || replied {
		t.Fatalf("expected not replied yet, got %v err=%v", replied, err)
	}

	if err := st.LogReply("support-triage", "alice@example.com", 42); err != nil {
		t.Fatalf("LogReply: %v", err)
	}
	replied, err = st.WasReplied("support-triage", "alice@example.com", 24)
	if err != nil || !replied {
		t.Fatalf("expected cooldown active, got %v err=%v", replied, err)
	}

	// Simulate an expired cooldown entry
	_, err = st.db.Exec(`UPDATE reply_logs SET sent_at = ?`, time.Now().UTC().Add(-48*time.Hour).Format(time.RFC3339))
	if err != nil {
		t.Fatalf("backdate reply_logs: %v", err)
	}
	replied, err = st.WasReplied("support-triage", "alice@example.com", 24)
	if err != nil || replied {
		t.Fatalf("expected expired cooldown to allow reply, got %v err=%v", replied, err)
	}

	if err := st.DeleteMARC("support-triage"); err != nil {
		t.Fatalf("DeleteMARC: %v", err)
	}
	list, _ = st.ListMARCs()
	if len(list) != 0 {
		t.Fatalf("expected 0 MARCs after delete, got %d", len(list))
	}
}
