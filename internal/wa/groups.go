package wa

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

func (m *Manager) clientAndGroup(ctx context.Context, account, groupJID string) (*whatsmeow.Client, types.JID, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, types.JID{}, err
	}
	jid, err := resolveJID(groupJID)
	if err == nil && jid.Server != types.GroupServer {
		err = fmt.Errorf("%s is not a group", jid)
	}
	return cli, jid, err
}

// GroupChanges are the group settings to change; nil fields stay as they are.
type GroupChanges struct {
	Description     *string
	Photo           string // upload id, URL or base64 of a JPEG
	RemovePhoto     bool
	OnlyAdminsSend  *bool
	OnlyAdminsEdit  *bool
	OnlyAdminsAdd   *bool
	ApproveNewcomer *bool
}

// UpdateGroup applies changes one by one and returns the names of those that
// went through, also when a later one fails.
func (m *Manager) UpdateGroup(ctx context.Context, account, groupJID string, c GroupChanges) (applied []string, err error) {
	cli, jid, err := m.clientAndGroup(ctx, account, groupJID)
	if err != nil {
		return nil, err
	}
	var photo []byte
	if c.Photo != "" { // checked first, so a bad file changes nothing
		if photo, err = m.loadMedia(ctx, account, c.Photo); err != nil {
			return nil, err
		}
		if http.DetectContentType(photo) != "image/jpeg" {
			return nil, errors.New("a group photo must be a JPEG")
		}
	}
	type step struct {
		name string
		run  func() error
	}
	var steps []step
	add := func(on bool, name string, run func() error) {
		if on {
			steps = append(steps, step{name, run})
		}
	}
	add(c.Description != nil, "description", func() error { return cli.SetGroupDescription(ctx, jid, *c.Description) })
	add(photo != nil || c.RemovePhoto, "photo", func() error {
		_, err := cli.SetGroupPhoto(ctx, jid, photo)
		if err == nil {
			m.dropUpload(c.Photo)
		}
		return err
	})
	add(c.OnlyAdminsSend != nil, "only_admins_send", func() error { return cli.SetGroupAnnounce(ctx, jid, *c.OnlyAdminsSend) })
	add(c.OnlyAdminsEdit != nil, "only_admins_edit", func() error { return cli.SetGroupLocked(ctx, jid, *c.OnlyAdminsEdit) })
	add(c.OnlyAdminsAdd != nil, "only_admins_add", func() error {
		mode := types.GroupMemberAddModeAllMember
		if *c.OnlyAdminsAdd {
			mode = types.GroupMemberAddModeAdmin
		}
		return cli.SetGroupMemberAddMode(ctx, jid, mode)
	})
	add(c.ApproveNewcomer != nil, "approve_new_members", func() error { return cli.SetGroupJoinApprovalMode(ctx, jid, *c.ApproveNewcomer) })
	if len(steps) == 0 {
		return nil, errors.New("nothing to change")
	}
	for _, s := range steps {
		if err := s.run(); err != nil {
			return applied, fmt.Errorf("changing %s failed: %w (already changed: %v)", s.name, err, applied)
		}
		applied = append(applied, s.name)
	}
	return applied, nil
}

// PreviewGroup describes the group behind an invite link without joining it.
func (m *Manager) PreviewGroup(ctx context.Context, account, link string) (*types.GroupInfo, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	return cli.GetGroupInfoFromLink(ctx, link)
}

// JoinGroup joins the group behind an invite link, or asks to if it approves
// newcomers.
func (m *Manager) JoinGroup(ctx context.Context, account, link string) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := cli.JoinGroupWithLink(ctx, link)
	return jid.String(), err
}

// JoinRequests lists who is waiting to be let into a group.
func (m *Manager) JoinRequests(ctx context.Context, account, groupJID string) ([]types.GroupParticipantRequest, error) {
	cli, jid, err := m.clientAndGroup(ctx, account, groupJID)
	if err != nil {
		return nil, err
	}
	return cli.GetGroupRequestParticipants(ctx, jid)
}

// AnswerJoinRequests lets people into a group or turns them away.
func (m *Manager) AnswerJoinRequests(ctx context.Context, account, groupJID string, people []string, approve bool) error {
	cli, jid, err := m.clientAndGroup(ctx, account, groupJID)
	if err != nil {
		return err
	}
	jids, err := resolveJIDs(people)
	if err != nil {
		return err
	}
	if len(jids) == 0 {
		return errors.New("participants is empty")
	}
	action := whatsmeow.ParticipantChangeReject
	if approve {
		action = whatsmeow.ParticipantChangeApprove
	}
	res, err := cli.UpdateGroupRequestParticipants(ctx, jid, jids, action)
	if err != nil {
		return err
	}
	return participantErrors(res)
}

func participantErrors(res []types.GroupParticipant) error {
	var errs []error
	for _, p := range res {
		if p.Error != 0 {
			errs = append(errs, fmt.Errorf("%s: WhatsApp refused (%d)", p.JID, p.Error))
		}
	}
	return errors.Join(errs...)
}

// CreateCommunity creates a community; WhatsApp adds its announcement group.
func (m *Manager) CreateCommunity(ctx context.Context, account, name string) (*types.GroupInfo, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	return cli.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, GroupParent: types.GroupParent{IsParent: true}})
}

// CommunityGroups lists the groups of a community.
func (m *Manager) CommunityGroups(ctx context.Context, account, community string) ([]*types.GroupLinkTarget, error) {
	cli, jid, err := m.clientAndGroup(ctx, account, community)
	if err != nil {
		return nil, err
	}
	return cli.GetSubGroups(ctx, jid)
}

// LinkGroup adds a group to a community, or takes it out.
func (m *Manager) LinkGroup(ctx context.Context, account, community, group string, link bool) error {
	cli, parent, err := m.clientAndGroup(ctx, account, community)
	if err != nil {
		return err
	}
	_, child, err := m.clientAndGroup(ctx, account, group)
	if err != nil {
		return err
	}
	if link {
		return cli.LinkGroup(ctx, parent, child)
	}
	return cli.UnlinkGroup(ctx, parent, child)
}
