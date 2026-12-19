package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/AriOliv/whatsapp-mcp/internal/wa"
)

// Pairer runs the WhatsApp pairing behind the login page.
type Pairer interface {
	StartFlow(flowID string) (*wa.PairFlow, error)
	Flow(flowID string) (*wa.PairFlow, bool)
	EndFlow(flowID string)
}

// Config bounds what unauthenticated callers can make the server do. Zero
// values take the defaults below.
type Config struct {
	// AllowedRedirectHosts are the https hosts DCR clients may redirect to.
	AllowedRedirectHosts []string
	MaxFlows             int
	MaxFlowsPerIP        int
	FlowTTL              time.Duration
	// TrustProxyHops is how many reverse proxies in front of the server append
	// to X-Forwarded-For. 0 ignores the header.
	TrustProxyHops int
	// Members, when set, makes the server invite-only: no pairing starts (no
	// QR) until the visitor enters a member's number or an unused invite code,
	// a pairing is kept only for that number or with that invite (which it
	// uses up), and /mcp refuses non-members on every call.
	// Nil lets anyone pair (OPEN_SIGNUP).
	Members *Members
}

const (
	defaultMaxFlows      = 20
	defaultMaxFlowsPerIP = 3
	defaultFlowTTL       = 5 * time.Minute
	maxRegisterBody      = 64 << 10
	maxClientNameLen     = 100
	// maxInviteAttempts wrong codes end a flow, so guessing needs a new
	// /authorize (rate limited) every few tries.
	maxInviteAttempts = 5
)

// Handlers serves the OAuth 2.1 authorization-server endpoints, the WhatsApp
// pairing login page, and the bearer guard for /mcp.
type Handlers struct {
	store     *Store
	mgr       Pairer
	publicURL string
	tmpl      *template.Template
	cfg       Config

	registerLimit *ipLimiter // /register
	startLimit    *ipLimiter // /authorize and /login/pairing: each one reaches WhatsApp
	pageLimit     *ipLimiter // /login, /login/qr, /login/status: the page polls these

	flowMu sync.Mutex
	flows  map[string]*flowSlot
}

// flowSlot is one live pairing flow, held against the global and per-IP caps
// until it pairs, fails or its TTL ends.
type flowSlot struct {
	ip       string
	timer    *time.Timer
	started    bool   // pairing (WhatsApp socket + QR) has begun
	attempts   int    // wrong invite codes entered
	inviteHash string // the valid invite this flow may use up, if any
	number     string // the member number entered; the scan must link this one
}

func NewHandlers(store *Store, mgr Pairer, publicURL string, cfg Config) *Handlers {
	if len(cfg.AllowedRedirectHosts) == 0 {
		cfg.AllowedRedirectHosts = DefaultRedirectHosts
	}
	if cfg.MaxFlows <= 0 {
		cfg.MaxFlows = defaultMaxFlows
	}
	if cfg.MaxFlowsPerIP <= 0 {
		cfg.MaxFlowsPerIP = defaultMaxFlowsPerIP
	}
	if cfg.FlowTTL <= 0 {
		cfg.FlowTTL = defaultFlowTTL
	}
	return &Handlers{
		store:         store,
		mgr:           mgr,
		publicURL:     strings.TrimRight(publicURL, "/"),
		tmpl:          template.Must(template.New("login").Parse(loginHTML)),
		cfg:           cfg,
		registerLimit: newIPLimiter(10, 5),
		startLimit:    newIPLimiter(10, 5),
		pageLimit:     newIPLimiter(120, 40),
		flows:         map[string]*flowSlot{},
	}
}

// pageLimited wraps a login-page endpoint with the polling rate limit.
func (h *Handlers) pageLimited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.pageLimit.allow(clientIP(r, h.cfg.TrustProxyHops)) {
			tooMany(w)
			return
		}
		next(w, r)
	}
}

// reserveFlow registers a pending authorization and takes a pairing slot, or
// says why it cannot.
func (h *Handlers) reserveFlow(ip string, p *Pending) (string, error) {
	h.flowMu.Lock()
	defer h.flowMu.Unlock()
	perIP := 0
	for _, f := range h.flows {
		if f.ip == ip {
			perIP++
		}
	}
	if len(h.flows) >= h.cfg.MaxFlows {
		return "", errors.New("too many logins in progress, try again in a few minutes")
	}
	if perIP >= h.cfg.MaxFlowsPerIP {
		return "", errors.New("too many logins in progress from this address, finish or wait for one to expire")
	}
	flowID := h.store.NewPending(p)
	slot := &flowSlot{ip: ip}
	slot.timer = time.AfterFunc(h.cfg.FlowTTL, func() { h.endFlow(flowID) })
	h.flows[flowID] = slot
	return flowID, nil
}

// endFlow frees a flow's slot, forgets its pending authorization and tears
// down its pairing client. Safe to call more than once.
func (h *Handlers) endFlow(flowID string) {
	h.flowMu.Lock()
	slot := h.flows[flowID]
	delete(h.flows, flowID)
	h.flowMu.Unlock()
	if slot == nil {
		return
	}
	slot.timer.Stop()
	h.store.DeletePending(flowID)
	if h.mgr != nil {
		h.mgr.EndFlow(flowID)
	}
}

func (h *Handlers) activeFlows() int {
	h.flowMu.Lock()
	defer h.flowMu.Unlock()
	return len(h.flows)
}

// Register wires all routes onto mux; mcpHandler is the streamable-HTTP MCP
// handler, wrapped here with the bearer guard.
func (h *Handlers) Register(mux *http.ServeMux, mcpHandler http.Handler) {
	mux.HandleFunc("/.well-known/oauth-protected-resource", h.protectedResource)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", h.protectedResource)
	mux.HandleFunc("/.well-known/oauth-authorization-server", h.authServerMeta)
	mux.HandleFunc("/authorize", h.authorize)
	mux.HandleFunc("/token", h.token)
	mux.HandleFunc("/register", h.register)
	mux.HandleFunc("/login", h.pageLimited(h.login))
	mux.HandleFunc("/login/qr", h.pageLimited(h.loginQR))
	mux.HandleFunc("/login/pairing", h.loginPairing)
	mux.HandleFunc("/login/status", h.pageLimited(h.loginStatus))
	mux.HandleFunc("POST /login/unlock", h.loginUnlock)
	mux.Handle("/mcp", h.BearerGuard(mcpHandler))
}

func (h *Handlers) protectedResource(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 h.publicURL + "/mcp",
		"authorization_servers":    []string{h.publicURL},
		"resource_name":            "WhatsApp MCP",
		"bearer_methods_supported": []string{"header"},
	})
}

func (h *Handlers) authServerMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                h.publicURL,
		"authorization_endpoint":                h.publicURL + "/authorize",
		"token_endpoint":                        h.publicURL + "/token",
		"registration_endpoint":                 h.publicURL + "/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"mcp:tools"},
	})
}

func (h *Handlers) authorize(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r, h.cfg.TrustProxyHops)
	if !h.startLimit.allow(ip) {
		tooMany(w)
		return
	}
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	if q.Get("response_type") != "code" {
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "PKCE S256 required", http.StatusBadRequest)
		return
	}
	c, ok := h.store.Client(clientID)
	if !ok {
		http.Error(w, "unknown client_id", http.StatusBadRequest)
		return
	}
	if !allowedRedirect(c, redirectURI) {
		http.Error(w, "redirect_uri not registered", http.StatusBadRequest)
		return
	}
	if res := q.Get("resource"); res != "" && !sameResource(res, h.store.resource) {
		http.Error(w, "invalid_target: this server only issues tokens for "+h.store.resource, http.StatusBadRequest)
		return
	}
	p := &Pending{
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		State:         q.Get("state"),
		Scopes:        strings.Fields(q.Get("scope")),
		CodeChallenge: q.Get("code_challenge"),
		Resource:      h.store.resource,
	}
	flowID, err := h.reserveFlow(ip, p)
	if err != nil {
		w.Header().Set("Retry-After", "60")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}
	// Invite-only servers wait for a code or a member (see loginUnlock).
	if h.cfg.Members == nil {
		if err := h.startPairing(flowID); err != nil {
			http.Error(w, "could not start pairing", http.StatusInternalServerError)
			return
		}
	}
	http.Redirect(w, r, "/login?authFlow="+url.QueryEscape(flowID), http.StatusFound)
}

// startPairing starts the WhatsApp side of a reserved flow once. A second call
// (double submit) is a no-op, so a flow never holds two pairing clients.
func (h *Handlers) startPairing(flowID string) error {
	h.flowMu.Lock()
	slot := h.flows[flowID]
	if slot == nil {
		h.flowMu.Unlock()
		return errors.New("pairing flow expired")
	}
	if slot.started {
		h.flowMu.Unlock()
		return nil
	}
	slot.started = true
	h.flowMu.Unlock()
	if _, err := h.mgr.StartFlow(flowID); err != nil {
		h.endFlow(flowID)
		return err
	}
	return nil
}

// flowStarted reports whether flowID is live and its pairing has begun.
func (h *Handlers) flowStarted(flowID string) (live, started bool) {
	h.flowMu.Lock()
	defer h.flowMu.Unlock()
	slot := h.flows[flowID]
	return slot != nil, slot != nil && slot.started
}

// ApprovePairing runs once WhatsApp has linked a number, before the account
// is activated: members are let in, a flow holding an unused invite uses it
// up and makes the number a member, anyone else is refused (and unlinked).
func (h *Handlers) ApprovePairing(flowID, account string) error {
	if h.cfg.Members == nil {
		return nil
	}
	h.flowMu.Lock()
	slot := h.flows[flowID]
	invite, number := "", ""
	if slot != nil {
		invite, number = slot.inviteHash, slot.number
	}
	h.flowMu.Unlock()
	if slot == nil {
		return errors.New("this login expired")
	}
	if number != "" && account != number {
		return errors.New("you scanned with a different WhatsApp number than the one you entered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if h.cfg.Members.IsMember(ctx, account) {
		return nil
	}
	if invite == "" {
		return errors.New("this WhatsApp number has no access here yet. Ask for an invite code")
	}
	if err := h.cfg.Members.Join(ctx, invite, account); err != nil {
		if errors.Is(err, ErrInviteUsed) {
			return err
		}
		return errors.New("could not save your membership, try again")
	}
	return nil
}

// numberLike returns the digits of v when v reads as a phone number (no
// letters), "" otherwise. Invite codes always contain letters.
func numberLike(v string) string {
	if strings.IndexFunc(v, func(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') }) >= 0 {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, v)
}

// loginUnlock takes what the visitor typed: a member's mobile number or an
// unused invite code. Either starts the pairing; a number binds the flow to
// it (checked in ApprovePairing), a code is used up when the scan succeeds.
// Wrong entries count towards maxInviteAttempts, which ends the flow.
func (h *Handlers) loginUnlock(w http.ResponseWriter, r *http.Request) {
	if !h.startLimit.allow(clientIP(r, h.cfg.TrustProxyHops)) {
		tooMany(w)
		return
	}
	flowID := r.URL.Query().Get("authFlow")
	var body struct {
		Value string `json:"value"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
	h.flowMu.Lock()
	slot := h.flows[flowID]
	h.flowMu.Unlock()
	if slot == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "This login expired. Start again from your app."})
		return
	}
	if h.cfg.Members != nil {
		value := strings.TrimSpace(body.Value)
		var number, hash, refusal string
		if number = numberLike(value); number != "" {
			if !h.cfg.Members.IsMember(r.Context(), number) {
				refusal = "This number has no access yet. Enter the invite code you were given."
			}
		} else if h2, ok := h.cfg.Members.UsableInvite(r.Context(), value); ok {
			hash = h2
		} else {
			refusal = "This invite code is invalid or has already been used."
		}
		h.flowMu.Lock()
		if refusal == "" {
			slot.number, slot.inviteHash = number, hash
		} else {
			slot.attempts++
		}
		tooManyTries := slot.attempts >= maxInviteAttempts
		h.flowMu.Unlock()
		if tooManyTries {
			h.endFlow(flowID)
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Too many wrong tries. Start again from your app."})
			return
		}
		if refusal != "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": refusal})
			return
		}
	}
	if err := h.startPairing(flowID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Could not start WhatsApp pairing. Try again."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handlers) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenErr(w, "invalid_request")
		return
	}
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		ac, ok := h.store.TakeCode(r.Form.Get("code"))
		if !ok {
			tokenErr(w, "invalid_grant")
			return
		}
		if !VerifyPKCE(r.Form.Get("code_verifier"), ac.CodeChallenge) {
			tokenErr(w, "invalid_grant")
			return
		}
		if cid := r.Form.Get("client_id"); cid != "" && cid != ac.ClientID {
			tokenErr(w, "invalid_client")
			return
		}
		if ru := r.Form.Get("redirect_uri"); ru != "" && ru != ac.RedirectURI {
			tokenErr(w, "invalid_grant")
			return
		}
		issueAndWrite(r.Context(), w, h.store, ac.ClientID, ac.Sub, ac.Resource, ac.Scopes)
	case "refresh_token":
		toks, err := h.store.RotateRefresh(r.Context(), r.Form.Get("refresh_token"))
		if err != nil {
			if errors.Is(err, ErrInvalidGrant) {
				tokenErr(w, "invalid_grant")
			} else {
				tokenErr(w, "server_error")
			}
			return
		}
		writeTokens(w, toks)
	default:
		tokenErr(w, "unsupported_grant_type")
	}
}

func (h *Handlers) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.registerLimit.allow(clientIP(r, h.cfg.TrustProxyHops)) {
		tooMany(w)
		return
	}
	var body struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBody)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_client_metadata"})
		return
	}
	if err := validateRedirectURIs(body.RedirectURIs, h.cfg.AllowedRedirectHosts); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_redirect_uri", "error_description": err.Error()})
		return
	}
	name := []rune(strings.TrimSpace(body.ClientName))
	if len(name) > maxClientNameLen {
		name = name[:maxClientNameLen]
	}
	c := h.store.RegisterClient(body.RedirectURIs, string(name))
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

func (h *Handlers) login(w http.ResponseWriter, r *http.Request) {
	flowID := r.URL.Query().Get("authFlow")
	if _, ok := h.store.Pending(flowID); !ok {
		http.Error(w, "pairing flow expired — restart the connection", http.StatusBadRequest)
		return
	}
	_, started := h.flowStarted(flowID)
	w.Header().Set("content-type", "text/html; charset=utf-8")
	_ = h.tmpl.Execute(w, map[string]any{"FlowID": flowID, "Locked": !started})
}

func (h *Handlers) loginQR(w http.ResponseWriter, r *http.Request) {
	f, ok := h.mgr.Flow(r.URL.Query().Get("authFlow"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"state": "expired"})
		return
	}
	qr, pair, state, _, _ := f.Snapshot()
	b64 := ""
	if qr != "" {
		if png, err := qrcode.Encode(qr, qrcode.Medium, 256); err == nil {
			b64 = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"base64": b64, "pairingCode": pair, "state": state})
}

func (h *Handlers) loginPairing(w http.ResponseWriter, r *http.Request) {
	if !h.startLimit.allow(clientIP(r, h.cfg.TrustProxyHops)) {
		tooMany(w)
		return
	}
	f, ok := h.mgr.Flow(r.URL.Query().Get("authFlow"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "expired"})
		return
	}
	var body struct {
		Number string `json:"number"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	code, err := f.RequestPhoneCode(r.Context(), body.Number)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pairingCode": code})
}

func (h *Handlers) loginStatus(w http.ResponseWriter, r *http.Request) {
	flowID := r.URL.Query().Get("authFlow")
	if live, started := h.flowStarted(flowID); live && !started {
		writeJSON(w, http.StatusOK, map[string]any{"state": "locked"})
		return
	}
	p, okP := h.store.Pending(flowID)
	f, okF := h.mgr.Flow(flowID)
	if !okP || !okF {
		writeJSON(w, http.StatusOK, map[string]any{"state": "expired"})
		return
	}
	_, _, state, sub, errMsg := f.Snapshot()
	if state == "open" && sub != "" {
		code := h.store.IssueCode(p, sub)
		redir := p.RedirectURI + "?code=" + url.QueryEscape(code)
		if p.State != "" {
			redir += "&state=" + url.QueryEscape(p.State)
		}
		h.endFlow(flowID)
		writeJSON(w, http.StatusOK, map[string]any{"state": "open", "redirect": redir})
		return
	}
	if state == "timeout" || state == "error" {
		h.endFlow(flowID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": state, "error": errMsg})
}

// BearerGuard verifies the JWT and injects the subject (phone) into the context.
func (h *Handlers) BearerGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get("Authorization")
		tok := strings.TrimPrefix(raw, "Bearer ")
		if tok == raw || tok == "" {
			h.challenge(w)
			return
		}
		sub, err := h.store.Verify(tok)
		if err != nil || (h.cfg.Members != nil && !h.cfg.Members.IsMember(r.Context(), sub)) {
			h.challenge(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithSub(r.Context(), sub)))
	})
}

func (h *Handlers) challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate",
		fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, h.publicURL))
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
}

// ---- helpers ----

func allowedRedirect(c *Client, redirectURI string) bool {
	for _, u := range c.RedirectURIs {
		if u == redirectURI {
			return true
		}
	}
	return false
}

func sameResource(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func issueAndWrite(ctx context.Context, w http.ResponseWriter, s *Store, clientID, sub, resource string, scopes []string) {
	toks, err := s.Issue(ctx, clientID, sub, resource, scopes)
	if err != nil {
		tokenErr(w, "server_error")
		return
	}
	writeTokens(w, toks)
}

func writeTokens(w http.ResponseWriter, toks *Tokens) {
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  toks.AccessToken,
		"token_type":    "Bearer",
		"expires_in":    toks.ExpiresIn,
		"refresh_token": toks.RefreshToken,
		"scope":         toks.Scope,
	})
}

func tokenErr(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

const loginHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect WhatsApp</title>
<style>
 body{font-family:system-ui,sans-serif;background:#0b141a;color:#e9edef;display:flex;min-height:100vh;align-items:center;justify-content:center;margin:0}
 .card{background:#111b21;padding:28px;border-radius:14px;max-width:360px;width:100%;text-align:center;box-shadow:0 8px 30px rgba(0,0,0,.4)}
 h1{font-size:18px;margin:0 0 6px}p{color:#8696a0;font-size:13px;margin:6px 0}
 img{width:256px;height:256px;background:#fff;border-radius:8px;margin:12px auto;display:block}
 .status{margin-top:12px;font-size:13px}.ok{color:#00a884}.err{color:#f15c6d}
 details{margin-top:14px;text-align:left}summary{cursor:pointer;color:#00a884;font-size:13px}
 label{display:block;text-align:left;font-size:13px;color:#8696a0;margin-top:12px}
 input,button{font-size:14px;padding:8px;border-radius:6px;border:1px solid #2a3942;background:#202c33;color:#e9edef;margin-top:6px;box-sizing:border-box}
 button{background:#00a884;color:#111b21;border:0;cursor:pointer;width:100%}
 .code{font-size:22px;letter-spacing:3px;font-weight:700;color:#00a884;margin-top:8px}
 [hidden]{display:none!important}
</style></head><body>
<div class="card">
 <h1>Connect WhatsApp</h1>
 <form id="gate" {{if not .Locked}}hidden{{end}} onsubmit="unlock(event)">
  <p>This server is invite-only.</p>
  <label for="invite">Mobile number or invite code</label>
  <input id="invite" autocomplete="off" required placeholder="919876543210 or invite code" style="width:100%">
  <p>Already a member? Enter your WhatsApp number with country code. New here? Enter your invite code.</p>
  <button type="submit">Continue</button>
  <div class="status err" id="gateerr" role="alert"></div>
 </form>
 <div id="pair" {{if .Locked}}hidden{{end}}>
  <p>On your phone open WhatsApp → <b>Linked devices</b> → <b>Link a device</b> and scan this code.</p>
  <img id="qr" alt="WhatsApp pairing QR code">
  <div class="status" id="status" role="status">Generating QR code…</div>
  <details><summary>Link with phone number instead</summary>
   <label for="num">Phone number with country code, digits only</label>
   <input id="num" inputmode="numeric" placeholder="919876543210" style="width:100%">
   <button type="button" onclick="reqCode()">Get code</button>
   <div class="code" id="paircode"></div>
  </details>
 </div>
</div>
<script>
 const flow = {{.FlowID}};
 const q = 'authFlow='+encodeURIComponent(flow);
 let started = false;
 async function unlock(e){
  e.preventDefault();
  const err=document.getElementById('gateerr'); err.textContent='';
  try{const r=await fetch('/login/unlock?'+q,{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({value:document.getElementById('invite').value})});
   const d=await r.json();
   if(r.ok&&d.ok){document.getElementById('gate').hidden=true;document.getElementById('pair').hidden=false;start();return;}
   err.textContent=d.error||'Something went wrong.';
  }catch(x){err.textContent='Network error, try again.';}
 }
 async function refreshQR(){
  try{const r=await fetch('/login/qr?'+q);const d=await r.json();
   if(d.base64){document.getElementById('qr').src=d.base64;}
   if(d.pairingCode){document.getElementById('paircode').textContent=d.pairingCode;}
  }catch(e){}
 }
 async function reqCode(){
  const num=document.getElementById('num').value;
  const r=await fetch('/login/pairing?'+q,{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({number:num})});
  const d=await r.json();
  document.getElementById('paircode').textContent=d.pairingCode||d.error||'';
 }
 async function poll(){
  try{const r=await fetch('/login/status?'+q);const d=await r.json();
   const s=document.getElementById('status');
   if(d.state==='open'&&d.redirect){s.className='status ok';s.textContent='Connected! Returning to your app…';location.href=d.redirect;return;}
   if(d.state==='error'){s.className='status err';s.textContent=(d.error||'Pairing failed')+'. Start again from your app.';return;}
   if(d.state==='timeout'||d.state==='expired'){s.className='status err';s.textContent='This login expired. Start again from your app.';return;}
   s.textContent='Waiting for you to scan…';
  }catch(e){}
  setTimeout(poll,2500);
 }
 function start(){if(started)return;started=true;refreshQR();setInterval(refreshQR,2500);poll();}
 if(document.getElementById('gate').hidden){start();}
</script></body></html>`
