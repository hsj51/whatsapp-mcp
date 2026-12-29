package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, _, err := Open("file:"+filepath.Join(t.TempDir(), "a.db")+"?_pragma=busy_timeout(5000)", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSearchMessages(t *testing.T) {
	st, ctx := openTest(t), context.Background()
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, m := range []Message{
		{ID: "1", ChatJID: "g@g.us", SenderJID: "551:7@s.whatsapp.net", Body: "The Invoice for June", TS: day.UnixMilli()},
		{ID: "2", ChatJID: "g@g.us", SenderJID: "5519@s.whatsapp.net", Body: "invoice 100% paid", TS: day.Add(time.Hour).UnixMilli()},
		{ID: "3", ChatJID: "x@s.whatsapp.net", FromMe: true, Body: "ÉCOLE", MediaType: "document", TS: day.Add(2 * time.Hour).UnixMilli()},
		{ID: "4", ChatJID: "g@g.us", TS: day.Add(3 * time.Hour).UnixMilli()}, // nothing to show
	} {
		if err := st.SaveMessage(ctx, "a", m); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveMessage(ctx, "b", Message{ID: "9", ChatJID: "g@g.us", Body: "invoice of someone else"}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		q    Search
		want []string
	}{
		"any case, own account only": {Search{Text: "INVOICE"}, []string{"2", "1"}},
		"all words, any order":       {Search{Text: "june invoice"}, []string{"1"}},
		"wildcards are literal":      {Search{Text: "0%"}, []string{"2"}},
		"accents as typed":           {Search{Text: "ÉCOLE"}, []string{"3"}},
		"sender on any device":       {Search{SenderJIDs: []string{"551@s.whatsapp.net"}}, []string{"1"}},
		"from me":                    {Search{FromMe: true}, []string{"3"}},
		"media":                      {Search{MediaType: "document"}, []string{"3"}},
		"chat":                       {Search{ChatJIDs: []string{"x@lid", "x@s.whatsapp.net"}}, []string{"3"}},
		"dates":                      {Search{After: day.Add(time.Hour), Before: day.Add(2 * time.Hour)}, []string{"2"}},
	} {
		c.q.Limit = 10
		got, err := st.SearchMessages(ctx, "a", c.q)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var ids []string
		for _, m := range got {
			ids = append(ids, m.ID)
		}
		if !slices.Equal(ids, c.want) {
			t.Errorf("%s: %v, want %v", name, ids, c.want)
		}
	}
}

func TestUnreadCounts(t *testing.T) {
	st, ctx := openTest(t), context.Background()
	save := func(id, chat string, ts int64, fromMe bool) {
		if err := st.SaveMessage(ctx, "a", Message{ID: id, ChatJID: chat, TS: ts, FromMe: fromMe, Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	unread := func(chat string, want int) {
		t.Helper()
		got, err := st.UnreadCounts(ctx, "a")
		if err != nil || got[chat] != want {
			t.Fatalf("unread %s = %d (%v), want %d", chat, got[chat], err, want)
		}
	}
	save("1", "c", 1000, false)
	save("2", "c", 2000, false)
	unread("c", 2)
	if err := st.MarkChatRead(ctx, "a", []string{"c"}, 1000); err != nil {
		t.Fatal(err)
	}
	unread("c", 1)
	save("3", "c", 3000, true) // answering reads the chat
	unread("c", 0)
	save("4", "c", 4000, false)
	unread("c", 1)
	if err := st.MarkChatRead(ctx, "a", []string{"c"}, 1000); err != nil { // a late, older receipt
		t.Fatal(err)
	}
	unread("c", 1)

	// Imported history is old news, on a new chat and below an existing mark.
	if err := st.SaveHistoryBatch(ctx, "a", []Message{{ID: "h1", ChatJID: "h", TS: 500, Body: "x"}, {ID: "h2", ChatJID: "c", TS: 100, Body: "x"}}); err != nil {
		t.Fatal(err)
	}
	unread("h", 0)
	unread("c", 1)

	// A database from before read marks starts with everything read.
	if _, err := st.db.Exec(`UPDATE chats SET read_ts=NULL`); err != nil {
		t.Fatal(err)
	}
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	unread("c", 0)
}

func TestEventsNewestWinsAndDeletedMessagesStay(t *testing.T) {
	st, ctx := openTest(t), context.Background()
	if err := st.SaveMessage(ctx, "a", Message{ID: "1", ChatJID: "c", TS: 10, Body: "x", MediaType: "image", MediaProto: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []Event{{"1", "p", EventReaction, "👍", 20}, {"1", "p", EventReaction, "❤️", 30}, {"1", "p", EventReaction, "👍", 25}, {"1", "p", EventRead, "", 21}} {
		if err := st.SaveEvents(ctx, "a", []Event{e}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.Events(ctx, "a", []string{"1"})
	if err != nil || len(got["1"]) != 2 || got["1"][1].Value != "❤️" {
		t.Fatalf("events = %+v, %v", got, err)
	}
	if err := st.MarkDeleted(ctx, "a", "1", 40); err != nil {
		t.Fatal(err)
	}
	// Neither a second deletion nor history changes the mark or the content.
	if err := st.MarkDeleted(ctx, "a", "1", 99); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveHistoryBatch(ctx, "a", []Message{{ID: "1", ChatJID: "c", TS: 10, Body: "x", MediaType: "image", MediaProto: []byte{1}}}); err != nil {
		t.Fatal(err)
	}
	m, _ := st.GetMessage(ctx, "a", "1")
	got, _ = st.Events(ctx, "a", []string{"1"})
	if m.DeletedTS != 40 || m.Body != "x" || m.MediaType != "image" || len(m.MediaProto) != 1 || len(got["1"]) != 2 {
		t.Fatalf("after delete: %+v, events %v", m, got)
	}

	if err := st.SaveEvents(ctx, "a", []Event{{"gone", "p", EventRead, "", 5}, {"1", "p", EventRead, "", 5}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteMessagesBefore(ctx, 8, 0); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Events(ctx, "a", []string{"gone", "1"}); len(got["gone"]) != 0 || len(got["1"]) != 2 {
		t.Fatalf("retention kept %v", got)
	}
}

func TestDeleteChatOnlyTouchesThatChat(t *testing.T) {
	st, ctx := openTest(t), context.Background()
	for _, m := range []Message{{ID: "1", ChatJID: "c", TS: 1}, {ID: "2", ChatJID: "d", TS: 1}} {
		if err := st.SaveMessage(ctx, "a", m); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveEvents(ctx, "a", []Event{{m.ID, "p", EventRead, "", 1}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveMessage(ctx, "b", Message{ID: "1", ChatJID: "c", TS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteChat(ctx, "a", []string{"c"}, 5); err != nil {
		t.Fatal(err)
	}
	chats, _ := st.ListChats(ctx, "a", 10)
	evs, _ := st.Events(ctx, "a", []string{"1", "2"})
	other, _ := st.GetMessage(ctx, "b", "1")
	if len(chats) != 1 || chats[0].JID != "d" || len(evs["1"]) != 0 || len(evs["2"]) != 1 || other == nil {
		t.Fatalf("chats %v, events %v, other account %v", chats, evs, other)
	}
}

// Opening a database written by the previous version keeps its messages and
// adds what is new.
func TestInitUpgradesAnOlderDatabase(t *testing.T) {
	ctx := context.Background()
	st, db, err := Open("file:"+filepath.Join(t.TempDir(), "old.db")+"?_pragma=busy_timeout(5000)", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE chats (account_jid TEXT NOT NULL, jid TEXT NOT NULL, name TEXT, last_ts BIGINT, PRIMARY KEY (account_jid, jid))`,
		`CREATE TABLE messages (account_jid TEXT NOT NULL, id TEXT NOT NULL, chat_jid TEXT NOT NULL, sender_jid TEXT, from_me BOOLEAN, ts BIGINT, body TEXT, media_type TEXT, stored_at BIGINT, media BLOB, PRIMARY KEY (account_jid, id))`,
		`INSERT INTO chats VALUES ('a','c','Ann',9)`,
		`INSERT INTO messages VALUES ('a','1','c','p',false,9,'old text','',9,NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // every start runs it
		if err := st.Init(ctx); err != nil {
			t.Fatal(err)
		}
	}
	msgs, err := st.ListMessages(ctx, "a", "c", 10)
	unread, uerr := st.UnreadCounts(ctx, "a")
	if err != nil || uerr != nil || len(msgs) != 1 || msgs[0].Body != "old text" || len(unread) != 0 {
		t.Fatalf("after upgrade: %+v, unread %v, %v %v", msgs, unread, err, uerr)
	}
}
