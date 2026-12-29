package wa

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

// This file handles what happens to a message after it was sent: reactions,
// poll votes, edits, deletions and receipts. They arrive as messages of their
// own but belong to the one they point at.

// noteActivity queues the change v makes to another message and reports whether
// v was such a change (or other protocol traffic) rather than a message.
func (m *Manager) noteActivity(acct string, cli *whatsmeow.Client, v *events.Message) bool {
	actor := v.Info.Sender.ToNonAD().String()
	if v.Info.IsFromMe {
		actor = appstore.ActorMe
	}
	event := func(ctx context.Context, key *waCommon.MessageKey, kind, value string) error {
		return m.saveEvents(ctx, acct, v.Info.Chat, []appstore.Event{{
			MsgID: key.GetID(), Actor: actor, Kind: kind, Value: value, TS: v.Info.Timestamp.UnixMilli()}})
	}
	msg := v.Message
	switch {
	case msg.GetReactionMessage() != nil:
		r := msg.GetReactionMessage()
		m.enqueueWork(acct, func(ctx context.Context) error {
			return event(ctx, r.GetKey(), appstore.EventReaction, r.GetText())
		})
	case msg.GetEncReactionMessage() != nil:
		m.enqueueWork(acct, func(ctx context.Context) error {
			r, err := cli.DecryptReaction(ctx, v)
			if err != nil {
				return err
			}
			return event(ctx, msg.GetEncReactionMessage().GetTargetMessageKey(), appstore.EventReaction, r.GetText())
		})
	case msg.GetPollUpdateMessage() != nil:
		m.enqueueWork(acct, func(ctx context.Context) error {
			vote, err := cli.DecryptPollVote(ctx, v)
			if errors.Is(err, whatsmeow.ErrOriginalMessageSecretNotFound) {
				return nil // a poll from before this device was linked
			}
			if err != nil {
				return err
			}
			return event(ctx, msg.GetPollUpdateMessage().GetPollCreationMessageKey(), appstore.EventVote, voteValue(vote.GetSelectedOptions()))
		})
	case msg.GetProtocolMessage() != nil:
		pm := msg.GetProtocolMessage()
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			m.enqueueWork(acct, func(ctx context.Context) error {
				return m.changeMessage(ctx, acct, v.Info, pm.GetKey().GetID(), func() error {
					return m.store.MarkDeleted(ctx, acct, pm.GetKey().GetID(), v.Info.Timestamp.UnixMilli())
				})
			})
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			m.enqueueWork(acct, func(ctx context.Context) error {
				return m.changeMessage(ctx, acct, v.Info, pm.GetKey().GetID(), func() error {
					return m.store.EditBody(ctx, acct, pm.GetKey().GetID(), messageText(pm.GetEditedMessage()))
				})
			})
		}
	default:
		return false
	}
	return true
}

func voteValue(hashes [][]byte) string {
	out := make([]string, len(hashes))
	for i, h := range hashes {
		out[i] = hex.EncodeToString(h)
	}
	return strings.Join(out, ",")
}

// changeMessage runs apply if the person behind info may change message id:
// its author, or an admin deleting it from a group.
func (m *Manager) changeMessage(ctx context.Context, acct string, info types.MessageInfo, id string, apply func() error) error {
	stored, err := m.store.GetMessage(ctx, acct, id)
	if err != nil || stored == nil || !m.sameChat(ctx, acct, info.Chat, stored.ChatJID) {
		return err
	}
	author, _ := types.ParseJID(stored.SenderJID)
	switch {
	case info.IsFromMe && stored.FromMe:
	case !info.IsFromMe && !stored.FromMe && author.User != "" && (author.User == info.Sender.User || author.User == info.SenderAlt.User):
	case info.Edit == types.EditAttributeAdminRevoke && info.IsGroup:
	default:
		return nil
	}
	return apply()
}

func (m *Manager) sameChat(ctx context.Context, acct string, chat types.JID, stored string) bool {
	return slices.Contains(m.chatJIDVariants(ctx, acct, chat.String()), stored)
}

// saveEvents stores events on messages of chat. An id that belongs to another
// chat is ignored, so nobody can react to messages they cannot see.
func (m *Manager) saveEvents(ctx context.Context, acct string, chat types.JID, evs []appstore.Event) error {
	ids := make([]string, len(evs))
	for i, e := range evs {
		ids[i] = e.MsgID
	}
	stored, err := m.store.MessagesByID(ctx, acct, ids)
	if err != nil {
		return err
	}
	for _, msg := range stored {
		if !m.sameChat(ctx, acct, chat, msg.ChatJID) {
			evs = slices.DeleteFunc(evs, func(e appstore.Event) bool { return e.MsgID == msg.ID })
		}
	}
	return m.store.SaveEvents(ctx, acct, evs)
}

// noteReceipt records who got or read our messages, and moves the read mark
// when we read a chat on another device.
func (m *Manager) noteReceipt(acct string, v *events.Receipt) {
	if v.Type == types.ReceiptTypeReadSelf || (v.IsFromMe && v.Type == types.ReceiptTypeRead) {
		m.enqueueWork(acct, func(ctx context.Context) error {
			return m.markChatRead(ctx, acct, v.Chat, v.MessageIDs, v.Timestamp)
		})
		return
	}
	kind := map[types.ReceiptType]string{
		types.ReceiptTypeDelivered: appstore.EventDelivered,
		types.ReceiptTypeRead:      appstore.EventRead,
		types.ReceiptTypePlayed:    appstore.EventPlayed,
	}[v.Type]
	if kind == "" || v.IsFromMe {
		return
	}
	evs := make([]appstore.Event, 0, len(v.MessageIDs))
	for _, id := range v.MessageIDs {
		evs = append(evs, appstore.Event{MsgID: id, Actor: v.Sender.ToNonAD().String(), Kind: kind, TS: v.Timestamp.UnixMilli()})
	}
	m.enqueueWork(acct, func(ctx context.Context) error { return m.saveEvents(ctx, acct, v.Chat, evs) })
}

// markChatRead moves chat's read mark to the newest of ids, or to at when none
// of them is stored.
func (m *Manager) markChatRead(ctx context.Context, acct string, chat types.JID, ids []string, at time.Time) error {
	msgs, err := m.store.MessagesByID(ctx, acct, ids)
	if err != nil {
		return err
	}
	ts := int64(0)
	for _, msg := range msgs {
		ts = max(ts, msg.TS)
	}
	if ts == 0 {
		ts = at.UnixMilli()
	}
	return m.store.MarkChatRead(ctx, acct, m.chatJIDVariants(ctx, acct, chat.String()), ts)
}

// messageContext returns the context (quote, mentions) of any kind of message.
func messageContext(m *waE2E.Message) *waE2E.ContextInfo {
	if p := pollOf(m); p != nil {
		return p.GetContextInfo()
	}
	for _, part := range []interface{ GetContextInfo() *waE2E.ContextInfo }{
		m.GetExtendedTextMessage(), m.GetImageMessage(), m.GetVideoMessage(), m.GetAudioMessage(), m.GetDocumentMessage(),
		m.GetStickerMessage(), m.GetLocationMessage(), m.GetContactMessage(),
	} {
		if ci := part.GetContextInfo(); ci != nil {
			return ci
		}
	}
	return nil
}

func pollOf(m *waE2E.Message) *waE2E.PollCreationMessage {
	for _, p := range []*waE2E.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(),
		m.GetPollCreationMessageV3(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6()} {
		if p != nil {
			return p
		}
	}
	return nil
}

// addExtras fills in what a stored message keeps besides its text and media.
func addExtras(out *appstore.Message, msg *waE2E.Message) {
	msg = unwrapMessage(msg)
	out.QuotedID = messageContext(msg).GetStanzaID()
	if p := pollOf(msg); p != nil {
		names := make([]string, 0, len(p.GetOptions()))
		for _, o := range p.GetOptions() {
			names = append(names, o.GetOptionName())
		}
		b, _ := json.Marshal(names)
		out.PollOptions = string(b)
	}
}

// Activity is what is known about a message besides its content. Receipts,
// reactions and votes are only known from when this server saw them.
type Activity struct {
	ReplyTo     *ReplyRef    `json:"reply_to,omitempty"`
	Reactions   []Reaction   `json:"reactions,omitempty"`
	Poll        []PollOption `json:"poll,omitempty"`
	Delivered   int          `json:"delivered_count,omitempty"` // people, including those who read it
	Read        int          `json:"read_count,omitempty"`
	DeliveredTo []PersonAt   `json:"delivered_to,omitempty"`
	ReadBy      []PersonAt   `json:"read_by,omitempty"`
	PlayedBy    []PersonAt   `json:"played_by,omitempty"`
}

type ReplyRef struct {
	ID        string `json:"id"`
	From      string `json:"from,omitempty"`
	Body      string `json:"body,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Deleted   bool   `json:"deleted,omitempty"`
}

type Reaction struct {
	Emoji string `json:"emoji"`
	From  string `json:"from"`
}

type PollOption struct {
	Option string   `json:"option"`
	Votes  int      `json:"votes"`
	Voters []string `json:"voters,omitempty"`
}

type PersonAt struct {
	Name string `json:"name"`
	TS   int64  `json:"ts_millis"`
}

// Activities returns the activity of msgs by message id. full also names who
// received and read each message.
func (m *Manager) Activities(ctx context.Context, account string, msgs []appstore.Message, full bool) (map[string]Activity, error) {
	acct := m.acct(account)
	var ids, quotedIDs []string
	for _, msg := range msgs {
		ids = append(ids, msg.ID)
		if msg.QuotedID != "" {
			quotedIDs = append(quotedIDs, msg.QuotedID)
		}
	}
	evs, err := m.store.Events(ctx, acct, ids)
	if err != nil {
		return nil, err
	}
	quoted, err := m.store.MessagesByID(ctx, acct, quotedIDs)
	if err != nil {
		return nil, err
	}

	people := slices.Clone(quoted)
	for _, list := range evs {
		for _, e := range list {
			if full || e.Kind == appstore.EventReaction || e.Kind == appstore.EventVote {
				people = append(people, appstore.Message{SenderJID: e.Actor, FromMe: e.Actor == appstore.ActorMe})
			}
		}
	}
	names := m.SenderNames(ctx, account, people)
	name := func(jid string, me bool) string {
		if me || jid == appstore.ActorMe {
			return "You"
		}
		if n := names[jid]; n != "" {
			return n
		}
		return jid
	}

	out := make(map[string]Activity, len(msgs))
	for _, msg := range msgs {
		var a Activity
		if msg.QuotedID != "" {
			a.ReplyTo = &ReplyRef{ID: msg.QuotedID}
			for _, q := range quoted {
				// Ids come from the sender: never show a message of another chat.
				if q.ID == msg.QuotedID && slices.Contains(m.chatJIDVariants(ctx, account, msg.ChatJID), q.ChatJID) {
					a.ReplyTo.From, a.ReplyTo.Body, a.ReplyTo.MediaType = name(q.SenderJID, q.FromMe), firstRunes(q.Body, 200), q.MediaType
					a.ReplyTo.Deleted = q.DeletedTS != 0
				}
			}
		}
		var options []string
		_ = json.Unmarshal([]byte(msg.PollOptions), &options)
		byHash := map[string]int{}
		for i, h := range whatsmeow.HashPollOptions(options) {
			byHash[hex.EncodeToString(h)] = i
			a.Poll = append(a.Poll, PollOption{Option: options[i]})
		}
		got := map[string]bool{}
		for _, e := range evs[msg.ID] {
			at := PersonAt{Name: name(e.Actor, false), TS: e.TS}
			switch e.Kind {
			case appstore.EventReaction:
				if e.Value != "" {
					a.Reactions = append(a.Reactions, Reaction{Emoji: e.Value, From: at.Name})
				}
			case appstore.EventVote:
				for _, h := range strings.Split(e.Value, ",") {
					if i, ok := byHash[h]; ok {
						a.Poll[i].Votes++
						a.Poll[i].Voters = append(a.Poll[i].Voters, at.Name)
					}
				}
			case appstore.EventDelivered:
				got[e.Actor] = true
				a.DeliveredTo = append(a.DeliveredTo, at)
			case appstore.EventRead:
				got[e.Actor] = true
				a.Read++
				a.ReadBy = append(a.ReadBy, at)
			case appstore.EventPlayed:
				a.PlayedBy = append(a.PlayedBy, at)
			}
		}
		a.Delivered = len(got)
		if !full {
			a.DeliveredTo, a.ReadBy, a.PlayedBy = nil, nil, nil
		}
		out[msg.ID] = a
	}
	return out, nil
}

func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// MessageByID returns a stored message, or an error saying it is unknown.
func (m *Manager) MessageByID(ctx context.Context, account, id string) (*appstore.Message, error) {
	msg, err := m.store.GetMessage(ctx, m.acct(account), id)
	if err == nil && msg == nil {
		err = fmt.Errorf("message %q is not stored (ids come from whatsapp_find_messages)", id)
	}
	return msg, err
}

// UnreadCounts returns the unread messages per chat, for chats that have any.
func (m *Manager) UnreadCounts(ctx context.Context, account string) (map[string]int, error) {
	return m.store.UnreadCounts(ctx, m.acct(account))
}

// SearchMessages searches the stored messages. chat and sender are numbers or
// JIDs; sender "me" means the account itself.
func (m *Manager) SearchMessages(ctx context.Context, account, chat, sender string, q appstore.Search) ([]appstore.Message, error) {
	if chat != "" {
		if _, err := resolveJID(chat); err != nil {
			return nil, err
		}
		q.ChatJIDs = m.chatJIDVariants(ctx, account, chat)
	}
	if sender == appstore.ActorMe {
		q.FromMe = true
	} else if sender != "" {
		j, err := resolveJID(sender)
		if err != nil {
			return nil, err
		}
		q.SenderJIDs = m.chatJIDVariants(ctx, account, j.ToNonAD().String())
	}
	return m.store.SearchMessages(ctx, m.acct(account), q)
}

// Forward sends a stored text or media message to another chat, marked as
// forwarded.
func (m *Manager) Forward(ctx context.Context, account, msgID, to string) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return "", err
	}
	stored, err := m.MessageByID(ctx, account, msgID)
	if err != nil {
		return "", err
	}
	msg, err := forwarded(*stored)
	if err != nil {
		return "", err
	}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", err
	}
	m.recordOutbound(cli, jid, resp, msg, stored.Body, stored.MediaType)
	return resp.ID, nil
}

func forwarded(stored appstore.Message) (*waE2E.Message, error) {
	ci := &waE2E.ContextInfo{IsForwarded: proto.Bool(true), ForwardingScore: proto.Uint32(1)}
	if stored.Body == undecryptableBody || stored.PollOptions != "" ||
		(stored.MediaType != "" && len(stored.MediaProto) == 0) || (stored.MediaType == "" && stored.Body == "") {
		return nil, fmt.Errorf("message %q cannot be forwarded: only texts and media can", stored.ID)
	}
	if stored.MediaType == "" {
		return textMessage(stored.Body, ci), nil
	}
	msg := &waE2E.Message{}
	if err := proto.Unmarshal(stored.MediaProto, msg); err != nil {
		return nil, fmt.Errorf("decode stored media: %w", err)
	}
	caption := strPtrOrNil(stored.Body)
	switch {
	case msg.ImageMessage != nil:
		msg.ImageMessage.ContextInfo, msg.ImageMessage.Caption = ci, caption
	case msg.VideoMessage != nil:
		msg.VideoMessage.ContextInfo, msg.VideoMessage.Caption = ci, caption
	case msg.DocumentMessage != nil:
		msg.DocumentMessage.ContextInfo = ci
		if stored.Body != msg.DocumentMessage.GetFileName() { // the name stands in for a missing caption
			msg.DocumentMessage.Caption = caption
		}
	case msg.AudioMessage != nil:
		msg.AudioMessage.ContextInfo = ci
	case msg.StickerMessage != nil:
		msg.StickerMessage.ContextInfo = ci
	}
	return msg, nil
}
