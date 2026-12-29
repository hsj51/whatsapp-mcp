package wa

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

func TestChatPatch(t *testing.T) {
	group := types.JID{User: "9", Server: types.GroupServer}
	last := &appstore.Message{ID: "m", ChatJID: "9@g.us", SenderJID: "55:4@lid", TS: 5000}
	for action, index := range map[string]string{"archive": "archive", "unarchive": "archive", "pin": "pin_v1", "mute": "mute", "mark_unread": "markChatAsRead", "delete": "deleteChat"} {
		p, err := chatPatch(group, last, action, 0)
		if err != nil || p.Mutations[0].Index[0] != index || p.Mutations[0].Index[1] != "9@g.us" {
			t.Errorf("%s: %+v, %v", action, p, err)
		}
	}
	p, _ := chatPatch(group, last, "archive", 0)
	r := p.Mutations[0].Value.GetArchiveChatAction().GetMessageRange()
	if key := r.GetMessages()[0].GetKey(); r.GetLastMessageTimestamp() != 5 || key.GetID() != "m" || key.GetParticipant() != "55@lid" {
		t.Errorf("range = %v", r)
	}
	if p, _ = chatPatch(group, last, "delete", 0); p.Mutations[0].Index[2] != "0" {
		t.Error("deleting a chat would also delete saved media from the phone")
	}
	if _, err := chatPatch(group, nil, "delete", 0); err == nil {
		t.Error("deleted a chat without knowing its last message")
	}
	if _, err := chatPatch(group, last, "explode", 0); err == nil {
		t.Error("unknown action accepted")
	}
}

func TestStarPatch(t *testing.T) {
	for name, c := range map[string]struct {
		msg  appstore.Message
		want []string
	}{
		"someone's in a group": {appstore.Message{ID: "m", ChatJID: "9@g.us", SenderJID: "55:4@lid"}, []string{"star", "9@g.us", "m", "0", "55@lid"}},
		"mine in a group":      {appstore.Message{ID: "m", ChatJID: "9@g.us", SenderJID: "1:4@lid", FromMe: true}, []string{"star", "9@g.us", "m", "1", "0"}},
		"direct chat":          {appstore.Message{ID: "m", ChatJID: "55@lid", SenderJID: "55:4@lid"}, []string{"star", "55@lid", "m", "0", "0"}},
	} {
		if p, err := starPatch(c.msg, true); err != nil || !slices.Equal(p.Mutations[0].Index, c.want) {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
}

func TestLatestInPicksTheChatInUse(t *testing.T) {
	m, _, _ := activityFixture(t)
	ctx := context.Background()
	pn, lid := types.JID{User: "55", Server: types.DefaultUserServer}, types.JID{User: "77", Server: types.HiddenUserServer}
	if err := m.lookupClient(testAcct).Store.LIDs.PutLIDMapping(ctx, lid, pn); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []appstore.Message{{ID: "old", ChatJID: pn.String(), TS: 1}, {ID: "new", ChatJID: lid.String(), TS: 2}} {
		if err := m.store.SaveMessage(ctx, testAcct, msg); err != nil {
			t.Fatal(err)
		}
	}
	if jid, last, err := m.latestIn(ctx, testAcct, "55"); err != nil || jid != lid || last.ID != "new" {
		t.Fatalf("latestIn = %v %+v %v", jid, last, err)
	}
}

func TestPresenceWaitsForAFreshAnswer(t *testing.T) {
	m := &Manager{live: newLive()}
	ctx, jid := context.Background(), types.JID{User: "55", Server: types.HiddenUserServer}
	m.noteLive("a", &events.Presence{From: jid})
	since := time.Now().Add(time.Millisecond)
	if _, err := m.live.await(ctx, "a", []string{"55"}, since, 20*time.Millisecond); !errors.Is(err, ErrNoPresence) {
		t.Fatalf("used a stale answer: %v", err)
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		m.noteLive("b", &events.Presence{From: jid}) // another account's
		m.noteLive("a", &events.Presence{From: jid, Unavailable: true, LastSeen: time.UnixMilli(7)})
	}()
	if p, err := m.live.await(ctx, "a", []string{"99", "55"}, since, 5*time.Second); err != nil || p.Online || p.LastSeen != 7 {
		t.Fatalf("presence = %+v, %v", p, err)
	}
}

func TestCallsAreListedPerAccountUntilEnded(t *testing.T) {
	m := &Manager{live: newLive()}
	offer := func(id string) *events.CallOffer {
		return &events.CallOffer{BasicCallMeta: types.BasicCallMeta{CallID: id, From: types.JID{User: "55", Server: types.DefaultUserServer}}}
	}
	for range maxCalls + 5 {
		m.noteLive("a", offer("x"))
	}
	m.noteLive("a", offer("y"))
	m.noteLive("a", &events.CallTerminate{BasicCallMeta: types.BasicCallMeta{CallID: "x"}})
	if c := m.live.calls["a"]; len(c) != 2 || c[0].Status != "ended" || c[1].Status != "ringing" || len(m.live.calls["b"]) != 0 {
		t.Fatalf("calls = %+v", c)
	}
	m.live.forget("a")
	if len(m.live.calls["a"]) != 0 {
		t.Fatal("calls survived the account")
	}
}

func TestPrivacyRulesMatchWhatIsShown(t *testing.T) {
	m := &Manager{}
	for _, bad := range [][2]string{{"nope", "all"}, {"read_receipts", "contacts"}, {"last_seen", "contact_blacklist"}} {
		if _, err := m.SetPrivacy(context.Background(), "a", bad[0], bad[1]); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestSettingsOutOfSyncAreRepaired(t *testing.T) {
	bad, other := fmt.Errorf("conflict: %w", appstate.ErrMismatchingLTHash), errors.New("offline")
	for name, c := range map[string]struct {
		first, refetch error
		want           string // calls made
		ok             bool
	}{
		"in sync":         {nil, nil, "s", true},
		"other error":     {other, nil, "s", false},
		"refetch repairs": {bad, nil, "srs", true},
		"refetch fails":   {bad, other, "sr", false},
		"needs the phone": {bad, bad, "srp", false},
	} {
		calls := ""
		err := withRepair(func() error {
			calls += "s"
			if calls == "s" {
				return c.first
			}
			return nil
		}, func() error { calls += "r"; return c.refetch }, func() error { calls += "p"; return nil })
		if calls != c.want || (err == nil) != c.ok {
			t.Errorf("%s: calls %q, err %v", name, calls, err)
		}
	}
}
