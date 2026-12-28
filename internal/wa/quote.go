package wa

import (
	"context"
	"fmt"
	"slices"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

// SendOptions are the extras a text or media message can carry.
type SendOptions struct {
	Mentions   []string // numbers or JIDs to notify
	MentionAll bool     // notify every member of the group
	ReplyTo    string   // id of a stored message in the same chat to quote
}

// contextInfo resolves opts for a message to chat, or returns nil if there is
// nothing to carry.
func (m *Manager) contextInfo(ctx context.Context, cli *whatsmeow.Client, account string, chat types.JID, opts SendOptions) (*waE2E.ContextInfo, error) {
	mentioned, err := resolveMentions(opts.Mentions)
	if err != nil {
		return nil, err
	}
	if opts.MentionAll {
		if chat.Server != types.GroupServer {
			return nil, fmt.Errorf("mention_all needs a group, got %s", chat)
		}
		info, err := cli.GetGroupInfo(ctx, chat)
		if err != nil {
			return nil, err
		}
		mentioned = append(mentioned, groupMembersExcept(info.Participants, cli.Store.GetJID(), cli.Store.GetLID())...)
	}
	ci := mentionContext(mentioned)
	if opts.ReplyTo == "" {
		return ci, nil
	}
	quoted, err := m.store.GetMessage(ctx, m.acct(account), opts.ReplyTo)
	if err != nil {
		return nil, err
	}
	if quoted == nil || !slices.Contains(m.chatJIDVariants(ctx, m.acct(account), chat.String()), quoted.ChatJID) {
		return nil, fmt.Errorf("cannot reply: message %q is not stored in this chat (ids come from whatsapp_find_messages)", opts.ReplyTo)
	}
	if ci == nil {
		ci = &waE2E.ContextInfo{}
	}
	return ci, quote(ci, *quoted, cli.Store.GetJID())
}

func mentionContext(mentioned []types.JID) *waE2E.ContextInfo {
	if len(mentioned) == 0 {
		return nil
	}
	ids := make([]string, 0, len(mentioned))
	for _, j := range mentioned {
		if !slices.Contains(ids, j.String()) {
			ids = append(ids, j.String())
		}
	}
	return &waE2E.ContextInfo{MentionedJID: ids}
}

// quote makes ci a reply to msg. WhatsApp needs the author without the device
// part, and a copy of the message to show above the reply.
func quote(ci *waE2E.ContextInfo, msg appstore.Message, self types.JID) error {
	author, err := types.ParseJID(msg.SenderJID)
	if err != nil || author.User == "" {
		chat, _ := types.ParseJID(msg.ChatJID)
		switch {
		case msg.FromMe:
			author = self
		case chat.Server == types.GroupServer || chat.User == "":
			return fmt.Errorf("cannot reply: the author of message %q is not known", msg.ID)
		default:
			author = chat
		}
	}
	copied := &waE2E.Message{}
	if len(msg.MediaProto) > 0 {
		if err := proto.Unmarshal(msg.MediaProto, copied); err != nil {
			return fmt.Errorf("decode quoted message: %w", err)
		}
	} else {
		copied.Conversation = proto.String(msg.Body)
	}
	ci.StanzaID = proto.String(msg.ID)
	ci.Participant = proto.String(author.ToNonAD().String())
	ci.QuotedMessage = copied
	return nil
}
