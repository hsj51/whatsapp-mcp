package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"

	"github.com/AriOliv/whatsapp-mcp/internal/wa"
)

func addChatTools(s *mcp.Server, mgr *wa.Manager) {
	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_update_chat", Description: "Archive, pin, mute, mark as read/unread or delete a chat, on all of the account's devices. " +
		"mark_read here sends no blue ticks; whatsapp_mark_read does. delete removes the whole conversation for this account only and cannot be undone: do it only when the user asked for exactly that."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in updateChatArgs) (*mcp.CallToolResult, any, error) {
			if in.MuteHours < 0 {
				return done(nil, errors.New("mute_hours cannot be negative"))
			}
			a := acct(ctx)
			name := mgr.ChatName(ctx, a, in.RemoteJID)
			if err := mgr.UpdateChat(ctx, a, in.RemoteJID, in.Action, time.Duration(in.MuteHours)*time.Hour); err != nil {
				return done(nil, err)
			}
			return done(newReceiptView("Chat updated: "+in.Action, name, in.RemoteJID, nil), nil)
		})
	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_star_message", Description: "Star or unstar a message."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in starArgs) (*mcp.CallToolResult, any, error) {
			if err := mgr.StarMessage(ctx, acct(ctx), in.ID, !in.Remove); err != nil {
				return done(nil, err)
			}
			action := "Message starred"
			if in.Remove {
				action = "Star removed"
			}
			return done(newReceiptView(action, "", in.ID, nil), nil)
		})
	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_set_disappearing", Description: "Set how long new messages of a chat or group last. Everyone in the chat sees the change."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in disappearingArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			if err := mgr.SetDisappearing(ctx, a, in.RemoteJID, in.Timer); err != nil {
				return done(nil, err)
			}
			return done(newReceiptView("Disappearing messages: "+in.Timer, mgr.ChatName(ctx, a, in.RemoteJID), in.RemoteJID, nil), nil)
		})
}

func addGroupTools(s *mcp.Server, mgr *wa.Manager) {
	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_group_update", Description: "Change a group's description, photo or permissions. Only the given fields change. Needs admin rights, unless the group lets members edit it."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in groupUpdateArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			applied, err := mgr.UpdateGroup(ctx, a, in.GroupJID, wa.GroupChanges{Description: in.Description, Photo: in.Photo, RemovePhoto: in.RemovePhoto,
				OnlyAdminsSend: in.OnlyAdminsSend, OnlyAdminsEdit: in.OnlyAdminsEdit, OnlyAdminsAdd: in.OnlyAdminsAdd, ApproveNewcomer: in.ApproveNewMembers})
			if err != nil {
				return done(nil, err)
			}
			return done(newReceiptView("Group updated", strings.Join(applied, ", "), mgr.ChatName(ctx, a, in.GroupJID), nil), nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_group_join", Description: "Join a group through its invite link. With preview=true it only shows which group it is, without joining. Groups that approve newcomers get a request instead."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in groupJoinArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			if in.Preview {
				g, err := mgr.PreviewGroup(ctx, a, in.Link)
				if err != nil {
					return done(nil, err)
				}
				return done(newGroupView(g, mgr.SelfJID(a)), nil)
			}
			jid, err := mgr.JoinGroup(ctx, a, in.Link)
			if err != nil {
				return done(nil, err)
			}
			return done(map[string]string{"group_jid": jid}, nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_group_requests", Description: "List who asked to join a group (action=list), or approve or reject them."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in groupRequestsArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			switch in.Action {
			case "list":
				reqs, err := mgr.JoinRequests(ctx, a, in.GroupJID)
				if err != nil {
					return done(nil, err)
				}
				out := make([]joinRequestView, 0, len(reqs))
				for _, r := range reqs {
					out = append(out, joinRequestView{JID: r.JID.String(), Name: mgr.ChatName(ctx, a, r.JID.String()), TS: r.RequestedAt.UnixMilli()})
				}
				return done(map[string]any{"requests": out}, nil)
			case "approve", "reject":
				err := mgr.AnswerJoinRequests(ctx, a, in.GroupJID, in.Participants, in.Action == "approve")
				return done(map[string]bool{"ok": err == nil}, err)
			}
			return done(nil, fmt.Errorf("unknown action %q", in.Action))
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_community", Description: "Create a community, list its groups, or link/unlink a group to it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in communityArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			switch in.Action {
			case "create":
				if strings.TrimSpace(in.Name) == "" {
					return done(nil, errors.New("name is required"))
				}
				g, err := mgr.CreateCommunity(ctx, a, in.Name)
				if err != nil {
					return done(nil, err)
				}
				return done(newGroupView(g, mgr.SelfJID(a)), nil)
			case "list_groups":
				groups, err := mgr.CommunityGroups(ctx, a, in.CommunityJID)
				if err != nil {
					return done(nil, err)
				}
				out := make([]subGroupView, 0, len(groups))
				for _, g := range groups {
					out = append(out, subGroupView{JID: g.JID.String(), Name: g.Name, Announcements: g.IsDefaultSubGroup})
				}
				return done(map[string]any{"groups": out}, nil)
			case "link", "unlink":
				err := mgr.LinkGroup(ctx, a, in.CommunityJID, in.GroupJID, in.Action == "link")
				return done(map[string]bool{"ok": err == nil}, err)
			}
			return done(nil, fmt.Errorf("unknown action %q", in.Action))
		})
}

func addSocialTools(s *mcp.Server, mgr *wa.Manager) {
	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_post_status", Description: "Post a text, photo or video to the account's Status, which everyone allowed by its status privacy sees for 24 hours. " +
		"To read other people's, use whatsapp_find_messages with remoteJid status@broadcast. Remove a post with whatsapp_delete_message in that same chat."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in postStatusArgs) (*mcp.CallToolResult, any, error) {
			var id string
			var err error
			to := types.StatusBroadcastJID.String()
			switch {
			case in.Media != "" && in.Mediatype != "image" && in.Mediatype != "video":
				err = errors.New("mediatype must be image or video")
			case in.Media != "":
				id, err = mgr.SendMedia(ctx, acct(ctx), to, in.Mediatype, in.Media, in.Text, in.Mimetype, "")
			case strings.TrimSpace(in.Text) == "":
				err = errors.New("give a text or media")
			default:
				id, err = mgr.SendText(ctx, acct(ctx), to, in.Text)
			}
			if err != nil {
				return done(nil, err)
			}
			return done(newSentView(id, to, "text", in.Text), nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_channel", Description: "Channels: list the followed ones, look one up (info), follow, unfollow, or read its posts. " +
		"To post in a channel the account runs, send to its JID with whatsapp_send_text or whatsapp_send_media."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in channelArgs) (*mcp.CallToolResult, any, error) {
			a := acct(ctx)
			if in.Action != "list" && in.Channel == "" {
				return done(nil, errors.New("channel is required"))
			}
			switch in.Action {
			case "list":
				list, err := mgr.Channels(ctx, a)
				if err != nil {
					return done(nil, err)
				}
				out := make([]channelView, 0, len(list))
				for _, c := range list {
					out = append(out, newChannelView(c))
				}
				return done(map[string]any{"channels": out}, nil)
			case "info":
				c, err := mgr.Channel(ctx, a, in.Channel)
				if err != nil {
					return done(nil, err)
				}
				return done(newChannelView(c), nil)
			case "follow", "unfollow":
				c, err := mgr.FollowChannel(ctx, a, in.Channel, in.Action == "follow")
				if err != nil {
					return done(nil, err)
				}
				return done(newChannelView(c), nil)
			case "posts":
				posts, err := mgr.ChannelPosts(ctx, a, in.Channel, clamp(in.Limit, 20, 100), in.Before)
				return done(map[string]any{"posts": posts}, err)
			}
			return done(nil, fmt.Errorf("unknown action %q", in.Action))
		})
	mcp.AddTool(s, withUI(&mcp.Tool{Name: "whatsapp_update_privacy", Description: "Change one privacy setting and return all of them. group_add, last_seen, status, profile: all|contacts|none. " +
		"read_receipts: all|none. online: all|match_last_seen. call_add: all|known. messages: all|contacts."}),
		func(ctx context.Context, _ *mcp.CallToolRequest, in privacyArgs) (*mcp.CallToolResult, any, error) {
			res, err := mgr.SetPrivacy(ctx, acct(ctx), in.Setting, in.Value)
			if err != nil {
				return done(nil, err)
			}
			return done(newPrivacyView(res), nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_update_profile_name", Description: "Change the account's profile name (1 to 25 characters), which other people see."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in nameArg) (*mcp.CallToolResult, any, error) {
			err := mgr.SetProfileName(ctx, acct(ctx), in.Name)
			return done(map[string]bool{"ok": err == nil}, err)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_contact_presence", Description: "Whether someone is online or typing now, or when they were last seen, if they share it. Shows this account as online for up to 5 seconds, because WhatsApp requires it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in numberArg) (*mcp.CallToolResult, any, error) {
			p, err := mgr.ContactPresence(ctx, acct(ctx), in.Number)
			return done(p, err)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_calls", Description: "List recent incoming calls (action=list; since the server last started), or reject one that is ringing (action=reject, call_id). Calls cannot be made or answered."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in callsArgs) (*mcp.CallToolResult, any, error) {
			switch in.Action {
			case "list":
				return done(map[string]any{"calls": append([]wa.Call{}, mgr.Calls(ctx, acct(ctx))...)}, nil)
			case "reject":
				err := mgr.RejectCall(ctx, acct(ctx), in.CallID)
				return done(map[string]bool{"ok": err == nil}, err)
			}
			return done(nil, fmt.Errorf("unknown action %q", in.Action))
		})
}

type channelView struct {
	JID         string `json:"jid"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Followers   int    `json:"followers"`
	Verified    bool   `json:"verified,omitempty"`
	Role        string `json:"role,omitempty"`
	Link        string `json:"link,omitempty"`
}

func newChannelView(c *types.NewsletterMetadata) channelView {
	t := c.ThreadMeta
	v := channelView{JID: c.ID.String(), Name: t.Name.Text, Description: truncate(t.Description.Text, 500), Followers: t.SubscriberCount,
		Verified: t.VerificationState == types.NewsletterVerificationStateVerified}
	if t.InviteCode != "" {
		v.Link = "https://whatsapp.com/channel/" + t.InviteCode
	}
	if c.ViewerMeta != nil {
		v.Role = string(c.ViewerMeta.Role)
	}
	return v
}

type joinRequestView struct {
	JID  string `json:"jid"`
	Name string `json:"name,omitempty"`
	TS   int64  `json:"requested_at_millis"`
}

type subGroupView struct {
	JID           string `json:"jid"`
	Name          string `json:"name"`
	Announcements bool   `json:"announcements,omitempty"`
}

type updateChatArgs struct {
	RemoteJID string `json:"remoteJid" jsonschema:"Chat JID or number"`
	Action    string `json:"action" jsonschema:"archive|unarchive|pin|unpin|mute|unmute|mark_read|mark_unread|delete"`
	MuteHours int    `json:"mute_hours,omitempty" jsonschema:"For mute: how long; omit to mute until unmuted"`
}

type starArgs struct {
	ID     string `json:"id" jsonschema:"Message id"`
	Remove bool   `json:"remove,omitempty" jsonschema:"Take the star away instead"`
}

type disappearingArgs struct {
	RemoteJID string `json:"remoteJid" jsonschema:"Chat JID or number"`
	Timer     string `json:"timer" jsonschema:"off|24h|7d|90d"`
}

type groupUpdateArgs struct {
	GroupJID          string  `json:"groupJid"`
	Description       *string `json:"description,omitempty" jsonschema:"New description; empty string removes it"`
	Photo             string  `json:"photo,omitempty" jsonschema:"JPEG as URL, base64 or a media id from whatsapp_create_upload"`
	RemovePhoto       bool    `json:"remove_photo,omitempty"`
	OnlyAdminsSend    *bool   `json:"only_admins_send,omitempty"`
	OnlyAdminsEdit    *bool   `json:"only_admins_edit,omitempty" jsonschema:"Only admins change name, photo and description"`
	OnlyAdminsAdd     *bool   `json:"only_admins_add,omitempty" jsonschema:"Only admins add members"`
	ApproveNewMembers *bool   `json:"approve_new_members,omitempty" jsonschema:"Admins approve who joins by link"`
}

type groupJoinArgs struct {
	Link    string `json:"link" jsonschema:"https://chat.whatsapp.com/... or its code"`
	Preview bool   `json:"preview,omitempty" jsonschema:"Only show the group, do not join"`
}

type groupRequestsArgs struct {
	GroupJID     string   `json:"groupJid"`
	Action       string   `json:"action" jsonschema:"list|approve|reject"`
	Participants []string `json:"participants,omitempty" jsonschema:"For approve and reject: JIDs from the list"`
}

type communityArgs struct {
	Action       string `json:"action" jsonschema:"create|list_groups|link|unlink"`
	CommunityJID string `json:"communityJid,omitempty"`
	GroupJID     string `json:"groupJid,omitempty" jsonschema:"For link and unlink"`
	Name         string `json:"name,omitempty" jsonschema:"For create"`
}

type postStatusArgs struct {
	Text      string `json:"text,omitempty" jsonschema:"The status text, or the caption of the media"`
	Media     string `json:"media,omitempty" jsonschema:"URL, base64 or a media id from whatsapp_create_upload"`
	Mediatype string `json:"mediatype,omitempty" jsonschema:"image|video, with media"`
	Mimetype  string `json:"mimetype,omitempty"`
}

type channelArgs struct {
	Action  string `json:"action" jsonschema:"list|info|follow|unfollow|posts"`
	Channel string `json:"channel,omitempty" jsonschema:"Channel JID (...@newsletter) or https://whatsapp.com/channel/... link"`
	Limit   int    `json:"limit,omitempty" jsonschema:"For posts: default 20, max 100"`
	Before  int    `json:"before,omitempty" jsonschema:"For posts: server_id of the oldest post already seen, for the next page"`
}

type privacyArgs struct {
	Setting string `json:"setting"`
	Value   string `json:"value"`
}

type nameArg struct {
	Name string `json:"name"`
}

type callsArgs struct {
	Action string `json:"action" jsonschema:"list|reject"`
	CallID string `json:"call_id,omitempty"`
}
