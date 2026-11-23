package store

import (
	"database/sql"
	"path/filepath"
	"time"

	"github.com/mars-mail/mars/internal/config"
	_ "modernc.org/sqlite"
)

type CachedMessage struct {
	Protocol  string
	Host      string
	Mailbox   string
	UID       uint32
	MessageID string
	From      string
	Subject   string
	Body      string
}

type CacheStore struct {
	db *sql.DB
}

func OpenCache() (*CacheStore, error) {
	dir, err := config.MarsHomeDir()
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "cache.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	cs := &CacheStore{db: db}
	if err := cs.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return cs, nil
}

func (cs *CacheStore) Close() error { return cs.db.Close() }

func (cs *CacheStore) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS cached_messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	protocol TEXT NOT NULL,
	host TEXT NOT NULL,
	mailbox TEXT NOT NULL,
	uid INTEGER NOT NULL,
	message_id TEXT NOT NULL,
	from_email TEXT NOT NULL,
	subject TEXT NOT NULL,
	body TEXT NOT NULL,
	cached_at TEXT NOT NULL,
	UNIQUE(protocol, host, mailbox, uid)
);`
	_, err := cs.db.Exec(schema)
	return err
}

func (cs *CacheStore) Put(protocol, host, mailbox string, msg CachedMessage) error {
	_, err := cs.db.Exec(`
		INSERT INTO cached_messages (protocol, host, mailbox, uid, message_id, from_email, subject, body, cached_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(protocol, host, mailbox, uid) DO UPDATE SET
			message_id = excluded.message_id,
			from_email = excluded.from_email,
			subject = excluded.subject,
			body = excluded.body,
			cached_at = excluded.cached_at`,
		protocol, host, mailbox, msg.UID, msg.MessageID, msg.From, msg.Subject, msg.Body, time.Now().UTC().Format(time.RFC3339),
	)
	return err
}

func (cs *CacheStore) Get(protocol, host, mailbox string, uid uint32) (*CachedMessage, error) {
	row := cs.db.QueryRow(`
		SELECT message_id, from_email, subject, body FROM cached_messages
		WHERE protocol = ? AND host = ? AND mailbox = ? AND uid = ?`,
		protocol, host, mailbox, uid,
	)
	var m CachedMessage
	m.Protocol = protocol
	m.Host = host
	m.Mailbox = mailbox
	m.UID = uid
	err := row.Scan(&m.MessageID, &m.From, &m.Subject, &m.Body)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (cs *CacheStore) ListAfterUID(protocol, host, mailbox string, afterUID uint32) ([]CachedMessage, error) {
	rows, err := cs.db.Query(`
		SELECT uid, message_id, from_email, subject, body FROM cached_messages
		WHERE protocol = ? AND host = ? AND mailbox = ? AND uid > ?
		ORDER BY uid ASC`,
		protocol, host, mailbox, afterUID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []CachedMessage
	for rows.Next() {
		var m CachedMessage
		m.Protocol = protocol
		m.Host = host
		m.Mailbox = mailbox
		if err := rows.Scan(&m.UID, &m.MessageID, &m.From, &m.Subject, &m.Body); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
