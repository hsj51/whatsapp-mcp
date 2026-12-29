// Package store is our own message/chat history — whatsmeow keeps none, so we
// persist what we need from events (events.Message / events.HistorySync) to back
// the find_chats / find_messages / find_contacts tools.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	_ "github.com/lib/pq"  // postgres driver ("postgres")
	_ "modernc.org/sqlite" // pure-Go sqlite driver ("sqlite"), no CGO
)

// Store wraps a *sql.DB and knows which dialect it is (for placeholder rebinding).
type Store struct {
	db   *sql.DB
	isPG bool
}

// Pool limits for Postgres. The database allows 400 connections and is shared
// with other services, so these are sized for headroom rather than to the cap:
// eight linked accounts replaying history, plus this server's own queries, stay
// comfortably inside them.
const (
	// waMaxOpenConns is the larger share because whatsmeow needs a connection
	// inside the code path that receives messages.
	waMaxOpenConns  = 40
	waMaxIdleConns  = 10
	appMaxOpenConns = 15
	appMaxIdleConns = 5

	connMaxLifetime = 30 * time.Minute
	connMaxIdleTime = 5 * time.Minute
)

// Open opens the application store and the handle whatsmeow will use.
//
// On Postgres those are two separate pools over the same database, deliberately.
// whatsmeow needs a connection inside its serial node handler — the code path
// that receives messages — so a single shared pool lets this server's own
// queries starve message reception: exhaust it with tool calls and whatsmeow
// stops answering the socket until one frees up. Separate pools mean neither
// side can take the other down, and each is sized for its own work.
//
// SQLite keeps one handle: there is no connection limit to divide, and a second
// pool would only add file-lock contention.
func Open(dbURL string, isPG bool) (*Store, *sql.DB, error) {
	driver := "sqlite"
	if isPG {
		driver = "postgres"
	}
	appDB, err := openPool(driver, dbURL, isPG, appMaxOpenConns, appMaxIdleConns)
	if err != nil {
		return nil, nil, err
	}
	st := &Store{db: appDB, isPG: isPG}
	if !isPG {
		return st, appDB, nil
	}
	waDB, err := openPool(driver, dbURL, isPG, waMaxOpenConns, waMaxIdleConns)
	if err != nil {
		return nil, nil, err
	}
	return st, waDB, nil
}

// openPool opens one connection pool and verifies it can reach the database.
func openPool(driver, dsn string, bound bool, maxOpen, maxIdle int) (*sql.DB, error) {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", driver, err)
	}
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping %s: %w", driver, err)
	}
	if bound {
		db.SetMaxOpenConns(maxOpen)
		db.SetMaxIdleConns(maxIdle)
		db.SetConnMaxLifetime(connMaxLifetime)
		db.SetConnMaxIdleTime(connMaxIdleTime)
	}
	return db, nil
}

// SaveChatNames records display names learned for chats that already exist, so
// later listings can render them straight from the database instead of paying a
// WhatsApp round-trip. Chats with no stored messages are skipped — they would
// not show up in a listing anyway — which keeps this write proportional to what
// was actually displayed rather than to the size of the account.
func (s *Store) SaveChatNames(ctx context.Context, account string, names map[string]string) error {
	if len(names) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed
	stmt, err := tx.PrepareContext(ctx, s.reb(
		`UPDATE chats SET name=? WHERE account_jid=? AND jid=? AND COALESCE(name,'')<>?`))
	if err != nil {
		return err
	}
	defer stmt.Close()
	for jid, name := range names {
		if name == "" {
			continue
		}
		if _, err := stmt.ExecContext(ctx, name, account, jid, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ChatName returns the stored display name of one chat, or "" when the chat is
// unknown or still unnamed.
func (s *Store) ChatName(ctx context.Context, account, jid string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, s.reb(
		`SELECT COALESCE(name,'') FROM chats WHERE account_jid=? AND jid=?`), account, jid).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// reb rewrites ? placeholders to $1,$2,... for Postgres; SQLite keeps ?.
func (s *Store) reb(q string) string {
	if !s.isPG {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteString("$")
			fmt.Fprintf(&b, "%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Init creates the schema if absent.
func (s *Store) Init(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS chats (
			account_jid TEXT NOT NULL,
			jid         TEXT NOT NULL,
			name        TEXT,
			last_ts     BIGINT,
			PRIMARY KEY (account_jid, jid)
		)`,
		`CREATE TABLE IF NOT EXISTS messages (
			account_jid TEXT NOT NULL,
			id          TEXT NOT NULL,
			chat_jid    TEXT NOT NULL,
			sender_jid  TEXT,
			from_me     BOOLEAN,
			ts          BIGINT,
			body        TEXT,
			media_type  TEXT,
			PRIMARY KEY (account_jid, id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_chat ON messages(account_jid, chat_jid, ts)`,
		// Accounts WhatsApp unlinked. whatsmeow deletes the device from its own
		// store on logout, so after a restart there is nothing left to say the
		// account ever existed — it just disappears from /healthz. Persisting it
		// here is what lets a dashboard keep reporting needs_repair until a human
		// actually re-pairs.
		`CREATE TABLE IF NOT EXISTS logged_out_accounts (
			account_jid   TEXT PRIMARY KEY,
			logged_out_at BIGINT NOT NULL,
			reason        TEXT
		)`,
		// What people did to a message: reactions, poll votes and receipts. One
		// row per person and kind, so a changed reaction replaces the old one.
		`CREATE TABLE IF NOT EXISTS message_events (
			account_jid TEXT NOT NULL,
			msg_id      TEXT NOT NULL,
			actor       TEXT NOT NULL,
			kind        TEXT NOT NULL,
			value       TEXT NOT NULL,
			ts          BIGINT NOT NULL,
			PRIMARY KEY (account_jid, msg_id, actor, kind)
		)`,
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	}
	for _, c := range [][3]string{
		{"messages", "stored_at", "BIGINT"},
		{"messages", "quoted_id", "TEXT"},
		{"messages", "poll_options", "TEXT"},
		{"messages", "deleted_ts", "BIGINT"},
		{"chats", "read_ts", "BIGINT"},
	} {
		if err := s.ensureColumn(ctx, c[0], c[1], c[2], c[2]); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	}
	// Reads were not tracked before read_ts existed: count those chats as read.
	if _, err := s.db.ExecContext(ctx, `UPDATE chats SET read_ts=COALESCE(last_ts,0) WHERE read_ts IS NULL`); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	if err := s.ensureMediaColumn(ctx); err != nil {
		return fmt.Errorf("init schema (media column): %w", err)
	}
	return nil
}

// ensureMediaColumn adds the `media` column (serialized message proto for media
// messages) to the messages table if it isn't there yet — idempotent on both
// Postgres and SQLite so it upgrades pre-existing databases in place.
func (s *Store) ensureMediaColumn(ctx context.Context) error {
	return s.ensureColumn(ctx, "messages", "media", "BYTEA", "BLOB")
}

// ensureColumn adds a column to table if it is missing (constant names only).
func (s *Store) ensureColumn(ctx context.Context, table, col, pgType, sqliteType string) error {
	if s.isPG {
		_, err := s.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN IF NOT EXISTS `+col+` `+pgType)
		return err
	}
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	has := false
	for rows.Next() {
		var (
			cid, notnull, pk int
			name, ctype      string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == col {
			has = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !has {
		_, err = s.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+col+` `+sqliteType)
		return err
	}
	return nil
}

// Message is one stored message row.
type Message struct {
	ID        string `json:"id"`
	ChatJID   string `json:"chat_jid"`
	SenderJID string `json:"sender_jid"`
	FromMe    bool   `json:"from_me"`
	TS        int64  `json:"ts_millis"`
	Body      string `json:"body"`
	MediaType string `json:"media_type,omitempty"`
	// MediaProto is the serialized whatsmeow message proto (carries the media
	// keys) for media messages, used by DownloadMedia. Never serialized to JSON.
	MediaProto []byte `json:"-"`
	// ChatName is an optional fallback display name (e.g. sender PushName on a
	// 1:1 DM) stored on the chat row only when the chat has no name yet.
	ChatName string `json:"-"`
	// QuotedID is the message this one replies to.
	QuotedID string `json:"quoted_id,omitempty"`
	// PollOptions is a JSON array of the option names of a poll.
	PollOptions string `json:"-"`
	// DeletedTS is when the message was deleted for everyone, 0 if it was not.
	// Its content is kept.
	DeletedTS int64 `json:"deleted_at_millis,omitempty"`
}

const msgCols = `id,chat_jid,COALESCE(sender_jid,''),from_me,COALESCE(ts,0),COALESCE(body,''),COALESCE(media_type,''),COALESCE(quoted_id,''),COALESCE(poll_options,''),COALESCE(deleted_ts,0)`

func (m *Message) fields() []any {
	return []any{&m.ID, &m.ChatJID, &m.SenderJID, &m.FromMe, &m.TS, &m.Body, &m.MediaType, &m.QuotedID, &m.PollOptions, &m.DeletedTS}
}

// readTS is where a chat's read mark starts if m is its first message: our own
// message means we have seen the chat, someone else's is still unread.
func (m *Message) readTS() int64 {
	if m.FromMe {
		return m.TS
	}
	return m.TS - 1
}

// Chat is one stored chat row.
type Chat struct {
	JID    string `json:"jid"`
	Name   string `json:"name"`
	LastTS int64  `json:"last_ts_millis"`
}

// SaveMessage upserts a message and bumps its chat's last-activity timestamp.
func (s *Store) SaveMessage(ctx context.Context, account string, m Message) error {
	up := `INSERT INTO messages (account_jid,id,chat_jid,sender_jid,from_me,ts,body,media_type,media,stored_at,quoted_id,poll_options)
		VALUES (?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''))
		ON CONFLICT (account_jid,id) DO UPDATE SET body=excluded.body, media_type=excluded.media_type,
			media=COALESCE(excluded.media, messages.media),
			quoted_id=COALESCE(excluded.quoted_id, messages.quoted_id),
			poll_options=COALESCE(excluded.poll_options, messages.poll_options)`
	if _, err := s.db.ExecContext(ctx, s.reb(up),
		account, m.ID, m.ChatJID, m.SenderJID, m.FromMe, m.TS, m.Body, m.MediaType, m.MediaProto, time.Now().UnixMilli(), m.QuotedID, m.PollOptions); err != nil {
		return err
	}
	ch := `INSERT INTO chats (account_jid,jid,name,last_ts,read_ts) VALUES (?,?,NULLIF(?,''),?,?)
		ON CONFLICT (account_jid,jid) DO UPDATE SET
			last_ts = CASE WHEN excluded.last_ts > COALESCE(chats.last_ts,0) THEN excluded.last_ts ELSE chats.last_ts END,
			name = CASE WHEN COALESCE(chats.name,'') = '' AND COALESCE(excluded.name,'') <> '' THEN excluded.name ELSE chats.name END,
			read_ts = CASE WHEN chats.read_ts IS NULL OR (? AND excluded.read_ts > chats.read_ts) THEN excluded.read_ts ELSE chats.read_ts END`
	_, err := s.db.ExecContext(ctx, s.reb(ch), account, m.ChatJID, m.ChatName, m.TS, m.readTS(), m.FromMe)
	return err
}

// SavePlaceholder stores a message only if we have never seen that ID. Used for
// messages that failed to decrypt: whatsmeow asks the sender to resend, and the
// real message may land either before or after this call. Plain SaveMessage
// upserts the body, so a late placeholder would overwrite the decrypted text —
// this one leaves an existing row untouched.
func (s *Store) SavePlaceholder(ctx context.Context, account string, m Message) error {
	up := `INSERT INTO messages (account_jid,id,chat_jid,sender_jid,from_me,ts,body,media_type,media,stored_at,quoted_id,poll_options)
		VALUES (?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''))
		ON CONFLICT (account_jid,id) DO NOTHING`
	if _, err := s.db.ExecContext(ctx, s.reb(up),
		account, m.ID, m.ChatJID, m.SenderJID, m.FromMe, m.TS, m.Body, m.MediaType, m.MediaProto, time.Now().UnixMilli(), m.QuotedID, m.PollOptions); err != nil {
		return err
	}
	ch := `INSERT INTO chats (account_jid,jid,last_ts,read_ts) VALUES (?,?,?,?)
		ON CONFLICT (account_jid,jid) DO UPDATE SET last_ts=excluded.last_ts WHERE excluded.last_ts > chats.last_ts`
	_, err := s.db.ExecContext(ctx, s.reb(ch), account, m.ChatJID, m.TS, m.readTS())
	return err
}

// SaveHistoryBatch upserts a batch of historical messages (and their chat
// activity/fallback names) inside a single transaction, scoped strictly to
// `account`. The upsert is idempotent by (account_jid, id) and never clobbers a
// non-empty body or media proto that was already stored (while upgrading any
// undecryptable placeholder with the real text from HistorySync).
func (s *Store) SaveHistoryBatch(ctx context.Context, account string, msgs []Message) error {
	if account == "" || len(msgs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	msgStmt, err := tx.PrepareContext(ctx, s.reb(`
		INSERT INTO messages (account_jid,id,chat_jid,sender_jid,from_me,ts,body,media_type,media,stored_at,quoted_id,poll_options)
		VALUES (?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''))
		ON CONFLICT (account_jid,id) DO UPDATE SET
			chat_jid = excluded.chat_jid,
			body = CASE
				WHEN COALESCE(messages.body,'') = '' OR messages.body = '[mensagem não decifrada — aguardando reenvio do remetente]'
				THEN excluded.body
				ELSE messages.body
			END,
			media_type = COALESCE(NULLIF(messages.media_type,''), excluded.media_type),
			media = COALESCE(messages.media, excluded.media),
			quoted_id = COALESCE(messages.quoted_id, excluded.quoted_id),
			poll_options = COALESCE(messages.poll_options, excluded.poll_options)`))
	if err != nil {
		return err
	}
	defer msgStmt.Close()

	type chatMeta struct {
		lastTS int64
		name   string
	}
	chats := make(map[string]chatMeta, 16)
	for _, m := range msgs {
		if m.ID == "" || m.ChatJID == "" {
			continue
		}
		if _, err := msgStmt.ExecContext(ctx,
			account, m.ID, m.ChatJID, m.SenderJID, m.FromMe, m.TS, m.Body, m.MediaType, m.MediaProto, time.Now().UnixMilli(), m.QuotedID, m.PollOptions,
		); err != nil {
			return err
		}
		cm := chats[m.ChatJID]
		if m.TS > cm.lastTS {
			cm.lastTS = m.TS
		}
		if cm.name == "" && m.ChatName != "" {
			cm.name = m.ChatName
		}
		chats[m.ChatJID] = cm
	}

	if len(chats) > 0 {
		chatStmt, err := tx.PrepareContext(ctx, s.reb(`
			INSERT INTO chats (account_jid,jid,name,last_ts,read_ts) VALUES (?,?,NULLIF(?,''),?,?)
			ON CONFLICT (account_jid,jid) DO UPDATE SET
				last_ts = CASE WHEN excluded.last_ts > COALESCE(chats.last_ts,0) THEN excluded.last_ts ELSE chats.last_ts END,
				name = CASE WHEN COALESCE(chats.name,'') = '' AND COALESCE(excluded.name,'') <> '' THEN excluded.name ELSE chats.name END,
				read_ts = CASE WHEN excluded.read_ts > COALESCE(chats.read_ts,0) THEN excluded.read_ts ELSE chats.read_ts END`))
		if err != nil {
			return err
		}
		defer chatStmt.Close()
		for jid, cm := range chats {
			if _, err := chatStmt.ExecContext(ctx, account, jid, cm.name, cm.lastTS, cm.lastTS); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

// MarkLoggedOut records that WhatsApp unlinked an account, so it survives the
// restart that wipes the in-memory flag (and the whatsmeow device row).
func (s *Store) MarkLoggedOut(ctx context.Context, account, reason string, at time.Time) error {
	q := `INSERT INTO logged_out_accounts (account_jid, logged_out_at, reason) VALUES (?,?,?)
		ON CONFLICT (account_jid) DO UPDATE SET logged_out_at=excluded.logged_out_at, reason=excluded.reason`
	_, err := s.db.ExecContext(ctx, s.reb(q), account, at.UnixMilli(), reason)
	return err
}

// ClearLoggedOut drops the marker once the account is paired again.
func (s *Store) ClearLoggedOut(ctx context.Context, account string) error {
	_, err := s.db.ExecContext(ctx, s.reb(`DELETE FROM logged_out_accounts WHERE account_jid=?`), account)
	return err
}

// LoggedOutAccounts returns every account still awaiting a re-pair.
func (s *Store) LoggedOutAccounts(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT account_jid, logged_out_at FROM logged_out_accounts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var acct string
		var ms int64
		if err := rows.Scan(&acct, &ms); err != nil {
			return nil, err
		}
		out[acct] = time.UnixMilli(ms)
	}
	return out, rows.Err()
}

// BackfillLoggedOut marks accounts that still hold a valid OAuth refresh token
// but no longer have a whatsmeow device, recording them as unlinked at `at`.
//
// It exists for accounts WhatsApp unlinked *before* this table existed:
// whatsmeow had already deleted the device row, so nothing else remembers them
// and /healthz would report needs_repair: 0 while the account is in fact dead.
// Having paired is what the surviving refresh token proves. Rows already
// present are left alone, so a real logout timestamp is never overwritten by
// this estimate. Returns the accounts it marked.
func (s *Store) BackfillLoggedOut(ctx context.Context, liveAccounts []string, at time.Time) ([]string, error) {
	live := map[string]bool{}
	for _, a := range liveAccounts {
		live[a] = true
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT sub FROM oauth_refresh_tokens WHERE sub IS NOT NULL AND sub <> ''`)
	if err != nil {
		// No OAuth table (stdio mode): nothing to backfill, not an error.
		return nil, nil
	}
	var subs []string
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			rows.Close()
			return nil, err
		}
		subs = append(subs, sub)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var marked []string
	for _, sub := range subs {
		if live[sub] {
			continue
		}
		q := `INSERT INTO logged_out_accounts (account_jid, logged_out_at, reason) VALUES (?,?,?)
			ON CONFLICT (account_jid) DO NOTHING`
		res, err := s.db.ExecContext(ctx, s.reb(q), sub, at.UnixMilli(), "detected at startup: token without device")
		if err != nil {
			return marked, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			marked = append(marked, sub)
		}
	}
	sort.Strings(marked)
	return marked, nil
}

// GetMedia returns the stored media proto (and media_type) for a message by ID.
// A nil/empty result means the message has no downloadable media stored.
func (s *Store) GetMedia(ctx context.Context, account, msgID string) ([]byte, string, error) {
	if account == "" || msgID == "" {
		return nil, "", nil
	}
	var (
		media []byte
		mtype sql.NullString
	)
	err := s.db.QueryRowContext(ctx, s.reb(
		`SELECT media, COALESCE(media_type,'') FROM messages WHERE account_jid=? AND id=?`),
		account, msgID).Scan(&media, &mtype)
	if err == sql.ErrNoRows {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return media, mtype.String, nil
}

// GetMessage returns one stored message with its media proto, or nil if account
// has no message with that id.
func (s *Store) GetMessage(ctx context.Context, account, msgID string) (*Message, error) {
	var m Message
	err := s.db.QueryRowContext(ctx, s.reb(
		`SELECT `+msgCols+`,media
		 FROM messages WHERE account_jid=? AND id=?`), account, msgID).
		Scan(append(m.fields(), &m.MediaProto)...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// ListChats returns chats for an account, most-recent first.
func (s *Store) ListChats(ctx context.Context, account string, limit int) ([]Chat, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, s.reb(
		`SELECT jid, COALESCE(name,''), COALESCE(last_ts,0) FROM chats WHERE account_jid=? ORDER BY last_ts DESC LIMIT ?`),
		account, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		if err := rows.Scan(&c.JID, &c.Name, &c.LastTS); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListMessages returns messages in a chat, most-recent first.
func (s *Store) ListMessages(ctx context.Context, account, chatJID string, limit int) ([]Message, error) {
	return s.ListMessagesForJIDs(ctx, account, []string{chatJID}, limit)
}

// ListMessagesForJIDs returns messages across one or more equivalent JIDs for a
// single chat (e.g. a contact's @s.whatsapp.net and @lid JIDs), scoped strictly
// to `account`, most-recent first.
func (s *Store) ListMessagesForJIDs(ctx context.Context, account string, chatJIDs []string, limit int) ([]Message, error) {
	if account == "" || len(chatJIDs) == 0 {
		return []Message{}, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	ph := make([]string, len(chatJIDs))
	args := make([]any, 0, len(chatJIDs)+2)
	args = append(args, account)
	for i, j := range chatJIDs {
		ph[i] = "?"
		args = append(args, j)
	}
	args = append(args, limit)
	q := `SELECT ` + msgCols + `
	      FROM messages
	      WHERE account_jid=? AND chat_jid IN (` + strings.Join(ph, ",") + `)
	      ORDER BY ts DESC, id DESC LIMIT ?`
	return s.queryMessages(ctx, q, args)
}

func (s *Store) queryMessages(ctx context.Context, q string, args []any) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, s.reb(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		if err := rows.Scan(m.fields()...); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMessagesBefore deletes stored messages sent before tsMillis that were
// stored before storedBefore (rows from before stored_at existed count as
// stored long ago), and reports how many went.
func (s *Store) DeleteMessagesBefore(ctx context.Context, tsMillis, storedBefore int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.reb(`DELETE FROM messages WHERE ts < ? AND COALESCE(stored_at,0) < ?`), tsMillis, storedBefore)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, s.reb(`DELETE FROM message_events WHERE ts < ? AND NOT EXISTS
		(SELECT 1 FROM messages m WHERE m.account_jid=message_events.account_jid AND m.id=message_events.msg_id)`), tsMillis); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OldestMessage returns the oldest stored message across `chatJIDs` for
// `account` (used as the anchor for BuildHistorySyncRequest), or nil if none.
func (s *Store) OldestMessage(ctx context.Context, account string, chatJIDs []string) (*Message, error) {
	if account == "" || len(chatJIDs) == 0 {
		return nil, nil
	}
	ph := make([]string, len(chatJIDs))
	args := make([]any, 0, len(chatJIDs)+1)
	args = append(args, account)
	for i, j := range chatJIDs {
		ph[i] = "?"
		args = append(args, j)
	}
	q := `SELECT id,chat_jid,COALESCE(sender_jid,''),from_me,COALESCE(ts,0),COALESCE(body,''),COALESCE(media_type,'')
	      FROM messages
	      WHERE account_jid=? AND chat_jid IN (` + strings.Join(ph, ",") + `)
	      ORDER BY ts ASC, id ASC LIMIT 1`
	var m Message
	err := s.db.QueryRowContext(ctx, s.reb(q), args...).Scan(
		&m.ID, &m.ChatJID, &m.SenderJID, &m.FromMe, &m.TS, &m.Body, &m.MediaType,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// LatestPerChat returns the most recent message of each of the given chats in a
// single query, so a chat list can render preview lines without one round-trip
// per row.
func (s *Store) LatestPerChat(ctx context.Context, account string, chatJIDs []string) (map[string]Message, error) {
	out := make(map[string]Message, len(chatJIDs))
	if len(chatJIDs) == 0 {
		return out, nil
	}
	// Build an IN list with placeholders; reb() renumbers them for Postgres.
	ph := make([]string, len(chatJIDs))
	args := make([]any, 0, len(chatJIDs)+1)
	args = append(args, account)
	for i, j := range chatJIDs {
		ph[i] = "?"
		args = append(args, j)
	}
	q := `SELECT m.id, m.chat_jid, COALESCE(m.sender_jid,''), m.from_me, COALESCE(m.ts,0),
	             COALESCE(m.body,''), COALESCE(m.media_type,''), COALESCE(m.deleted_ts,0)
	      FROM messages m
	      JOIN (SELECT chat_jid, MAX(ts) AS ts FROM messages
	            WHERE account_jid=? AND chat_jid IN (` + strings.Join(ph, ",") + `)
	            GROUP BY chat_jid) latest
	        ON latest.chat_jid = m.chat_jid AND latest.ts = m.ts
	      WHERE m.account_jid = ?`
	args = append(args, account)
	rows, err := s.db.QueryContext(ctx, s.reb(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.ChatJID, &m.SenderJID, &m.FromMe, &m.TS, &m.Body, &m.MediaType, &m.DeletedTS); err != nil {
			return nil, err
		}
		out[m.ChatJID] = m
	}
	return out, rows.Err()
}

// DB exposes the underlying handle (for sharing with whatsmeow's Postgres store).
func (s *Store) DB() *sql.DB { return s.db }
