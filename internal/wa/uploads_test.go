package wa

import (
	"errors"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

func TestUploadIsSingleUseOwnedAndDeleted(t *testing.T) {
	u := newUploads()
	ticket, media, err := u.create("a", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.get("a", media); err == nil {
		t.Fatal("got a file before it was uploaded")
	}
	if _, err := u.receive(ticket, strings.NewReader("hello"), 5); err != nil {
		t.Fatal(err)
	}
	if _, err := u.receive(ticket, strings.NewReader("other"), 5); !errors.Is(err, ErrUploadLink) {
		t.Fatalf("second use of a link: %v", err)
	}
	if _, err := u.get("b", media); err == nil {
		t.Fatal("another account read the file")
	}
	if b, err := u.get("a", media); err != nil || string(b) != "hello" {
		t.Fatalf("get = %q, %v", b, err)
	}
	u.drop(strings.TrimPrefix(media, uploadPrefix))
	if _, err := u.get("a", media); err == nil || u.held != 0 || len(u.byID) != 0 {
		t.Fatalf("file survived deletion: held=%d", u.held)
	}
}

func TestUploadLimits(t *testing.T) {
	u := newUploads()
	ticket, _, _ := u.create("a", "")
	for _, size := range []int64{-1, 0, MaxUploadBytes + 1} {
		if _, err := u.receive(ticket, strings.NewReader("x"), size); !errors.Is(err, ErrUploadSize) {
			t.Fatalf("size %d: %v", size, err)
		}
	}
	// A cut-off upload leaves nothing behind.
	if _, err := u.receive(ticket, strings.NewReader("x"), 5); err == nil || u.held != 0 || len(u.byID) != 0 {
		t.Fatalf("truncated upload: err=%v held=%d", err, u.held)
	}
	for i := 0; i < maxUploadsPerAccount; i++ {
		if _, _, err := u.create("a", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := u.create("a", ""); !errors.Is(err, ErrUploadFull) {
		t.Fatalf("over the per-account cap: %v", err)
	}
	ticket, _, _ = u.create("b", "")
	u.held = maxHeldBytes
	if _, err := u.receive(ticket, strings.NewReader("x"), 1); !errors.Is(err, ErrUploadFull) {
		t.Fatalf("over the memory cap: %v", err)
	}
}

func TestSniffMimeKnowsPhoneFormats(t *testing.T) {
	for in, want := range map[string]string{
		"\x00\x00\x00\x18ftypheic\x00\x00": "image/heic",
		"\x00\x00\x00\x14ftypqt  \x00\x00": "video/quicktime",
		"\xff\xd8\xff\xe0":                 "image/jpeg",
	} {
		if got := sniffMime([]byte(in)); got != want {
			t.Errorf("sniffMime(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestQuote(t *testing.T) {
	self := types.JID{User: "551", Device: 7, Server: types.DefaultUserServer}
	cases := []struct {
		name string
		msg  appstore.Message
		want string // participant; "" = refused
	}{
		{"device part dropped", appstore.Message{ID: "1", ChatJID: "9@g.us", SenderJID: "552:3@s.whatsapp.net"}, "552@s.whatsapp.net"},
		{"own message without sender", appstore.Message{ID: "1", ChatJID: "9@g.us", FromMe: true}, "551@s.whatsapp.net"},
		{"direct chat without sender", appstore.Message{ID: "1", ChatJID: "553@lid"}, "553@lid"},
		{"group without sender", appstore.Message{ID: "1", ChatJID: "9@g.us"}, ""},
	}
	for _, c := range cases {
		c.msg.Body = "oi"
		ci := &waE2E.ContextInfo{}
		err := quote(ci, c.msg, self)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: accepted", c.name)
			}
			continue
		}
		if err != nil || ci.GetParticipant() != c.want || ci.GetStanzaID() != "1" || ci.GetQuotedMessage().GetConversation() != "oi" {
			t.Errorf("%s: %v, %v", c.name, ci, err)
		}
	}
}
