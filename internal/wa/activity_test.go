package wa

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

const (
	testAcct  = "5511111111111"
	testGroup = "123@g.us"
)

// activityFixture is a manager with one linked account and a second client that
// plays another member of the group.
func activityFixture(t *testing.T) (m *Manager, me, other *whatsmeow.Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st, db, err := appstore.Open("file:"+filepath.Join(t.TempDir(), "a.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if m, err = New(ctx, db, false, st, "", WithHistorySyncDefaultOff()); err != nil {
		t.Fatal(err)
	}
	client := func(user string) *whatsmeow.Client {
		dev := m.container.NewDevice()
		dev.ID = &types.JID{User: user, Device: 3, Server: types.DefaultUserServer}
		dev.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64),
			AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
		if err := m.container.PutDevice(ctx, dev); err != nil {
			t.Fatal(err)
		}
		return whatsmeow.NewClient(dev, waLog.Noop)
	}
	me, other = client(testAcct), client("5522222222222")
	m.clients[testAcct] = me
	return m, me, other
}

// flush waits until everything queued so far has been written.
func flush(t *testing.T, m *Manager) {
	t.Helper()
	ch := make(chan struct{})
	m.enqueueWork(testAcct, func(context.Context) error { close(ch); return nil })
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("writer is stuck")
	}
}

func groupMsg(id, sender string, at int64, msg *waE2E.Message) *events.Message {
	return (&events.Message{RawMessage: msg, Info: types.MessageInfo{ID: id, Timestamp: time.Unix(at, 0),
		MessageSource: types.MessageSource{Chat: types.JID{User: "123", Server: types.GroupServer}, IsGroup: true,
			Sender: types.JID{User: sender, Device: 3, Server: types.DefaultUserServer}, IsFromMe: sender == testAcct}}}).UnwrapRaw()
}

func protocolMsg(typ waE2E.ProtocolMessage_Type, id string, edited *waE2E.Message) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: typ.Enum(), Key: &waCommon.MessageKey{ID: &id}, EditedMessage: edited}}
}

func text(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func TestChangesAttachToTheirMessage(t *testing.T) {
	m, me, other := activityFixture(t)
	ctx, on := context.Background(), m.handler(me)
	const a, b = "5522222222222", "5533333333333"
	react := func(id, emoji string) *waE2E.Message {
		return &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: &id}, Text: &emoji}}
	}

	poll := me.BuildPollCreation("Lunch?", []string{"Pizza", "Sushi"}, 1)
	on(groupMsg("poll", testAcct, 100, poll))
	on(groupMsg("t1", a, 101, text("helo")))
	on(groupMsg("t2", b, 102, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("answer"), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("t1")}}}))
	on(groupMsg("r1", b, 103, react("t1", "👍")))
	on(groupMsg("r2", b, 104, react("t1", "❤️")))
	on(groupMsg("r3", testAcct, 104, react("t1", "🎉")))
	on(groupMsg("r4", a, 104, react("t1", "😀")))
	on(groupMsg("r5", a, 105, react("t1", "")))
	on(groupMsg("e1", b, 106, protocolMsg(waE2E.ProtocolMessage_MESSAGE_EDIT, "t1", text("forged"))))
	on(groupMsg("e2", a, 107, protocolMsg(waE2E.ProtocolMessage_MESSAGE_EDIT, "t1", text("hello"))))

	// A real vote: encrypted by the other member with the poll's secret.
	pollInfo := groupMsg("poll", testAcct, 100, poll).Info
	secret := poll.GetMessageContextInfo().GetMessageSecret()
	for _, cli := range []*whatsmeow.Client{me, other} {
		if err := cli.Store.MsgSecrets.PutMessageSecret(ctx, pollInfo.Chat, pollInfo.Sender, "poll", secret); err != nil {
			t.Fatal(err)
		}
	}
	pollInfo.IsFromMe = false // as the voter sees it
	vote, err := other.BuildPollVote(ctx, &pollInfo, []string{"Sushi"})
	if err != nil {
		t.Fatal(err)
	}
	on(groupMsg("v1", a, 108, vote))
	flush(t, m)

	msgs, err := m.ListMessages(ctx, testAcct, testGroup, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("changes were stored as messages: %+v", msgs)
	}
	acts, err := m.Activities(ctx, testAcct, msgs, false)
	if err != nil {
		t.Fatal(err)
	}
	if r := acts["t1"].Reactions; len(r) != 2 || r[0].Emoji+r[1].Emoji != "❤️🎉" {
		t.Errorf("reactions = %+v", r)
	}
	if r := acts["t2"].ReplyTo; r == nil || r.ID != "t1" || r.Body != "hello" {
		t.Errorf("reply = %+v", r)
	}
	if p := acts["poll"].Poll; len(p) != 2 || p[0].Votes != 0 || p[1].Votes != 1 || p[1].Option != "Sushi" || p[1].Voters[0] != "+"+a {
		t.Errorf("poll = %+v", p)
	}
}

func TestDeletionNeedsTheAuthorOrAnAdmin(t *testing.T) {
	m, me, _ := activityFixture(t)
	ctx, on := context.Background(), m.handler(me)
	deleted := func(id, body string) bool {
		flush(t, m)
		msg, err := m.store.GetMessage(ctx, testAcct, id)
		if err != nil || msg == nil {
			t.Fatalf("%s: %v %v", id, msg, err)
		}
		if msg.Body != body {
			t.Fatalf("%s lost its content: %q", id, msg.Body)
		}
		return msg.DeletedTS != 0
	}
	on(groupMsg("1", "55a", 100, text("one")))
	on(groupMsg("2", "55a", 100, text("two")))
	revoke := func(sender, id string) *events.Message {
		return groupMsg("x"+id, sender, 101, protocolMsg(waE2E.ProtocolMessage_REVOKE, id, nil))
	}
	on(revoke("55b", "1"))
	if deleted("1", "one") {
		t.Fatal("a stranger deleted a message")
	}
	on(revoke("55a", "1"))
	if !deleted("1", "one") {
		t.Fatal("author could not delete")
	}
	admin := revoke("55b", "2")
	admin.Info.Edit = types.EditAttributeAdminRevoke
	elsewhere := *admin
	elsewhere.Info.Chat.User = "999"
	on(&elsewhere)
	if deleted("2", "two") {
		t.Fatal("an admin of another group deleted a message")
	}
	on(admin)
	if !deleted("2", "two") {
		t.Fatal("admin could not delete")
	}
}

func TestReceiptsAndUnread(t *testing.T) {
	m, me, _ := activityFixture(t)
	ctx, on := context.Background(), m.handler(me)
	mine := groupMsg("m1", testAcct, 100, text("hi all"))
	receipt := func(sender string, typ types.ReceiptType, id string) *events.Receipt {
		src := mine.Info.MessageSource
		src.Sender.User, src.IsFromMe = sender, sender == testAcct
		return &events.Receipt{MessageSource: src, MessageIDs: []string{id}, Type: typ, Timestamp: time.Unix(200, 0)}
	}
	on(receipt("55a", types.ReceiptTypeDelivered, "m1")) // may beat our own copy of the message
	on(mine)
	on(receipt("55a", types.ReceiptTypeRead, "m1"))
	on(receipt("55b", types.ReceiptTypeDelivered, "m1"))
	on(receipt("55b", types.ReceiptTypeRetry, "m1"))
	flush(t, m)
	msg, err := m.MessageByID(ctx, testAcct, "m1")
	if err != nil {
		t.Fatal(err)
	}
	acts, err := m.Activities(ctx, testAcct, []appstore.Message{*msg}, true)
	if a := acts["m1"]; err != nil || a.Delivered != 2 || a.Read != 1 || a.ReadBy[0].Name != "+55a" {
		t.Fatalf("receipts = %+v, %v", a, err)
	}

	unread := func(want int) {
		t.Helper()
		flush(t, m)
		got, err := m.UnreadCounts(ctx, testAcct)
		if err != nil || got[testGroup] != want {
			t.Fatalf("unread = %v, %v; want %d", got, err, want)
		}
	}
	on(groupMsg("i1", "55a", 110, text("x")))
	on(groupMsg("i2", "55a", 120, text("y")))
	unread(2)
	on(receipt(testAcct, types.ReceiptTypeRead, "i1")) // read on the phone
	unread(1)
	on(receipt(testAcct, types.ReceiptTypeReadSelf, "i2"))
	unread(0)
}

// A message that first could not be decrypted and turns out to be a reaction
// must not leave the "could not decrypt" row behind.
func TestPlaceholderOfAReactionIsRemoved(t *testing.T) {
	m, me, _ := activityFixture(t)
	on := m.handler(me)
	r := groupMsg("r", "55a", 100, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("t")}, Text: proto.String("👍")}})
	on(&events.UndecryptableMessage{Info: r.Info})
	on(r)
	flush(t, m)
	if msg, err := m.store.GetMessage(context.Background(), testAcct, "r"); err != nil || msg != nil {
		t.Fatalf("left behind: %+v, %v", msg, err)
	}
}

func TestForwarded(t *testing.T) {
	img, _ := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String("/p")}})
	if msg, err := forwarded(appstore.Message{Body: "hi"}); err != nil || msg.GetExtendedTextMessage().GetText() != "hi" || !messageContext(msg).GetIsForwarded() {
		t.Errorf("text: %v, %v", msg, err)
	}
	if msg, err := forwarded(appstore.Message{Body: "cap", MediaType: "image", MediaProto: img}); err != nil ||
		msg.GetImageMessage().GetCaption() != "cap" || msg.GetImageMessage().GetDirectPath() != "/p" || !messageContext(msg).GetIsForwarded() {
		t.Errorf("image: %v, %v", msg, err)
	}
	for name, s := range map[string]appstore.Message{
		"view once": {Body: viewOnceBody, MediaType: "view_once"},
		"poll":      {Body: "q", PollOptions: "[]"}, "empty": {}, "unreadable": {Body: undecryptableBody},
	} {
		if _, err := forwarded(s); err == nil {
			t.Errorf("%s was forwarded", name)
		}
	}
}

func TestDownloadTicket(t *testing.T) {
	u := newUploads()
	ticket, media, err := u.create("a", "msg1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.receive(ticket, strings.NewReader("x"), 1); err == nil {
		t.Fatal("a download link took an upload")
	}
	if _, err := u.get("a", media); err == nil {
		t.Fatal("a download link served as an uploaded file")
	}
	if acct, id, ok := u.takeDownload(ticket); !ok || acct != "a" || id != "msg1" {
		t.Fatalf("take = %q %q %v", acct, id, ok)
	}
	if _, _, ok := u.takeDownload(ticket); ok || len(u.byID) != 0 {
		t.Fatal("link worked twice")
	}
	up, _, _ := u.create("a", "")
	if _, _, ok := u.takeDownload(up); ok {
		t.Fatal("an upload link served a download")
	}
}

func TestCappedFileStopsLyingSizes(t *testing.T) {
	c := &cappedFile{left: 3}
	if _, err := c.ReadFrom(strings.NewReader("four")); err == nil {
		t.Fatal("wrote past the budget")
	}
}

// Whatever a person can see as a message must have a body, or it is dropped.
func TestMessagesWithoutTextStillShow(t *testing.T) {
	lat := proto.Float64(18.52)
	for want, msg := range map[string]*waE2E.Message{
		"[location 18.520000, 18.520000]":      {LocationMessage: &waE2E.LocationMessage{DegreesLatitude: lat, DegreesLongitude: lat}},
		"[live location 18.520000, 18.520000]": {LiveLocationMessage: &waE2E.LiveLocationMessage{DegreesLatitude: lat, DegreesLongitude: lat}},
		"[contacts] Ann, Bo": {ContactsArrayMessage: &waE2E.ContactsArrayMessage{Contacts: []*waE2E.ContactMessage{
			{DisplayName: proto.String("Ann")}, {DisplayName: proto.String("Bo")}}}},
	} {
		if got := messageText(msg); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
