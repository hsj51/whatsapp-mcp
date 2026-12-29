package store

import (
	"context"
	"strings"
	"time"
)

// Kinds of Event.
const (
	EventReaction  = "reaction" // Value: the emoji, "" once removed
	EventVote      = "vote"     // Value: comma-separated hex SHA-256 of the chosen options
	EventDelivered = "delivered"
	EventRead      = "read"
	EventPlayed    = "played"
)

// ActorMe is the Actor of what the account itself did.
const ActorMe = "me"

// Event is something a person did to a message.
type Event struct {
	MsgID string
	Actor string // JID without device, or ActorMe
	Kind  string
	Value string
	TS    int64
}

// SaveEvents upserts events; for the same person and kind the newest wins.
func (s *Store) SaveEvents(ctx context.Context, account string, evs []Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range evs {
		if _, err := tx.ExecContext(ctx, s.reb(`INSERT INTO message_events (account_jid,msg_id,actor,kind,value,ts)
			VALUES (?,?,?,?,?,?) ON CONFLICT (account_jid,msg_id,actor,kind) DO UPDATE SET
			value=excluded.value, ts=excluded.ts WHERE excluded.ts >= message_events.ts`),
			account, e.MsgID, e.Actor, e.Kind, e.Value, e.TS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Events returns the events of the given messages, oldest first, by message id.
func (s *Store) Events(ctx context.Context, account string, msgIDs []string) (map[string][]Event, error) {
	out := map[string][]Event{}
	if len(msgIDs) == 0 {
		return out, nil
	}
	in, args := inList(msgIDs)
	rows, err := s.db.QueryContext(ctx, s.reb(`SELECT msg_id,actor,kind,value,ts FROM message_events
		WHERE account_jid=? AND msg_id IN `+in+` ORDER BY ts, actor`), append([]any{account}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.MsgID, &e.Actor, &e.Kind, &e.Value, &e.TS); err != nil {
			return nil, err
		}
		out[e.MsgID] = append(out[e.MsgID], e)
	}
	return out, rows.Err()
}

// MessagesByID returns the stored messages among ids.
func (s *Store) MessagesByID(ctx context.Context, account string, ids []string) ([]Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	in, args := inList(ids)
	return s.queryMessages(ctx, `SELECT `+msgCols+` FROM messages WHERE account_jid=? AND id IN `+in, append([]any{account}, args...))
}

// EditBody changes the text of a stored message.
func (s *Store) EditBody(ctx context.Context, account, msgID, body string) error {
	_, err := s.db.ExecContext(ctx, s.reb(`UPDATE messages SET body=? WHERE account_jid=? AND id=?`), body, account, msgID)
	return err
}

// MarkDeleted records that a message was deleted for everyone. The message
// itself stays readable.
func (s *Store) MarkDeleted(ctx context.Context, account, msgID string, ts int64) error {
	_, err := s.db.ExecContext(ctx, s.reb(`UPDATE messages SET deleted_ts=? WHERE account_jid=? AND id=? AND deleted_ts IS NULL`), ts, account, msgID)
	return err
}

// DropPlaceholder removes the "could not decrypt" row of msgID, once the real
// message turned out to carry nothing to show.
func (s *Store) DropPlaceholder(ctx context.Context, account, msgID, placeholder string) error {
	_, err := s.db.ExecContext(ctx, s.reb(`DELETE FROM messages WHERE account_jid=? AND id=? AND body=?`), account, msgID, placeholder)
	return err
}

// MarkChatRead moves the read mark of a chat (all its JIDs) up to ts.
func (s *Store) MarkChatRead(ctx context.Context, account string, chatJIDs []string, ts int64) error {
	if len(chatJIDs) == 0 {
		return nil
	}
	in, args := inList(chatJIDs)
	_, err := s.db.ExecContext(ctx, s.reb(`UPDATE chats SET read_ts=? WHERE account_jid=? AND COALESCE(read_ts,0) < ? AND jid IN `+in),
		append([]any{ts, account, ts}, args...)...)
	return err
}

// UnreadCounts returns how many messages from others came after the read mark,
// for every chat that has any.
func (s *Store) UnreadCounts(ctx context.Context, account string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, s.reb(`SELECT m.chat_jid, COUNT(*) FROM chats c
		JOIN messages m ON m.account_jid=c.account_jid AND m.chat_jid=c.jid AND m.ts > c.read_ts
		WHERE c.account_jid=? AND c.last_ts > c.read_ts AND NOT m.from_me
			AND (COALESCE(m.body,'') <> '' OR COALESCE(m.media_type,'') <> '')
		GROUP BY m.chat_jid`), account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var jid string
		var n int
		if err := rows.Scan(&jid, &n); err != nil {
			return nil, err
		}
		out[jid] = n
	}
	return out, rows.Err()
}

// Search filters stored messages; zero fields do not filter.
type Search struct {
	Text       string   // every word must appear, in any order and case
	ChatJIDs   []string // equivalent JIDs of one chat
	SenderJIDs []string // equivalent JIDs of one person, without device
	FromMe     bool     // only messages the account sent
	MediaType  string
	After      time.Time // inclusive
	Before     time.Time // exclusive
	Limit      int
}

// SearchMessages returns the messages that match q, newest first.
func (s *Store) SearchMessages(ctx context.Context, account string, q Search) ([]Message, error) {
	where, args := []string{"account_jid=?", "(COALESCE(body,'') <> '' OR COALESCE(media_type,'') <> '')"}, []any{account}
	add := func(cond string, a ...any) { where, args = append(where, cond), append(args, a...) }
	for _, w := range strings.Fields(q.Text) {
		// Databases only lower ASCII reliably, so also try the word as typed.
		add(`(LOWER(body) LIKE ? ESCAPE '\' OR body LIKE ? ESCAPE '\')`, "%"+escapeLike(strings.ToLower(w))+"%", "%"+escapeLike(w)+"%")
	}
	if len(q.ChatJIDs) > 0 {
		in, a := inList(q.ChatJIDs)
		add("chat_jid IN "+in, a...)
	}
	if len(q.SenderJIDs) > 0 {
		var or []string
		var a []any
		for _, j := range q.SenderJIDs { // stored senders may carry a device: user:7@server
			user, server, _ := strings.Cut(j, "@")
			or = append(or, `sender_jid=? OR sender_jid LIKE ? ESCAPE '\'`)
			a = append(a, j, escapeLike(user)+":%@"+escapeLike(server))
		}
		add("("+strings.Join(or, " OR ")+")", a...)
	}
	if q.FromMe {
		add("from_me")
	}
	if q.MediaType != "" {
		add("media_type=?", q.MediaType)
	}
	if !q.After.IsZero() {
		add("ts >= ?", q.After.UnixMilli())
	}
	if !q.Before.IsZero() {
		add("ts < ?", q.Before.UnixMilli())
	}
	return s.queryMessages(ctx, `SELECT `+msgCols+` FROM messages WHERE `+strings.Join(where, " AND ")+
		` ORDER BY ts DESC, id DESC LIMIT ?`, append(args, q.Limit))
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// inList returns "(?,?,…)" and its arguments.
func inList(items []string) (string, []any) {
	args := make([]any, len(items))
	for i, it := range items {
		args[i] = it
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?,", len(items)), ",") + ")", args
}

// DeleteChat removes a chat and its messages up to ts, for every given JID.
func (s *Store) DeleteChat(ctx context.Context, account string, chatJIDs []string, ts int64) error {
	if len(chatJIDs) == 0 {
		return nil
	}
	in, args := inList(chatJIDs)
	args = append([]any{account, ts}, args...)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM message_events WHERE account_jid=? AND msg_id IN (SELECT m.id FROM messages m
			WHERE m.account_jid=message_events.account_jid AND m.ts <= ? AND m.chat_jid IN ` + in + `)`,
		`DELETE FROM messages WHERE account_jid=? AND ts <= ? AND chat_jid IN ` + in,
		`DELETE FROM chats WHERE account_jid=? AND COALESCE(last_ts,0) <= ? AND jid IN ` + in,
	} {
		if _, err := tx.ExecContext(ctx, s.reb(q), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
