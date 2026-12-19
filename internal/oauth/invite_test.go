package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func newTestMembers(t *testing.T, st *Store, static map[string]bool) *Members {
	t.Helper()
	m := NewMembers(st.db, static)
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m
}

// flowFrom pulls the flow id out of /authorize's redirect to /login.
func flowFrom(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize = %d (%s)", rec.Code, rec.Body.String())
	}
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("authFlow")
}

type gate struct {
	t      *testing.T
	h      *Handlers
	mux    *http.ServeMux
	pairer *fakePairer
	client *Client
}

func newGate(t *testing.T, members *Members, st *Store) *gate {
	pairer := newFakePairer()
	mux := http.NewServeMux()
	h := NewHandlers(st, pairer, testIssuer, Config{Members: members, MaxFlows: 100, MaxFlowsPerIP: 100})
	h.Register(mux, http.NotFoundHandler())
	return &gate{t: t, h: h, mux: mux, pairer: pairer, client: st.RegisterClient([]string{loopbackURI}, "ok")}
}

func (g *gate) authorize(ip string) string {
	return flowFrom(g.t, serve(g.mux, http.MethodGet, authorizeURL(g.client.ID, loopbackURI, ""), ip, ""))
}

func (g *gate) unlock(flow, ip, body string) *httptest.ResponseRecorder {
	return serve(g.mux, http.MethodPost, "/login/unlock?authFlow="+flow, ip, body)
}

func TestMembersOneTimeInvites(t *testing.T) {
	ctx := context.Background()
	m := newTestMembers(t, newHardenedStore(t), map[string]bool{"15550000000": true})
	code, err := m.CreateInvite(ctx, "for bob")
	if err != nil {
		t.Fatal(err)
	}
	hash, ok := m.UsableInvite(ctx, code)
	if !ok {
		t.Fatal("a new invite must be usable")
	}
	if _, ok := m.UsableInvite(ctx, "nope-nope-nope-nope"); ok {
		t.Fatal("an unknown code must not be usable")
	}
	if m.IsMember(ctx, "15551111111") {
		t.Fatal("not a member before joining")
	}
	if err := m.Join(ctx, hash, "15551111111"); err != nil {
		t.Fatal(err)
	}
	if !m.IsMember(ctx, "15551111111") || !m.IsMember(ctx, "15550000000") {
		t.Fatal("joined and ALLOWED_NUMBERS numbers are members")
	}
	if _, ok := m.UsableInvite(ctx, code); ok {
		t.Fatal("a used invite must not be usable again")
	}
	if err := m.Join(ctx, hash, "15552222222"); !errors.Is(err, ErrInviteUsed) {
		t.Fatalf("second join with one invite = %v, want ErrInviteUsed", err)
	}
	if m.IsMember(ctx, "15552222222") {
		t.Fatal("a refused join must not add a member")
	}
	lines, err := m.Report(ctx)
	if err != nil || len(lines) != 3 || !strings.Contains(lines[0], "used by 15551111111") {
		t.Fatalf("report = %q, %v", lines, err)
	}
	if removed, err := m.RemoveMember(ctx, "15551111111"); err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if m.IsMember(ctx, "15551111111") {
		t.Fatal("a removed member must lose access")
	}
}

func TestInviteGatesPairingAndIsUsedOnce(t *testing.T) {
	ctx := context.Background()
	st := newHardenedStore(t)
	members := newTestMembers(t, st, nil)
	g := newGate(t, members, st)
	code, _ := members.CreateInvite(ctx, "")

	flow := g.authorize("10.9.0.1")
	if started, _ := g.pairer.counts(); started != 0 {
		t.Fatal("pairing must not start before a code or member choice")
	}
	if body := serve(g.mux, http.MethodGet, "/login/status?authFlow="+flow, "10.9.0.1", "").Body.String(); !strings.Contains(body, `"locked"`) {
		t.Fatalf("status before unlock = %s, want locked", body)
	}
	if body := serve(g.mux, http.MethodGet, "/login?authFlow="+flow, "10.9.0.1", "").Body.String(); !strings.Contains(body, "Mobile number or invite code") {
		t.Fatal("login page must ask for a number or an invite code")
	}
	if got := g.unlock(flow, "10.9.0.1", `{"value":"wrong-code-0000"}`).Code; got != http.StatusForbidden {
		t.Fatalf("wrong code = %d, want 403", got)
	}
	if got := g.unlock(flow, "10.9.0.1", `{"value":"`+code+`"}`).Code; got != http.StatusOK {
		t.Fatalf("right code = %d", got)
	}
	if got := g.unlock(flow, "10.9.0.1", `{"value":"`+code+`"}`).Code; got != http.StatusOK {
		t.Fatalf("double submit = %d", got)
	}
	if started, _ := g.pairer.counts(); started != 1 {
		t.Fatalf("started %d pairings, want exactly 1", started)
	}

	// A second person entered the same code before the first one scanned.
	flow2 := g.authorize("10.9.0.2")
	if got := g.unlock(flow2, "10.9.0.2", `{"value":"`+code+`"}`).Code; got != http.StatusOK {
		t.Fatalf("same unused code in a second flow = %d", got)
	}
	if err := g.h.ApprovePairing(flow, "15551111111"); err != nil {
		t.Fatalf("first scan with the invite: %v", err)
	}
	if err := g.h.ApprovePairing(flow2, "15552222222"); !errors.Is(err, ErrInviteUsed) {
		t.Fatalf("second scan on the used invite = %v, want ErrInviteUsed", err)
	}
	if !members.IsMember(ctx, "15551111111") || members.IsMember(ctx, "15552222222") {
		t.Fatal("exactly the first number joins")
	}

	// Once used, the code no longer opens the page for anyone.
	flow3 := g.authorize("10.9.0.3")
	if got := g.unlock(flow3, "10.9.0.3", `{"value":"`+code+`"}`).Code; got != http.StatusForbidden {
		t.Fatalf("used code = %d, want 403", got)
	}
}

func TestMembersLogInWithTheirNumber(t *testing.T) {
	ctx := context.Background()
	st := newHardenedStore(t)
	members := newTestMembers(t, st, map[string]bool{"15550000000": true})
	g := newGate(t, members, st)
	code, _ := members.CreateInvite(ctx, "")
	hash, _ := members.UsableInvite(ctx, code)
	if err := members.Join(ctx, hash, "15551111111"); err != nil {
		t.Fatal(err)
	}

	for _, typed := range []string{"+1 555 111 1111", "15550000000"} {
		flow := g.authorize("10.9.5.1")
		if got := g.unlock(flow, "10.9.5.1", `{"value":"`+typed+`"}`).Code; got != http.StatusOK {
			t.Fatalf("member number %q = %d", typed, got)
		}
		if err := g.h.ApprovePairing(flow, numberLike(typed)); err != nil {
			t.Fatalf("member %s refused: %v", typed, err)
		}
	}

	// A stranger's number gets no QR at all.
	started, _ := g.pairer.counts()
	flow := g.authorize("10.9.5.2")
	if got := g.unlock(flow, "10.9.5.2", `{"value":"15559999999"}`).Code; got != http.StatusForbidden {
		t.Fatalf("non-member number = %d, want 403", got)
	}
	if now, _ := g.pairer.counts(); now != started {
		t.Fatal("a non-member number must not start pairing")
	}

	// Typing a member's number but scanning with another phone is refused.
	flow = g.authorize("10.9.5.3")
	g.unlock(flow, "10.9.5.3", `{"value":"15551111111"}`)
	if err := g.h.ApprovePairing(flow, "15559999999"); err == nil {
		t.Fatal("scanning with a different number than entered must be refused")
	}
	if err := g.h.ApprovePairing(flow, "15550000000"); err == nil {
		t.Fatal("even another member's number must match the one entered")
	}
}

func TestTooManyWrongInviteCodesEndTheFlow(t *testing.T) {
	st := newHardenedStore(t)
	g := newGate(t, newTestMembers(t, st, nil), st)
	flow := g.authorize("10.9.1.1")
	for i := 0; i < maxInviteAttempts; i++ {
		// a fresh address each try, so only the per-flow cap can stop it
		g.unlock(flow, "10.9.2."+string(rune('1'+i)), `{"value":"nope-nope-nope"}`)
	}
	if g.h.activeFlows() != 0 {
		t.Fatal("flow must end after too many wrong codes")
	}
	if got := g.unlock(flow, "10.9.3.1", `{"member":true}`).Code; got != http.StatusNotFound {
		t.Fatalf("ended flow = %d, want 404", got)
	}
	if started, _ := g.pairer.counts(); started != 0 {
		t.Fatal("no pairing may start")
	}
}

func TestOpenSignupStartsPairingAtAuthorize(t *testing.T) {
	st := newHardenedStore(t)
	g := newGate(t, nil, st)
	flow := g.authorize("10.9.4.1")
	if started, _ := g.pairer.counts(); started != 1 {
		t.Fatal("without members pairing starts at /authorize")
	}
	if err := g.h.ApprovePairing(flow, "15559999999"); err != nil {
		t.Fatalf("open signup refused a number: %v", err)
	}
}

func TestBearerGuardRefusesNonMembers(t *testing.T) {
	st := newHardenedStore(t)
	members := newTestMembers(t, st, map[string]bool{"15550001111": true})
	mux := http.NewServeMux()
	NewHandlers(st, nil, testIssuer, Config{Members: members}).
		Register(mux, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	call := func(sub string) int {
		toks, err := st.Issue(context.Background(), "c", sub, testResource, nil)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+toks.AccessToken)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := call("15550001111"); got != http.StatusTeapot {
		t.Fatalf("member = %d", got)
	}
	if got := call("15559999999"); got != http.StatusUnauthorized {
		t.Fatalf("non-member = %d, want 401", got)
	}
}
