package wa

import (
	"slices"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestTextWithoutMentionsStaysPlain(t *testing.T) {
	msg := textMessage("oi", mentionContext(nil))
	if msg.GetConversation() != "oi" || msg.GetExtendedTextMessage() != nil {
		t.Fatalf("plain text became %v", msg)
	}
}

func TestMentionsAreCarriedOnceEach(t *testing.T) {
	ana := types.NewJID("5511111111111", types.DefaultUserServer)
	bia := types.NewJID("22222", types.HiddenUserServer)
	msg := textMessage("@5511111111111 bom dia", mentionContext([]types.JID{ana, bia, ana}))
	ext := msg.GetExtendedTextMessage()
	if ext.GetText() != "@5511111111111 bom dia" {
		t.Fatalf("text = %q", ext.GetText())
	}
	if got, want := ext.GetContextInfo().GetMentionedJID(), []string{ana.String(), bia.String()}; !slices.Equal(got, want) {
		t.Fatalf("mentioned = %v, want %v", got, want)
	}
}

func TestMentionAllLeavesOutTheSender(t *testing.T) {
	self := types.NewJID("5521000000000", types.DefaultUserServer)
	selfLID := types.NewJID("999", types.HiddenUserServer)
	others := []types.JID{types.NewJID("5511111111111", types.DefaultUserServer), types.NewJID("123", types.HiddenUserServer)}
	participants := []types.GroupParticipant{{JID: others[0]}, {JID: types.NewJID("999", types.HiddenUserServer)}, {JID: others[1]}}
	if got := groupMembersExcept(participants, self, selfLID); !slices.Equal(got, others) {
		t.Fatalf("members = %v, want %v", got, others)
	}
}

func TestMentionsMustBeNumbers(t *testing.T) {
	if _, err := resolveMentions([]string{"nobody"}); err == nil {
		t.Fatal("a mention with no number was accepted")
	}
}
