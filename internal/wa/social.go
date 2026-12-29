package wa

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Channels lists the channels the account follows.
func (m *Manager) Channels(ctx context.Context, account string) ([]*types.NewsletterMetadata, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	return cli.GetSubscribedNewsletters(ctx)
}

const channelLinkPrefix = "https://whatsapp.com/channel/"

// Channel finds a channel by its JID or invite link.
func (m *Manager) Channel(ctx context.Context, account, ref string) (*types.NewsletterMetadata, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	ref = strings.TrimSpace(ref)
	if !strings.HasSuffix(ref, "@"+types.NewsletterServer) {
		return cli.GetNewsletterInfoWithInvite(ctx, strings.TrimPrefix(ref, channelLinkPrefix))
	}
	jid, err := types.ParseJID(ref)
	if err != nil {
		return nil, err
	}
	return cli.GetNewsletterInfo(ctx, jid)
}

// FollowChannel follows or unfollows a channel, by JID or invite link.
func (m *Manager) FollowChannel(ctx context.Context, account, ref string, follow bool) (*types.NewsletterMetadata, error) {
	info, err := m.Channel(ctx, account, ref)
	if err != nil {
		return nil, err
	}
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	if follow {
		return info, cli.FollowNewsletter(ctx, info.ID)
	}
	return info, cli.UnfollowNewsletter(ctx, info.ID)
}

// ChannelPost is one post of a channel.
type ChannelPost struct {
	ServerID  int            `json:"server_id"`
	ID        string         `json:"id"`
	TS        int64          `json:"ts_millis"`
	Body      string         `json:"body"`
	MediaType string         `json:"media_type,omitempty"`
	Views     int            `json:"views,omitempty"`
	Reactions map[string]int `json:"reactions,omitempty"`
}

// ChannelPosts returns posts of a channel, newest first. before is the
// server_id to page back from.
func (m *Manager) ChannelPosts(ctx context.Context, account, ref string, limit, before int) ([]ChannelPost, error) {
	info, err := m.Channel(ctx, account, ref)
	if err != nil {
		return nil, err
	}
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	msgs, err := cli.GetNewsletterMessages(ctx, info.ID, &whatsmeow.GetNewsletterMessagesParams{Count: limit, Before: types.MessageServerID(before)})
	if err != nil {
		return nil, err
	}
	out := make([]ChannelPost, 0, len(msgs))
	for _, p := range msgs {
		out = append(out, ChannelPost{ServerID: int(p.MessageServerID), ID: p.MessageID, TS: p.Timestamp.UnixMilli(),
			Body: messageText(p.Message), MediaType: mediaType(p.Message), Views: p.ViewsCount, Reactions: p.ReactionCounts})
	}
	slices.SortFunc(out, func(a, b ChannelPost) int { return b.ServerID - a.ServerID })
	return out, nil
}

type privacyRule struct {
	typ    types.PrivacySettingType
	values []types.PrivacySetting
}

// privacyRules maps the names whatsapp_get_privacy shows to what WhatsApp takes.
// Lists of exceptions (contact_blacklist) can only be edited on the phone.
var privacyRules = func() map[string]privacyRule {
	all, contacts, none := types.PrivacySettingAll, types.PrivacySettingContacts, types.PrivacySettingNone
	who := []types.PrivacySetting{all, contacts, none}
	return map[string]privacyRule{
		"group_add":     {types.PrivacySettingTypeGroupAdd, who},
		"last_seen":     {types.PrivacySettingTypeLastSeen, who},
		"status":        {types.PrivacySettingTypeStatus, who},
		"profile":       {types.PrivacySettingTypeProfile, who},
		"read_receipts": {types.PrivacySettingTypeReadReceipts, []types.PrivacySetting{all, none}},
		"online":        {types.PrivacySettingTypeOnline, []types.PrivacySetting{all, types.PrivacySettingMatchLastSeen}},
		"call_add":      {types.PrivacySettingTypeCallAdd, []types.PrivacySetting{all, types.PrivacySettingKnown}},
		"messages":      {types.PrivacySettingTypeMessages, []types.PrivacySetting{all, contacts}},
	}
}()

// SetPrivacy changes one privacy setting and returns all of them.
func (m *Manager) SetPrivacy(ctx context.Context, account, name, value string) (types.PrivacySettings, error) {
	r, ok := privacyRules[name]
	if !ok {
		return types.PrivacySettings{}, fmt.Errorf("unknown setting %q; whatsapp_get_privacy lists them", name)
	}
	if !slices.Contains(r.values, types.PrivacySetting(value)) {
		return types.PrivacySettings{}, fmt.Errorf("%s must be one of %v", name, r.values)
	}
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return types.PrivacySettings{}, err
	}
	return cli.SetPrivacySetting(ctx, r.typ, types.PrivacySetting(value))
}

// SetProfileName changes the name other people see.
func (m *Manager) SetProfileName(ctx context.Context, account, name string) error {
	name = strings.TrimSpace(name)
	if n := len([]rune(name)); n == 0 || n > 25 {
		return errors.New("a profile name has 1 to 25 characters")
	}
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	return sendAppState(ctx, cli, appstate.BuildSettingPushName(name))
}

// live holds what is only true for a moment: who is online or typing, and
// recent incoming calls. In memory only.
type live struct {
	mu       sync.Mutex
	presence map[string]Presence // account|user
	calls    map[string][]Call   // account, oldest first
	changed  chan struct{}       // closed and replaced on every presence update
}

const maxCalls = 50

func newLive() *live {
	return &live{presence: map[string]Presence{}, calls: map[string][]Call{}, changed: make(chan struct{})}
}

// Presence is the last thing WhatsApp said about someone.
type Presence struct {
	Online   bool   `json:"online"`
	LastSeen int64  `json:"last_seen_millis,omitempty"`
	Activity string `json:"activity,omitempty"` // typing | recording
	at       time.Time
}

// Call is an incoming call. Status is ringing, ended or rejected.
type Call struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	Name   string `json:"name,omitempty"`
	Group  string `json:"group_jid,omitempty"`
	TS     int64  `json:"ts_millis"`
	Status string `json:"status"`
	from   types.JID
}

func (l *live) setPresence(acct, user string, change func(*Presence)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.presence[acct+"|"+user]
	change(&p)
	p.at = time.Now()
	l.presence[acct+"|"+user] = p
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *live) addCall(acct string, c Call) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if slices.ContainsFunc(l.calls[acct], func(o Call) bool { return o.ID == c.ID }) {
		return
	}
	calls := append(l.calls[acct], c)
	l.calls[acct] = calls[max(0, len(calls)-maxCalls):]
}

func (l *live) endCall(acct, id, status string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.calls[acct] {
		if c := &l.calls[acct][i]; c.ID == id && c.Status == "ringing" {
			c.Status = status
		}
	}
}

func (l *live) forget(acct string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.calls, acct)
	for k := range l.presence {
		if strings.HasPrefix(k, acct+"|") {
			delete(l.presence, k)
		}
	}
}

// noteLive records presence and call events.
func (m *Manager) noteLive(acct string, evt any) {
	if m.live == nil {
		return
	}
	call := func(b types.BasicCallMeta) {
		c := Call{ID: b.CallID, From: b.From.ToNonAD().String(), TS: b.Timestamp.UnixMilli(), Status: "ringing", from: b.From}
		if !b.GroupJID.IsEmpty() {
			c.Group = b.GroupJID.String()
		}
		m.live.addCall(acct, c)
	}
	switch v := evt.(type) {
	case *events.Presence:
		m.live.setPresence(acct, v.From.User, func(p *Presence) {
			p.Online = !v.Unavailable
			if !v.LastSeen.IsZero() {
				p.LastSeen = v.LastSeen.UnixMilli()
			}
			if v.Unavailable {
				p.Activity = ""
			}
		})
	case *events.ChatPresence:
		m.live.setPresence(acct, v.Sender.User, func(p *Presence) {
			p.Activity = ""
			if v.State == types.ChatPresenceComposing {
				p.Online, p.Activity = true, "typing"
				if v.Media == types.ChatPresenceMediaAudio {
					p.Activity = "recording"
				}
			}
		})
	case *events.CallOffer:
		call(v.BasicCallMeta)
	case *events.CallOfferNotice:
		call(v.BasicCallMeta)
	case *events.CallTerminate:
		m.live.endCall(acct, v.CallID, "ended")
	}
}

const presenceWait = 5 * time.Second

// ErrNoPresence means WhatsApp said nothing about the person.
var ErrNoPresence = errors.New("WhatsApp shared nothing about this person: they hide it, or have not talked to you")

// ContactPresence asks whether someone is online, typing, or when they last
// were. WhatsApp only answers accounts that are online themselves, so this one
// shows as online for a few seconds.
func (m *Manager) ContactPresence(ctx context.Context, account, number string) (Presence, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return Presence{}, err
	}
	jid, err := resolveJID(number)
	if err != nil {
		return Presence{}, err
	}
	if jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer {
		return Presence{}, errors.New("presence is only known for people, not groups")
	}
	start := time.Now()
	if err := cli.SendPresence(ctx, types.PresenceAvailable); err != nil {
		return Presence{}, err
	}
	defer func() { _ = cli.SendPresence(context.WithoutCancel(ctx), types.PresenceUnavailable) }()
	if err := cli.SubscribePresence(ctx, jid); err != nil {
		return Presence{}, err
	}
	var users []string
	for _, v := range m.chatJIDVariants(ctx, account, jid.String()) {
		if j, err := types.ParseJID(v); err == nil {
			users = append(users, j.User)
		}
	}
	return m.live.await(ctx, m.acct(account), users, start, presenceWait)
}

func (l *live) await(ctx context.Context, acct string, users []string, since time.Time, wait time.Duration) (Presence, error) {
	timeout := time.After(wait)
	for {
		l.mu.Lock()
		changed := l.changed
		for _, u := range users {
			if p, ok := l.presence[acct+"|"+u]; ok && !p.at.Before(since) {
				l.mu.Unlock()
				return p, nil
			}
		}
		l.mu.Unlock()
		select {
		case <-changed:
		case <-timeout:
			return Presence{}, ErrNoPresence
		case <-ctx.Done():
			return Presence{}, ctx.Err()
		}
	}
}

// Calls lists recent incoming calls, newest first.
func (m *Manager) Calls(ctx context.Context, account string) []Call {
	m.live.mu.Lock()
	out := slices.Clone(m.live.calls[m.acct(account)])
	m.live.mu.Unlock()
	slices.Reverse(out)
	for i := range out {
		out[i].Name = m.ChatName(ctx, account, out[i].From)
	}
	return out
}

// RejectCall declines an incoming call that is still ringing.
func (m *Manager) RejectCall(ctx context.Context, account, id string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	for _, c := range m.Calls(ctx, account) {
		if c.ID != id {
			continue
		}
		if c.Status != "ringing" {
			return fmt.Errorf("this call is already %s", c.Status)
		}
		if err := cli.RejectCall(ctx, c.from, id); err != nil {
			return err
		}
		m.live.endCall(m.acct(account), id, "rejected")
		return nil
	}
	return fmt.Errorf("no recent call %q", id)
}
