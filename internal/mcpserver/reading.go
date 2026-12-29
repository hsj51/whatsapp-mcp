package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
	"github.com/AriOliv/whatsapp-mcp/internal/wa"
)

// addReadingTools registers search, message details and forwarding.
func addReadingTools(s *mcp.Server, mgr *wa.Manager) {
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_search_messages", Description: "Search stored messages across all chats, newest first: by words, chat, sender, date or media type. " +
		"Give at least one filter. For the next page, pass the oldest result's time as before. Only finds what this server has stored; whatsapp_sync_chat_history fetches older messages of one chat. Results marked deleted were deleted for everyone; say so when quoting them."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in searchArgs) (*mcp.CallToolResult, any, error) {
			if in == (searchArgs{Limit: in.Limit}) {
				return done(nil, errors.New("give at least one of query, remoteJid, sender, media_type, after, before"))
			}
			q := appstore.Search{Text: in.Query, MediaType: in.MediaType, Limit: clamp(in.Limit, 50, 200)}
			var err error
			if q.After, err = parseTime(in.After); err != nil {
				return done(nil, err)
			}
			if q.Before, err = parseTime(in.Before); err != nil {
				return done(nil, err)
			}
			a := acct(ctx)
			msgs, err := mgr.SearchMessages(ctx, a, in.RemoteJID, in.Sender, q)
			if err != nil {
				return done(nil, err)
			}
			acts, err := mgr.Activities(ctx, a, msgs, false)
			if err != nil {
				return done(nil, err)
			}
			v := newMessagesView(chatRef{}, msgs, mgr.SenderNames(ctx, a, msgs), acts, len(msgs) == q.Limit)
			names := map[string]string{}
			for i, m := range v.Msgs {
				if _, ok := names[m.ChatJID]; !ok {
					names[m.ChatJID] = mgr.ChatName(ctx, a, m.ChatJID)
				}
				v.Msgs[i].ChatName = names[m.ChatJID]
			}
			return done(map[string]any{"messages": v.Msgs, "has_more": v.HasMore}, nil)
		})

	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_message_info", Description: "Everything known about one message: who received, read and played it and when, reactions, poll results with voters, and the message it replies to. " +
		"Only what this server saw since it started tracking; people who turned off read receipts never show as readers in direct chats."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in messageIDArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			msg, err := mgr.MessageByID(ctx, a, in.ID)
			if err != nil {
				return done(nil, err)
			}
			msgs := []appstore.Message{*msg}
			acts, err := mgr.Activities(ctx, a, msgs, true)
			if err != nil {
				return done(nil, err)
			}
			v := newMessagesView(chatRef{}, msgs, mgr.SenderNames(ctx, a, msgs), acts, false).Msgs[0]
			v.ChatName = mgr.ChatName(ctx, a, msg.ChatJID)
			return done(v, nil)
		})

	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_forward_message", Description: "Forward a stored text, photo, video, audio, document or sticker to another chat, marked as forwarded."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in forwardArgs) (*mcp.CallToolResult, any, error) {
			id, err := mgr.Forward(ctx, acct(ctx), in.ID, in.Number)
			if err != nil {
				return done(nil, err)
			}
			v := newSentView(id, in.Number, "text", "Forwarded message")
			v.ToName = mgr.ChatName(ctx, acct(ctx), in.Number)
			return done(v, nil)
		})
}

// parseTime reads a date (midnight UTC) or an RFC 3339 time; "" is no limit.
func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, fmt.Errorf("%q is not a date: use 2026-12-29 or 2026-12-29T18:00:00+05:30", s)
	}
	return t, nil
}

type searchArgs struct {
	Query     string `json:"query,omitempty" jsonschema:"Words that must all appear, in any order"`
	RemoteJID string `json:"remoteJid,omitempty" jsonschema:"Only this chat (number or JID)"`
	Sender    string `json:"sender,omitempty" jsonschema:"Only messages from this person (number or JID), or me"`
	MediaType string `json:"media_type,omitempty" jsonschema:"image|video|audio|document|sticker"`
	After     string `json:"after,omitempty" jsonschema:"From this time on: YYYY-MM-DD (midnight UTC) or RFC 3339 with the user's offset"`
	Before    string `json:"before,omitempty" jsonschema:"Before this time, same formats as after"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Default 50, max 200"`
}

type messageIDArgs struct {
	ID string `json:"id" jsonschema:"Message id (from whatsapp_find_messages or whatsapp_search_messages)"`
}

type forwardArgs struct {
	ID     string `json:"id" jsonschema:"Id of the message to forward"`
	Number string `json:"number" jsonschema:"Number or JID to forward it to"`
}
