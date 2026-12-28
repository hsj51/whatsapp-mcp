package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AriOliv/whatsapp-mcp/internal/config"
	"github.com/AriOliv/whatsapp-mcp/internal/mcpserver"
	"github.com/AriOliv/whatsapp-mcp/internal/oauth"
	"github.com/AriOliv/whatsapp-mcp/internal/store"
	"github.com/AriOliv/whatsapp-mcp/internal/wa"
)

// The link the tool hands out must work against the routes the server mounts.
func TestUploadLinkFromToolIsServed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, db, err := store.Open("file:"+filepath.Join(t.TempDir(), "u.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", false)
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
	cfg := config.Config{PublicURL: "https://mcp.example.com", JWTSecret: strings.Repeat("k", 32)}
	mux, _ := oauthMux(cfg, oauth.NewStore(cfg.JWTSecret, cfg.PublicURL, cfg.PublicURL+"/mcp", db, mgr.HasDevice), mgr, http.NotFoundHandler(), nil, nil)

	srv := mcpserver.Build(mgr)
	mcpserver.AddUploadTool(srv, mgr, cfg.PublicURL)
	ct, stt := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, stt, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "whatsapp_create_upload", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("create_upload: %v %+v", err, res)
	}
	var out struct{ Media, Command string }
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	link := out.Command[strings.LastIndex(out.Command, " ")+1:]
	put := func() int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, link, bytes.NewReader(make([]byte, 3<<20))))
		return rec.Code
	}
	if code := put(); code != http.StatusOK || !strings.HasPrefix(out.Media, "upload:") {
		t.Fatalf("upload = %d, media %q", code, out.Media)
	}
	if code := put(); code != http.StatusNotFound {
		t.Fatalf("reused link = %d", code)
	}
}
