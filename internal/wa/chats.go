package wa

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

// latestIn returns the JID a chat is filed under and its newest stored message.
// A person can have both a phone and a LID chat; the one in use is the one with
// the newest message.
func (m *Manager) latestIn(ctx context.Context, account, chat string) (types.JID, *appstore.Message, error) {
	jid, err := resolveJID(chat)
	if err != nil {
		return jid, nil, err
	}
	msgs, err := m.store.ListMessagesForJIDs(ctx, m.acct(account), m.chatJIDVariants(ctx, account, jid.String()), 1)
	if err != nil || len(msgs) == 0 {
		return jid, nil, err
	}
	if jid, err = types.ParseJID(msgs[0].ChatJID); err != nil {
		return jid, nil, err
	}
	return jid, &msgs[0], nil
}

// UpdateChat changes how a chat is filed on all of the account's devices.
// muteFor applies to "mute"; zero mutes until unmuted.
func (m *Manager) UpdateChat(ctx context.Context, account, chat, action string, muteFor time.Duration) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, last, err := m.latestIn(ctx, account, chat)
	if err != nil {
		return err
	}
	patch, err := chatPatch(jid, last, action, muteFor)
	if err != nil {
		return err
	}
	if err := cli.SendAppState(ctx, patch); err != nil {
		return err
	}
	acct := m.acct(account)
	chats := m.chatJIDVariants(ctx, account, jid.String())
	switch action {
	case "mark_read":
		return m.store.MarkChatRead(ctx, acct, chats, time.Now().UnixMilli())
	case "delete":
		return m.store.DeleteChat(ctx, acct, chats, time.Now().UnixMilli())
	}
	return nil
}

func chatPatch(jid types.JID, last *appstore.Message, action string, muteFor time.Duration) (appstate.PatchInfo, error) {
	switch action {
	case "pin", "unpin":
		return appstate.BuildPin(jid, action == "pin"), nil
	case "mute", "unmute":
		return appstate.BuildMute(jid, action == "mute", muteFor), nil
	case "archive", "unarchive", "mark_read", "mark_unread", "delete":
	default:
		return appstate.PatchInfo{}, fmt.Errorf("unknown action %q", action)
	}
	// WhatsApp applies these up to a given message, so it must know the last one.
	if last == nil {
		return appstate.PatchInfo{}, fmt.Errorf("cannot %s: no message of this chat is stored; try whatsapp_sync_chat_history first", action)
	}
	at := time.UnixMilli(last.TS)
	key := &waCommon.MessageKey{RemoteJID: proto.String(jid.String()), FromMe: proto.Bool(last.FromMe), ID: proto.String(last.ID)}
	if jid.Server == types.GroupServer && !last.FromMe {
		if author, err := types.ParseJID(last.SenderJID); err == nil {
			key.Participant = proto.String(author.ToNonAD().String())
		}
	}
	switch action {
	case "archive", "unarchive":
		return appstate.BuildArchive(jid, action == "archive", at, key), nil
	case "delete":
		return appstate.BuildDeleteChat(jid, at, key, false), nil
	default:
		return appstate.BuildMarkChatAsRead(jid, action == "mark_read", at, key), nil
	}
}

// StarMessage stars or unstars a stored message.
func (m *Manager) StarMessage(ctx context.Context, account, msgID string, star bool) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	msg, err := m.MessageByID(ctx, account, msgID)
	if err != nil {
		return err
	}
	patch, err := starPatch(*msg, star)
	if err != nil {
		return err
	}
	return cli.SendAppState(ctx, patch)
}

func starPatch(msg appstore.Message, star bool) (appstate.PatchInfo, error) {
	chat, err := types.ParseJID(msg.ChatJID)
	if err != nil {
		return appstate.PatchInfo{}, err
	}
	sender := chat // stands for "no participant": only others' messages in a group have one
	if chat.Server == types.GroupServer && !msg.FromMe {
		if sender, err = types.ParseJID(msg.SenderJID); err != nil {
			return appstate.PatchInfo{}, err
		}
	}
	return appstate.BuildStar(chat, sender.ToNonAD(), msg.ID, msg.FromMe, star), nil
}

// SetDisappearing sets how long new messages of a chat last: off, 24h, 7d or 90d.
func (m *Manager) SetDisappearing(ctx context.Context, account, chat, timer string) error {
	d, ok := whatsmeow.ParseDisappearingTimerString(timer)
	if !ok {
		return fmt.Errorf("timer must be off, 24h, 7d or 90d")
	}
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, err := resolveJID(chat)
	if err != nil {
		return err
	}
	return cli.SetDisappearingTimer(ctx, jid, d, time.Now())
}
