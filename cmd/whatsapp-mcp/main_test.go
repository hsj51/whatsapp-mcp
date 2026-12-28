package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AriOliv/whatsapp-mcp/internal/config"
	"github.com/AriOliv/whatsapp-mcp/internal/mcpserver"
	"github.com/AriOliv/whatsapp-mcp/internal/oauth"
	"github.com/AriOliv/whatsapp-mcp/internal/store"
	"github.com/AriOliv/whatsapp-mcp/internal/wa"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSettingsFor(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		want modeSettings
	}{
		{"stdio is a single local user", config.Config{Mode: config.ModeStdio}, modeSettings{}},
		{"oauth over http", config.Config{Mode: config.ModeHTTP, AuthMode: config.AuthOAuth},
			modeSettings{historyOff: true, safeMedia: true, sendLimit: true}},
		{"gateway over http", config.Config{Mode: config.ModeHTTP, AuthMode: config.AuthGateway},
			modeSettings{strictAccounts: true, historyOff: true, safeMedia: true, sendLimit: true}},
	}
	for _, c := range cases {
		if got := settingsFor(c.cfg); got != c.want {
			t.Errorf("%s: settings = %+v, want %+v", c.name, got, c.want)
		}
	}
}

type fakeHealth []wa.AccountHealth

func (f fakeHealth) Health() ([]wa.AccountHealth, uint64, uint64) { return f, 7, 3 }

func TestHealthzListsNoNumbers(t *testing.T) {
	src := fakeHealth{
		{Account: "5511111111111", State: wa.AccountConnected},
		{Account: "5522222222222", State: wa.AccountNeedsRepair},
	}
	rec := httptest.NewRecorder()
	healthHandler(src)(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	body := rec.Body.String()
	for _, n := range []string{"5511111111111", "5522222222222", "account"} {
		if strings.Contains(body, n) {
			t.Fatalf("healthz leaks %q: %s", n, body)
		}
	}
	for _, want := range []string{`"paired":1`, `"needs_repair":1`, `"connects":7`, `"ok":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("healthz lacks %s: %s", want, body)
		}
	}
}

func TestOAuthRouteSurface(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dsn := "file:" + filepath.Join(t.TempDir(), "m.db") + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	st, db, err := store.Open(dsn, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	mgr, err := wa.New(ctx, db, false, st, "")
	if err != nil {
		t.Fatal(err)
	}
	oauthStore := oauth.NewStore(strings.Repeat("k", 32), "https://mcp.example.com", "https://mcp.example.com/mcp", db, mgr.HasDevice)
	if err := oauthStore.Init(ctx); err != nil {
		t.Fatal(err)
	}
	mcpOK := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	cases := []struct {
		name     string
		forms    bool
		apiToken string
		method   string
		path     string
		want     int
	}{
		{"forms off by default", false, "", http.MethodGet, "/f/sometoken", http.StatusNotFound},
		{"forms on when enabled", true, "", http.MethodGet, "/f/sometoken", -http.StatusNotFound},
		{"no gateway api without a token", false, "", http.MethodPost, "/api/send", http.StatusNotFound},
		{"gateway api with a token", false, strings.Repeat("t", 32), http.MethodPost, "/api/send", -http.StatusNotFound},
		{"mcp needs a bearer", false, "", http.MethodPost, "/mcp", http.StatusUnauthorized},
		{"upload needs a valid ticket", false, "", http.MethodPut, "/upload/guess", http.StatusNotFound},
		{"healthz", false, "", http.MethodGet, "/healthz", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := config.Config{PublicURL: "https://mcp.example.com", JWTSecret: strings.Repeat("k", 32),
				FormsEnabled: c.forms, GatewayAPIToken: c.apiToken}
			mux, _ := oauthMux(cfg, oauthStore, mgr, mcpOK, map[string]bool{"5511111111111": true}, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader("{}")))
			body, _ := io.ReadAll(rec.Body)
			if c.want < 0 {
				if rec.Code == -c.want {
					t.Fatalf("%s %s = %d, want it mounted", c.method, c.path, rec.Code)
				}
				return
			}
			if rec.Code != c.want {
				t.Fatalf("%s %s = %d, want %d (%s)", c.method, c.path, rec.Code, c.want, body)
			}
		})
	}
}

func TestOAuthMuxHonorsTrustProxyHops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dsn := "file:" + filepath.Join(t.TempDir(), "p.db") + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	st, db, err := store.Open(dsn, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Init(ctx); err != nil {
		t.Fatal(err)
	}
	mgr, err := wa.New(ctx, db, false, st, "")
	if err != nil {
		t.Fatal(err)
	}
	oauthStore := oauth.NewStore(strings.Repeat("k", 32), "https://mcp.example.com", "https://mcp.example.com/mcp", db, mgr.HasDevice)
	if err := oauthStore.Init(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{PublicURL: "https://mcp.example.com", JWTSecret: strings.Repeat("k", 32), TrustProxyHops: 1}
	mux, _ := oauthMux(cfg, oauthStore, mgr, http.NotFoundHandler(), nil, nil)
	register := func(client string) int {
		req := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(`{"redirect_uris":["http://127.0.0.1:33418/cb"]}`))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("X-Forwarded-For", client)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; register("100.64.0.1") != http.StatusTooManyRequests; i++ {
		if i > 50 {
			t.Fatal("never rate limited")
		}
	}
	if got := register("100.64.0.2"); got != http.StatusCreated {
		t.Fatalf("TRUST_PROXY_HOPS did not reach the OAuth handlers: second client got %d", got)
	}
}

func TestMCPCallSurvivesServerRestart(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
	})
	restarted := httptest.NewServer(newMCPHandler(func(*http.Request) *mcp.Server { return srv }))
	defer restarted.Close()

	req, _ := http.NewRequest(http.MethodPost, restarted.URL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ping","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", "session-from-the-previous-process")
	req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "pong") {
		t.Fatalf("call after restart: status %d body %s", resp.StatusCode, body)
	}
}

// mcpPost sends one JSON-RPC call to h as the given caller and returns the body.
func mcpPost(t *testing.T, h http.Handler, sub, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(oauth.WithSub(r.Context(), sub)))
	}))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestAdminToolsOnlyForAdmins(t *testing.T) {
	_, db, err := store.Open("file:"+filepath.Join(t.TempDir(), "a.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	const admin, member = "918200000000", "15551111111"
	admins := map[string]bool{admin: true}
	members := oauth.NewMembers(db, map[string]bool{admin: true, member: true})
	if err := members.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	plain := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	adminSrv := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	mcpserver.AddAdminTools(adminSrv, members, admins, "https://x/mcp")
	h := newMCPHandler(pickServer(plain, adminSrv, admins))

	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	if got := mcpPost(t, h, admin, list); !strings.Contains(got, "whatsapp_admin_create_invite") {
		t.Fatalf("admin must see the admin tools: %s", got)
	}
	if got := mcpPost(t, h, member, list); strings.Contains(got, "whatsapp_admin") {
		t.Fatalf("a member must not see the admin tools: %s", got)
	}
	create := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whatsapp_admin_create_invite","arguments":{"note":"bob"}}}`
	if got := mcpPost(t, h, admin, create); !strings.Contains(got, "invite_code") {
		t.Fatalf("admin create invite: %s", got)
	}
	// Even reaching the admin server directly, a non-admin is refused.
	direct := newMCPHandler(func(*http.Request) *mcp.Server { return adminSrv })
	if got := mcpPost(t, direct, member, create); !strings.Contains(got, "only an admin") {
		t.Fatalf("non-admin call on the admin server: %s", got)
	}
	lines, _ := members.Report(context.Background())
	if n := strings.Count(strings.Join(lines, "\n"), "invite "); n != 1 {
		t.Fatalf("want exactly the admin's invite, report: %q", lines)
	}
}
