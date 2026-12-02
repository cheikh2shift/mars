package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/mars-mail/mars/internal/config"
	"github.com/mars-mail/mars/internal/marc"
	_ "modernc.org/sqlite"
)

type MARCRecord struct {
	Slug      string
	Name      string
	FilePath  string
	Keywords  []string
	Enabled   bool
	UpdatedAt time.Time
}

type FetchCursor struct {
	MarcSlug      string
	Protocol      string
	Host          string
	Mailbox       string
	LastUID       uint32
	UIDValidity   uint32
	LastMessageID string
	UpdatedAt     time.Time
}

type Store struct {
	db *sql.DB
}

func Open() (*Store, error) {
	dir, err := config.MarsHomeDir()
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "mars.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS marcs (
	slug TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	file_path TEXT NOT NULL,
	keywords_json TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS fetch_cursors (
	key TEXT PRIMARY KEY,
	marc_slug TEXT NOT NULL DEFAULT '',
	protocol TEXT NOT NULL,
	host TEXT NOT NULL,
	mailbox TEXT NOT NULL,
	last_uid INTEGER NOT NULL DEFAULT 0,
	uid_validity INTEGER NOT NULL DEFAULT 0,
	last_message_id TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS reply_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	marc_slug TEXT NOT NULL,
	recipient_email TEXT NOT NULL,
	message_uid INTEGER NOT NULL,
	sent_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS mass_email_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	csv_path TEXT NOT NULL,
	recipient_email TEXT NOT NULL,
	subject TEXT NOT NULL,
	sent_at TEXT NOT NULL
);`
	_, err := s.db.Exec(schema)
	return err
}

func (s *Store) UpsertMARC(m *marc.MARC, filePath string) error {
	kwBytes, _ := json.Marshal(m.Keywords)
	enabled := 0
	if m.Enabled {
		enabled = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO marcs (slug, name, file_path, keywords_json, enabled, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(slug) DO UPDATE SET
			name = excluded.name,
			file_path = excluded.file_path,
			keywords_json = excluded.keywords_json,
			enabled = excluded.enabled,
			updated_at = excluded.updated_at`,
		m.Slug, m.Name, filePath, string(kwBytes), enabled, time.Now().UTC().Format(time.RFC3339),
	)
	return err
}

func (s *Store) DeleteMARC(slug string) error {
	_, err := s.db.Exec(`DELETE FROM marcs WHERE slug = ?`, slug)
	_, _ = s.db.Exec(`DELETE FROM fetch_cursors WHERE marc_slug = ?`, slug)
	_, _ = s.db.Exec(`DELETE FROM reply_logs WHERE marc_slug = ?`, slug)
	return err
}

func (s *Store) ListMARCs() ([]MARCRecord, error) {
	rows, err := s.db.Query(`SELECT slug, name, file_path, keywords_json, enabled, updated_at FROM marcs ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MARCRecord
	for rows.Next() {
		var r MARCRecord
		var kwJSON, ts string
		var enabled int
		if err := rows.Scan(&r.Slug, &r.Name, &r.FilePath, &kwJSON, &enabled, &ts); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(kwJSON), &r.Keywords)
		r.Enabled = enabled == 1
		r.UpdatedAt, _ = time.Parse(time.RFC3339, ts)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetCursor(marcSlug, protocol, host, mailbox string) (FetchCursor, error) {
	key := marcSlug + "|" + protocol + "|" + host + "|" + mailbox
	row := s.db.QueryRow(`SELECT marc_slug, protocol, host, mailbox, last_uid, uid_validity, last_message_id, updated_at FROM fetch_cursors WHERE key = ?`, key)
	var c FetchCursor
	var ts string
	err := row.Scan(&c.MarcSlug, &c.Protocol, &c.Host, &c.Mailbox, &c.LastUID, &c.UIDValidity, &c.LastMessageID, &ts)
	if err == sql.ErrNoRows {
		return FetchCursor{MarcSlug: marcSlug, Protocol: protocol, Host: host, Mailbox: mailbox}, nil
	}
	if err != nil {
		return c, err
	}
	c.UpdatedAt, _ = time.Parse(time.RFC3339, ts)
	return c, nil
}

func (s *Store) SaveCursor(c FetchCursor) error {
	key := c.MarcSlug + "|" + c.Protocol + "|" + c.Host + "|" + c.Mailbox
	_, err := s.db.Exec(`
		INSERT INTO fetch_cursors (key, marc_slug, protocol, host, mailbox, last_uid, uid_validity, last_message_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			last_uid = excluded.last_uid,
			uid_validity = excluded.uid_validity,
			last_message_id = excluded.last_message_id,
			updated_at = excluded.updated_at`,
		key, c.MarcSlug, c.Protocol, c.Host, c.Mailbox, c.LastUID, c.UIDValidity, c.LastMessageID, time.Now().UTC().Format(time.RFC3339),
	)
	return err
}

func (s *Store) WasReplied(marcSlug, recipientEmail string, cooldownHours int) (bool, error) {
	var sentAt string
	err := s.db.QueryRow(
		`SELECT sent_at FROM reply_logs WHERE marc_slug = ? AND recipient_email = ? ORDER BY id DESC LIMIT 1`,
		marcSlug, recipientEmail,
	).Scan(&sentAt)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cooldownHours <= 0 {
		return true, nil
	}
	t, parseErr := time.Parse(time.RFC3339, sentAt)
	if parseErr != nil {
		return true, nil
	}
	return time.Since(t) < time.Duration(cooldownHours)*time.Hour, nil
}

func (s *Store) LogReply(marcSlug, recipientEmail string, uid uint32) error {
	_, err := s.db.Exec(`INSERT INTO reply_logs (marc_slug, recipient_email, message_uid, sent_at) VALUES (?, ?, ?, ?)`,
		marcSlug, recipientEmail, uid, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) CountReplies() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM reply_logs`).Scan(&count)
	return count, err
}

func (s *Store) CountRepliesForMARC(marcSlug string) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM reply_logs WHERE marc_slug = ?`, marcSlug).Scan(&count)
	return count, err
}

func (s *Store) LogMassEmail(csvPath, recipientEmail, subject string) error {
	_, err := s.db.Exec(`INSERT INTO mass_email_logs (csv_path, recipient_email, subject, sent_at) VALUES (?, ?, ?, ?)`,
		csvPath, recipientEmail, subject, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) CountMassEmails() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM mass_email_logs`).Scan(&count)
	return count, err
}
