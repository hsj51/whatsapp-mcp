package mcpserver

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AriOliv/whatsapp-mcp/internal/oauth"
)

type adminInviteArgs struct {
	Note string `json:"note,omitempty" jsonschema:"who the invite is for, shown in the members list"`
}

type adminRemoveArgs struct {
	Number string `json:"number" jsonschema:"the member's WhatsApp number with country code"`
}

var errNotAdmin = errors.New("only an admin can do this")

// AddAdminTools registers the tools that manage who may use the server.
// Serve them only to admins (see main.go); each call checks again, so a tool
// reached any other way still refuses non-admins.
func AddAdminTools(s *mcp.Server, members *oauth.Members, admins map[string]bool, mcpURL string) {
	isAdmin := func(ctx context.Context) bool { return admins[oauth.SubFromContext(ctx)] }

	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_admin_create_invite", Description: "Admin only. Create a one-time invite code for this WhatsApp MCP server. " +
		"The code admits exactly one WhatsApp number: it is used up when that number links, which makes it a member. It is shown only now."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in adminInviteArgs) (*mcp.CallToolResult, any, error) {
			if !isAdmin(ctx) {
				return done(nil, errNotAdmin)
			}
			code, err := members.CreateInvite(ctx, strings.TrimSpace(in.Note))
			if err != nil {
				return done(nil, err)
			}
			return done(map[string]any{
				"invite_code": code,
				"server_url":  mcpURL,
				"how_to_join": "Add " + mcpURL + " as a custom connector or MCP server in Claude (or another MCP client), " +
					"choose 'Continue with invite code', enter the code, then scan the QR code from WhatsApp > Linked devices > Link a device.",
			}, nil)
		})

	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_admin_list_members", Description: "Admin only. List invite codes (unused, or which number used them) and the members of this server."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			if !isAdmin(ctx) {
				return done(nil, errNotAdmin)
			}
			lines, err := members.Report(ctx)
			if err != nil {
				return done(nil, err)
			}
			return done(map[string]any{"entries": lines}, nil)
		})

	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_admin_remove_member", Description: "Admin only. Take an invited member's access away; their next request is refused. " +
		"Their WhatsApp stays linked to the server until they unlink it on their phone."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in adminRemoveArgs) (*mcp.CallToolResult, any, error) {
			if !isAdmin(ctx) {
				return done(nil, errNotAdmin)
			}
			number := strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, in.Number)
			if admins[number] {
				return done(nil, errors.New("an admin cannot be removed here; edit ADMIN_NUMBERS"))
			}
			removed, err := members.RemoveMember(ctx, number)
			if err != nil {
				return done(nil, err)
			}
			if !removed {
				return done(nil, errors.New(number+" is not an invited member"))
			}
			return done(map[string]any{"removed": number}, nil)
		})
}
