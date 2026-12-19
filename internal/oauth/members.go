package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Members decides who may use the server: numbers listed by the operator
// (ALLOWED_NUMBERS) plus numbers that joined with a one-time invite code.
// Invite codes are stored hashed, so a copy of the database does not reveal
// the unused ones.
type Members struct {
	db     *sql.DB
	static map[string]bool
	now    func() time.Time
}

// ErrInviteUsed is returned when an invite code is unknown or already used.
var ErrInviteUsed = errors.New("this invite code is invalid or has already been used")

func NewMembers(db *sql.DB, static map[string]bool) *Members {
	return &Members{db: db, static: static, now: time.Now}
}

func (m *Members) Init(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS invites (
			code_hash  TEXT PRIMARY KEY,
			note       TEXT,
			created_at BIGINT,
			used_by    TEXT,
			used_at    BIGINT
		)`,
		`CREATE TABLE IF NOT EXISTS members (
			number      TEXT PRIMARY KEY,
			invite_hash TEXT,
			joined_at   BIGINT
		)`,
	} {
		if _, err := m.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func hashInvite(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

// inviteAlphabet leaves out look-alikes (0/O, 1/l/I) so codes survive being
// read out or retyped.
const inviteAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

func newInviteCode() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = inviteAlphabet[int(c)%len(inviteAlphabet)]
	}
	return string(out[:4]) + "-" + string(out[4:8]) + "-" + string(out[8:12]) + "-" + string(out[12:])
}

// CreateInvite stores a new one-time invite and returns its code. The code
// itself is not kept, so it can only be shown now.
func (m *Members) CreateInvite(ctx context.Context, note string) (string, error) {
	code := newInviteCode()
	_, err := m.db.ExecContext(ctx, `INSERT INTO invites (code_hash, note, created_at) VALUES ($1,$2,$3)`,
		hashInvite(code), note, m.now().UnixMilli())
	return code, err
}

// UsableInvite reports the hash of code if it exists and has not been used.
func (m *Members) UsableInvite(ctx context.Context, code string) (string, bool) {
	h := hashInvite(code)
	var n int
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM invites WHERE code_hash=$1 AND used_by IS NULL`, h).Scan(&n)
	return h, err == nil && n == 1
}

// Join uses up the invite and makes number a member, in one transaction, so
// one code admits exactly one number however many people race on it.
func (m *Members) Join(ctx context.Context, inviteHash, number string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := m.now().UnixMilli()
	res, err := tx.ExecContext(ctx, `UPDATE invites SET used_by=$1, used_at=$2 WHERE code_hash=$3 AND used_by IS NULL`,
		number, now, inviteHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrInviteUsed
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM members WHERE number=$1`, number); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO members (number, invite_hash, joined_at) VALUES ($1,$2,$3)`,
		number, inviteHash, now); err != nil {
		return err
	}
	return tx.Commit()
}

// IsMember reports whether number may use the server.
func (m *Members) IsMember(ctx context.Context, number string) bool {
	if m.static[number] {
		return true
	}
	var n int
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM members WHERE number=$1`, number).Scan(&n)
	return err == nil && n == 1
}

// RemoveMember takes number's access away. It reports whether it was a
// member; numbers from ALLOWED_NUMBERS are only removed by editing that list.
func (m *Members) RemoveMember(ctx context.Context, number string) (bool, error) {
	res, err := m.db.ExecContext(ctx, `DELETE FROM members WHERE number=$1`, number)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Report lists invites and members for the operator, one line each.
func (m *Members) Report(ctx context.Context) ([]string, error) {
	var out []string
	rows, err := m.db.QueryContext(ctx, `SELECT code_hash, COALESCE(note,''), COALESCE(created_at,0), COALESCE(used_by,''), COALESCE(used_at,0) FROM invites ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h, note, by string
		var created, used int64
		if err := rows.Scan(&h, &note, &created, &by, &used); err != nil {
			return nil, err
		}
		state := "unused"
		if by != "" {
			state = "used by " + by + " on " + day(used)
		}
		out = append(out, fmt.Sprintf("invite %s…  created %s  %s  %s", h[:8], day(created), state, note))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows2, err := m.db.QueryContext(ctx, `SELECT number, COALESCE(joined_at,0) FROM members ORDER BY joined_at`)
	if err != nil {
		return nil, err
	}
	defer rows2.Close()
	for rows2.Next() {
		var number string
		var joined int64
		if err := rows2.Scan(&number, &joined); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("member %s  joined %s", number, day(joined)))
	}
	for n := range m.static {
		out = append(out, fmt.Sprintf("member %s  (server config: ALLOWED_NUMBERS or ADMIN_NUMBERS)", n))
	}
	return out, rows2.Err()
}

func day(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02")
}
