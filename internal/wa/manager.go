// Package wa wraps whatsmeow: it owns the multi-account client registry, the
// pairing flow, the event handler that feeds our message store, and the typed
// send/read helpers the MCP tools call.
package wa

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	waCompanionReg "go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	appstore "github.com/AriOliv/whatsapp-mcp/internal/store"
)

// Manager owns the whatsmeow container and one client per linked account.
type Manager struct {
	container *sqlstore.Container
	store     *appstore.Store
	log       waLog.Logger

	mu      sync.RWMutex
	clients map[string]*whatsmeow.Client // key: account JID (user part @ server)
	def     string                       // default account key (stdio)
	flows   map[string]*PairFlow         // key: OAuth flow id (HTTP pairing)
	strict  bool                         // "" never resolves to def (see WithStrictAccounts)
	purged  map[string]bool              // accounts being deleted; late events for them are dropped

	historyDefaultOff bool
	fetchURL          func(ctx context.Context, url string) ([]byte, error)
	purgeHook         func(ctx context.Context, account string) error
	pairApprover      func(flowID, account string) error
	historyImportDays int
	historyKeepDays   int

	// Connection churn counters, exposed by /healthz. The socket drops and
	// re-authenticates on its own many times a day; without a count there is no
	// way to tell an improvement from a quiet afternoon.
	connects           atomic.Uint64
	disconnects        atomic.Uint64
	perAccountConnects map[string]int       // guarded by mu
	loggedOut          map[string]time.Time // account -> when WhatsApp unlinked it; guarded by mu

	// Received messages are stored by a single writer goroutine instead of by
	// the whatsmeow event handler; see ingest.go for why.
	ingest        chan ingestItem
	ingestDropped atomic.Uint64
	ingestFailed  atomic.Uint64
	ingestDropLog atomic.Int64
	ingestFailLog atomic.Int64

	// HistorySync blobs are processed by a separate background worker with a
	// bounded queue (see history.go); WA_HISTORY_SYNC=off disables it at boot.
	historySyncOff bool
	history        chan historyJob
	historyDropped atomic.Uint64
	historyFailed  atomic.Uint64
	historyDropLog atomic.Int64
	historyFailLog atomic.Int64

	// Display-name caches. Both refresh under a single flight; see names_cache.go
	// for why a burst of concurrent refreshes is dangerous.
	// Inbound webhook (optional; see webhook.go).
	webhook    *WebhookConfig
	outboxKick chan struct{}

	publicURL string        // base of web-form links; "" = forms disabled (see forms.go)
	pictures  *pictureCache // profile-picture URLs for list rows (see pictures.go)

	uploads *uploads // files waiting to be sent (see uploads.go)
	live    *live    // presence and calls (see social.go)

	groupNameCache      *namesCache // account -> joined-group subjects
	newsletterNameCache *namesCache // account -> subscribed-newsletter names
}

// New opens the whatsmeow sqlstore, sharing the app's *sql.DB, and sets the
// linked-device name shown in WhatsApp before any client is created.
func New(ctx context.Context, db *sql.DB, isPG bool, st *appstore.Store, deviceName string, opts ...Option) (*Manager, error) {
	logger := waLog.Stdout("wa", "INFO", true)
	var o Manager
	for _, opt := range opts {
		opt(&o)
	}

	// The device name shown under "Linked devices" comes from DeviceProps.Os,
	// which is sent during pairing. Must be set before creating clients.
	if deviceName != "" {
		store.DeviceProps.Os = proto.String(deviceName)
		// PlatformType must be a recognized value or WhatsApp shows "Other Device"
		// instead of our Os string. CHROME mirrors what Baileys/Evolution do.
		store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	}
	historyOff := historySyncOff(os.Getenv("WA_HISTORY_SYNC"), o.historyDefaultOff)
	if !historyOff && store.DeviceProps.HistorySyncConfig != nil {
		store.DeviceProps.HistorySyncConfig.OnDemandReady = proto.Bool(true)
		store.DeviceProps.HistorySyncConfig.CompleteOnDemandReady = proto.Bool(true)
		if d := o.historyImportDays; d > 0 {
			store.DeviceProps.HistorySyncConfig.FullSyncDaysLimit = proto.Uint32(uint32(d))
			store.DeviceProps.HistorySyncConfig.RecentSyncDaysLimit = proto.Uint32(uint32(d))
		}
	}

	dialect := "sqlite3" // dbutil dialect for a modernc "sqlite" *sql.DB
	if isPG {
		dialect = "postgres"
	}
	container := sqlstore.NewWithDB(db, dialect, logger)
	if err := container.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("whatsmeow store upgrade: %w", err)
	}
	if container.LIDMap != nil {
		_ = container.LIDMap.FillCache(ctx)
	}
	m := &Manager{
		container:           container,
		store:               st,
		log:                 logger,
		clients:             map[string]*whatsmeow.Client{},
		perAccountConnects:  map[string]int{},
		loggedOut:           map[string]time.Time{},
		flows:               map[string]*PairFlow{},
		historySyncOff:      historyOff,
		strict:              o.strict,
		fetchURL:            o.fetchURL,
		purgeHook:           o.purgeHook,
		pairApprover:        o.pairApprover,
		historyImportDays:   o.historyImportDays,
		historyKeepDays:     o.historyKeepDays,
		purged:              map[string]bool{},
		outboxKick:          make(chan struct{}, 1),
		pictures:            newPictureCache(),
		uploads:             newUploads(),
		live:                newLive(),
		groupNameCache:      newNamesCache(groupNameTTL, logSlowRefresh(logger, "joined groups")),
		newsletterNameCache: newNamesCache(groupNameTTL, logSlowRefresh(logger, "newsletters")),
	}
	m.startIngest(ctx)
	if m.historyKeepDays > 0 && st != nil {
		go m.runRetention(ctx)
	}
	if !m.historySyncOff {
		m.startHistorySync(ctx)
	}
	return m, nil
}

// logSlowRefresh reports a name refresh that failed or dragged. These run in the
// background, so without a line here a slow one is invisible — and a slow one is
// exactly what makes a listing show raw identifiers instead of names.
func logSlowRefresh(log waLog.Logger, what string) func(string, time.Duration, error) {
	return func(account string, took time.Duration, err error) {
		if err != nil {
			log.Warnf("refreshing %s for %s failed after %s: %v", what, account, took, err)
			return
		}
		log.Warnf("refreshing %s for %s took %s", what, account, took)
	}
}

func accountKey(jid *types.JID) string {
	if jid == nil {
		return ""
	}
	return jid.User
}

func deviceNum(dev *store.Device) uint16 {
	if dev == nil || dev.ID == nil {
		return 0
	}
	return dev.ID.Device
}

func clientDeviceNum(cli *whatsmeow.Client) uint16 {
	if cli == nil {
		return 0
	}
	return deviceNum(cli.Store)
}

// dedupeDevices collapses multiple whatsmeow_device rows for the same phone
// number down to the newest companion device (highest JID Device ID), returning
// the active slice and any superseded rows. Postgres returns GetAllDevices in
// arbitrary heap order, so without this a stale row returned after the active
// one would overwrite m.clients[key] and connect alongside it.
func dedupeDevices(devices []*store.Device) (keep []*store.Device, stale []*store.Device) {
	bestIdx := map[string]int{}
	for _, dev := range devices {
		key := accountKey(dev.ID)
		if key == "" {
			keep = append(keep, dev)
			continue
		}
		idx, seen := bestIdx[key]
		if !seen {
			bestIdx[key] = len(keep)
			keep = append(keep, dev)
			continue
		}
		if deviceNum(dev) >= deviceNum(keep[idx]) {
			stale = append(stale, keep[idx])
			keep[idx] = dev
		} else {
			stale = append(stale, dev)
		}
	}
	return keep, stale
}

// newClient builds a whatsmeow client with the connection settings this server
// relies on. Every client must come from here: a device built elsewhere would
// silently lose these, and the symptom (a message that never arrives) is
// invisible.
func (m *Manager) newClient(dev *store.Device) *whatsmeow.Client {
	cli := whatsmeow.NewClient(dev, m.log)
	// When a message cannot be decrypted, whatsmeow asks the sender to resend.
	// If the sender is offline that never arrives and the message is lost for
	// good. With this, the client also asks our own phone for the plaintext
	// after RequestFromPhoneDelay (5s) — the only recovery path that does not
	// depend on the other device being online. Off by default upstream.
	cli.AutomaticMessageRerequestFromPhone = true
	return cli
}

// keysOf lists map keys for a log line.
func keysOf(m map[string]time.Time) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// LoadAndConnect connects every already-paired device. Returns the number of
// accounts connected.
func (m *Manager) LoadAndConnect(ctx context.Context) (int, error) {
	devices, err := m.container.GetAllDevices(ctx)
	if err != nil {
		return 0, fmt.Errorf("get devices: %w", err)
	}
	// Restore the needs_repair markers before connecting: an account unlinked
	// before the last restart has no device row left, so this is the only thing
	// that still knows it is waiting for a human.
	if marks, err := m.store.LoggedOutAccounts(ctx); err != nil {
		m.log.Errorf("loading logged-out accounts failed: %v", err)
	} else {
		m.mu.Lock()
		for acct, at := range marks {
			m.loggedOut[acct] = at
		}
		m.mu.Unlock()
		if len(marks) > 0 {
			m.log.Warnf("%d account(s) still need re-pairing: %v", len(marks), keysOf(marks))
		}
	}
	// Catch accounts unlinked before this table existed: whatsmeow already
	// deleted their device, so a surviving OAuth token is the only evidence they
	// were ever paired. Without this the first deploy reports needs_repair: 0
	// while an account is in fact dead — which reads as "all clear".
	live := make([]string, 0, len(devices))
	for _, dev := range devices {
		if k := accountKey(dev.ID); k != "" {
			live = append(live, k)
		}
	}
	if marked, err := m.store.BackfillLoggedOut(ctx, live, time.Now()); err != nil {
		m.log.Errorf("backfilling logged-out accounts failed: %v", err)
	} else if len(marked) > 0 {
		m.mu.Lock()
		for _, acct := range marked {
			m.loggedOut[acct] = time.Now()
		}
		m.mu.Unlock()
		m.log.Warnf("%d account(s) have a token but no device — marking as needing re-pair: %v", len(marked), marked)
	}
	n := 0
	activeDevices, staleDevices := dedupeDevices(devices)
	for _, s := range staleDevices {
		m.log.Warnf("skipping superseded device %v for account %s", s.ID, accountKey(s.ID))
	}
	for _, dev := range activeDevices {
		cli := m.newClient(dev)
		m.register(cli)
		if err := cli.Connect(); err != nil {
			m.log.Errorf("connect %s: %v", accountKey(dev.ID), err)
			continue
		}
		n++
	}
	return n, nil
}

func (m *Manager) register(cli *whatsmeow.Client) {
	cli.AddEventHandler(m.handler(cli))
	key := accountKey(cli.Store.ID)
	m.mu.Lock()
	if key != "" {
		if prev := m.clients[key]; prev != nil && prev != cli {
			if (prev.IsConnected() && !cli.IsConnected()) || clientDeviceNum(prev) > clientDeviceNum(cli) {
				m.mu.Unlock()
				return
			}
		}
		m.clients[key] = cli
		if m.def == "" {
			m.def = key
		}
	}
	m.mu.Unlock()
}

// activatePairedClient registers a newly paired client, clears any prior
// logged-out marker for that phone number (in memory and Postgres), and
// disconnects any superseded client that was still registered under the same
// account key.
func (m *Manager) activatePairedClient(cli *whatsmeow.Client) string {
	cli.AddEventHandler(m.handler(cli))
	key := accountKey(cli.Store.ID)
	var old *whatsmeow.Client
	m.mu.Lock()
	if key != "" {
		old = m.clients[key]
		m.clients[key] = cli
		if m.def == "" {
			m.def = key
		}
		delete(m.loggedOut, key)
		delete(m.purged, key)
	}
	m.mu.Unlock()
	if key != "" && m.store != nil {
		if err := m.store.ClearLoggedOut(context.Background(), key); err != nil {
			m.log.Errorf("clearing logout marker for %s after pairing failed: %v", key, err)
		}
	}
	if old != nil && old != cli {
		old.Disconnect()
	}
	return key
}

// PairInteractive creates a fresh device and prints a QR to the terminal for a
// local (stdio) pairing. Blocks until paired, timeout, or ctx cancel.
func (m *Manager) PairInteractive(ctx context.Context) error {
	dev := m.container.NewDevice()
	cli := m.newClient(dev)
	qrChan, err := cli.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("qr channel: %w", err)
	}
	if err := cli.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	for evt := range qrChan {
		switch evt.Event {
		case "code":
			fmt.Fprintln(os.Stderr, "\nScan this QR in WhatsApp → Linked devices:")
			qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stderr)
		case "success":
			key := m.activatePairedClient(cli)
			fmt.Fprintf(os.Stderr, "\nPaired as %s\n", key)
			return nil
		case "timeout":
			return fmt.Errorf("pairing timed out")
		case "error":
			return fmt.Errorf("pairing error: %w", evt.Error)
		}
	}
	return fmt.Errorf("pairing channel closed")
}

// PairWithCode pairs via an 8-digit phone code (WhatsApp → Linked devices →
// "Link with phone number instead"). onCode is called once with the code so the
// caller can surface it. Blocks until paired, timeout, or ctx cancel. `number`
// is an international number (any punctuation is stripped).
func (m *Manager) PairWithCode(ctx context.Context, number string, onCode func(string)) error {
	_, err := m.PairPhone(ctx, number, onCode, nil)
	return err
}

// PairPhone is PairWithCode with an approval step. Once WhatsApp confirms the
// link, approve (if set) gets the paired account before it is activated; if it
// returns an error the new device is unlinked and deleted instead. Returns the
// paired account.
func (m *Manager) PairPhone(ctx context.Context, number string, onCode func(string), approve func(account string) error) (string, error) {
	digits := onlyDigits(number)
	if digits == "" {
		return "", fmt.Errorf("invalid phone number %q", number)
	}
	dev := m.container.NewDevice()
	cli := m.newClient(dev)
	qrChan, err := cli.GetQRChannel(ctx)
	if err != nil {
		return "", fmt.Errorf("qr channel: %w", err)
	}
	if err := cli.Connect(); err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	requested := false
	for evt := range qrChan {
		switch evt.Event {
		case "code":
			if !requested {
				requested = true
				code, err := cli.PairPhone(ctx, digits, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
				if err != nil {
					cli.Disconnect()
					return "", fmt.Errorf("pair phone: %w", err)
				}
				if onCode != nil {
					onCode(code)
				}
			}
		case "success":
			key := accountKey(cli.Store.ID)
			if approve != nil {
				if err := approve(key); err != nil {
					m.discardDevice(cli)
					return "", err
				}
			}
			m.activatePairedClient(cli)
			fmt.Fprintf(os.Stderr, "\nPaired as %s\n", maskPhone(key))
			return key, nil
		case "timeout":
			return "", fmt.Errorf("pairing timed out (code expired) — try again")
		case "error":
			return "", fmt.Errorf("pairing error: %w", evt.Error)
		}
	}
	return "", fmt.Errorf("pairing channel closed")
}

// reconnectGrace is how long clientFor waits for a client that is mid-reconnect
// before giving up. WhatsApp drops the websocket routinely (measured: ~75 times
// a day across 6 accounts, every one of them followed by a successful
// re-auth), and whatsmeow reconnects on its own with a backoff of
// AutoReconnectErrors*2s. Without this wait, any tool call that landed in that
// window failed with "websocket not connected" — which is what users reported
// as the server "dropping". The window is seconds, so a short wait converts a
// hard error into a small latency bump.
const reconnectGrace = 20 * time.Second

// lookupClient returns the registered client without waiting for a reconnect.
// For callers that only read fields off the local device store (own JID, push
// name): those are available whether or not the socket is up, so blocking them
// on a reconnect would stall a listing for no gain.
func (m *Manager) lookupClient(account string) *whatsmeow.Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clients[m.resolveLocked(account)]
}

// resolveLocked maps "" to the default account unless the manager is strict.
// Callers hold m.mu.
func (m *Manager) resolveLocked(account string) string {
	if account == "" && !m.strict {
		return m.def
	}
	return account
}

// clientFor returns the client for an account, waiting out a reconnect in
// progress. It blocks only while the socket is actually down; a healthy client
// returns immediately.
//
// It does NOT retry the operation itself: sends are not idempotent, so the
// caller gets one connected client and one attempt. Waiting before the send is
// safe, re-sending after an ambiguous failure is not — it duplicates messages.
func (m *Manager) clientFor(ctx context.Context, account string) (*whatsmeow.Client, error) {
	m.mu.RLock()
	account = m.resolveLocked(account)
	cli := m.clients[account]
	loggedOutAt, wasLoggedOut := m.loggedOut[account]
	m.mu.RUnlock()
	if cli == nil {
		if m.strict && account == "" {
			return nil, fmt.Errorf("no WhatsApp account is connected for this caller")
		}
		// Distinguish "never paired" from "was paired until WhatsApp unlinked
		// it": the second needs a re-pair, and saying "pair one first" for an
		// account the user believes is connected hides that.
		if wasLoggedOut {
			return nil, fmt.Errorf("WhatsApp account %q was logged out (device removed) at %s — re-pair it to continue",
				account, loggedOutAt.UTC().Format(time.RFC3339))
		}
		return nil, fmt.Errorf("no connected WhatsApp account %q — pair one first", account)
	}
	if cli.IsConnected() && cli.IsLoggedIn() {
		return cli, nil
	}

	// Mid-reconnect. WaitForConnection is event-driven (no polling) and returns
	// early if the disconnect was deliberate, e.g. a logout or shutdown.
	deadline := reconnectGrace
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < deadline {
			deadline = left
		}
	}
	if deadline <= 0 || !cli.WaitForConnection(deadline) {
		m.log.Warnf("account %s still disconnected after %s", account, deadline)
		return nil, fmt.Errorf("WhatsApp account %q is reconnecting — try again in a few seconds", account)
	}
	return cli, nil
}

// Account states reported by /healthz. The distinction that matters is the last
// one: connected and reconnecting both resolve on their own, needs_repair never
// does — it waits for a human to scan a QR.
const (
	AccountConnected    = "connected"
	AccountReconnecting = "reconnecting"
	AccountNeedsRepair  = "needs_repair"
)

// AccountHealth is a per-account connection snapshot for /healthz.
type AccountHealth struct {
	Account    string `json:"account"`
	State      string `json:"state"`
	Connected  bool   `json:"connected"`
	LoggedIn   bool   `json:"logged_in"`
	Reconnects int    `json:"reconnects"`
	// LoggedOutAt is set only for needs_repair, so a dashboard can show how long
	// the account has been down.
	LoggedOutAt string `json:"logged_out_at,omitempty"`
}

// Health reports socket state per account plus churn counters since boot. This
// is the measurement the stability work was missing: reconnects are expected,
// but an account stuck disconnected is not, and only this tells them apart.
func (m *Manager) Health() (accounts []AccountHealth, connects, disconnects uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	accounts = make([]AccountHealth, 0, len(m.clients)+len(m.loggedOut)) // never nil: renders as [] not null
	for key, cli := range m.clients {
		connected, loggedIn := cli.IsConnected(), cli.IsLoggedIn()
		state := AccountReconnecting
		if connected && loggedIn {
			state = AccountConnected
		}
		accounts = append(accounts, AccountHealth{
			Account:    key,
			State:      state,
			Connected:  connected,
			LoggedIn:   loggedIn,
			Reconnects: m.perAccountConnects[key],
		})
	}
	// Logged-out accounts have no client left, so without this they would simply
	// vanish from the listing and look like they were never paired.
	for key, at := range m.loggedOut {
		if m.clients[key] != nil {
			continue
		}
		accounts = append(accounts, AccountHealth{
			Account:     key,
			State:       AccountNeedsRepair,
			Reconnects:  m.perAccountConnects[key],
			LoggedOutAt: at.UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].Account < accounts[j].Account })
	return accounts, m.connects.Load(), m.disconnects.Load()
}

// HasDevice reports whether the given subject (phone) has a live client. Used by
// the OAuth store so refresh tokens stay valid only while the device is paired,
// and (crucially) so refresh survives pod restarts once LoadAndConnect has
// reconnected the device.
func (m *Manager) HasDevice(sub string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clients[sub] != nil
}

// undecryptableBody marks a message we received but could not decrypt. It is
// replaced by the real text if the sender honours the retry receipt.
const undecryptableBody = "[mensagem não decifrada — aguardando reenvio do remetente]"

// viewOnceBody records that a ViewOnce message existed without persisting its
// caption or media keys in the database.
const viewOnceBody = "[visualização única]"

// handler persists incoming messages into our store and reacts to lifecycle.
func (m *Manager) handler(cli *whatsmeow.Client) func(any) {
	return func(evt any) {
		switch v := evt.(type) {
		case *events.Message:
			acct := accountKey(cli.Store.ID)
			var (
				body     string
				mt       string
				mediaRaw []byte
			)
			changes := m.noteActivity(acct, cli, v)
			if v.IsViewOnce || isViewOnceMessage(v.RawMessage) || isViewOnceMessage(v.Message) {
				body = viewOnceBody
				mt = "view_once"
			} else {
				body = messageText(v.Message)
				mt = mediaType(v.Message)
				// Persist only the stripped media metadata/keys (MediaKey,
				// DirectPath, SHA256, mime, filename — never thumbnail or file
				// bytes) so DownloadMedia can fetch from WhatsApp's CDN on demand.
				if mt != "" {
					mediaRaw, _ = slimMediaProto(v.Message)
				}
			}
			if changes || (body == "" && mt == "") {
				// Nothing to show as a message. If it first arrived unreadable,
				// its placeholder row has served its purpose.
				m.enqueueWork(acct, func(ctx context.Context) error {
					return m.store.DropPlaceholder(ctx, acct, v.Info.ID, undecryptableBody)
				})
				return
			}
			var chatName string
			if !v.Info.IsFromMe && !v.Info.IsGroup && v.Info.Chat.Server != types.NewsletterServer && v.Info.Chat.String() != "status@broadcast" {
				chatName = strings.TrimSpace(v.Info.PushName)
			}
			msg := appstore.Message{
				ID:         v.Info.ID,
				ChatJID:    v.Info.Chat.String(),
				SenderJID:  v.Info.Sender.String(),
				FromMe:     v.Info.IsFromMe,
				TS:         v.Info.Timestamp.UnixMilli(),
				Body:       body,
				MediaType:  mt,
				MediaProto: mediaRaw,
				ChatName:   chatName,
			}
			if mt != "view_once" {
				addExtras(&msg, v.Message)
			}
			m.enqueueMessage(acct, msg, m.inboundFor(context.Background(), acct, v, msg))
		case *events.UndecryptableMessage:
			// A message arrived that we could not decrypt — most often a group
			// message whose sender key we are missing after a reconnect.
			// whatsmeow already asked the sender to resend (message.go
			// sendRetryReceipt); if that works the real *events.Message lands
			// later and overwrites this row, because SaveMessage upserts on
			// (account_jid, id).
			//
			// Until then we store a placeholder. Dropping it is worse than an
			// ugly row: the message simply would not exist for find_messages,
			// with nothing to show that something was missed.
			acct := accountKey(cli.Store.ID)
			m.log.Warnf("undecryptable message %s in %s (unavailable=%v, mode=%s) — stored as placeholder, retry receipt sent",
				v.Info.ID, v.Info.Chat, v.IsUnavailable, v.DecryptFailMode)
			m.enqueuePlaceholder(acct, appstore.Message{
				ID:        v.Info.ID,
				ChatJID:   v.Info.Chat.String(),
				SenderJID: v.Info.Sender.String(),
				FromMe:    v.Info.IsFromMe,
				TS:        v.Info.Timestamp.UnixMilli(),
				Body:      undecryptableBody,
			}) // no webhook push: there is no content to deliver yet
		case *events.Receipt:
			m.noteReceipt(accountKey(cli.Store.ID), v)
		case *events.MarkChatAsRead:
			if v.Action.GetRead() {
				acct := accountKey(cli.Store.ID)
				m.enqueueWork(acct, func(ctx context.Context) error {
					return m.markChatRead(ctx, acct, v.JID, nil, v.Timestamp)
				})
			}
		case *events.Presence, *events.ChatPresence, *events.CallOffer, *events.CallOfferNotice, *events.CallTerminate:
			m.noteLive(accountKey(cli.Store.ID), evt)
		case *events.HistorySync:
			m.enqueueHistorySync(accountKey(cli.Store.ID), cli, v.Data)
		case *events.LoggedOut:
			key := accountKey(cli.Store.ID)
			at := time.Now()
			m.mu.Lock()
			if m.purged[key] {
				m.mu.Unlock()
				return
			}
			if current := m.clients[key]; current != nil && current != cli {
				// A stale companion device for this phone number was unlinked
				// while another client is active for the same account. Ignore
				// it so the stale device cannot evict the live session or mark
				// the account as needing re-pair.
				m.mu.Unlock()
				m.log.Warnf("ignoring logout of superseded device %v for account %s (active=%v) — reason: %v",
					cli.Store.ID, key, current.Store.ID, v.Reason)
				return
			}
			delete(m.clients, key)
			m.loggedOut[key] = at
			m.mu.Unlock()
			// Persisted too: whatsmeow deletes its device row here, so without a
			// record of our own the account vanishes on the next restart — and
			// with Recreate, every deploy is a restart.
			if m.store != nil {
				if err := m.store.MarkLoggedOut(context.Background(), key, fmt.Sprint(v.Reason), at); err != nil {
					m.log.Errorf("recording logout of %s failed, it will be forgotten on restart: %v", key, err)
				}
			}
			// Not a reconnect: WhatsApp removed the linked device, so the
			// session is gone and no amount of waiting brings it back. Kept in
			// loggedOut so /healthz can say "needs_repair" instead of dropping
			// the account from the listing entirely — which is how one account
			// sat dead for hours with nobody noticing.
			m.log.Errorf("account %s was logged out (device removed) — needs re-pairing, reason: %v", maskPhone(key), v.Reason)
			go m.dropUnlinkedAccount(key)
		case *events.Connected:
			key := accountKey(cli.Store.ID)
			n := m.connects.Add(1)
			m.mu.Lock()
			if key != "" && m.clients[key] == nil {
				m.clients[key] = cli
				if m.def == "" {
					m.def = key
				}
			}
			m.perAccountConnects[key]++
			per := m.perAccountConnects[key]
			_, wasLoggedOut := m.loggedOut[key]
			delete(m.loggedOut, key) // re-paired: no longer needs human action
			m.mu.Unlock()
			if wasLoggedOut && m.store != nil {
				if err := m.store.ClearLoggedOut(context.Background(), key); err != nil {
					m.log.Errorf("clearing logout marker for %s failed: %v", key, err)
				}
			}
			// Counted so a fix can be proved rather than felt: the socket churns
			// on its own (measured ~75 reconnects/day over 6 accounts) and the
			// only previous signal was a log line per event.
			m.log.Infof("account %s connected (reconnect #%d for this account, %d total since boot)", key, per, n)
		case *events.Disconnected:
			m.disconnects.Add(1)
			m.log.Warnf("account %s disconnected — whatsmeow will reconnect", accountKey(cli.Store.ID))
		}
	}
}

// ---- send / read helpers -------------------------------------------------

// resolveJID turns a phone number or JID string into a user/group types.JID.
func resolveJID(s string) (types.JID, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "@") {
		return types.ParseJID(s)
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if digits == "" {
		return types.JID{}, fmt.Errorf("invalid recipient %q", s)
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// SendText sends a plain text message; returns the sent message ID.
func (m *Manager) SendText(ctx context.Context, account, to, text string) (string, error) {
	return m.SendTextWith(ctx, account, to, text, SendOptions{})
}

// SendTextWith sends a text that can mention people and quote a message.
func (m *Manager) SendTextWith(ctx context.Context, account, to, text string, opts SendOptions) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return "", err
	}
	ci, err := m.contextInfo(ctx, cli, account, jid, opts)
	if err != nil {
		return "", err
	}
	msg := textMessage(text, ci)
	if jid == types.StatusBroadcastJID {
		msg = statusText(text)
	}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", err
	}
	// WhatsApp does not echo our own sends back, so store it here: otherwise it
	// is missing from find_messages and cannot be replied to.
	m.recordOutbound(cli, jid, resp, msg, text, "")
	return resp.ID, nil
}

func resolveMentions(mentions []string) ([]types.JID, error) {
	jids := make([]types.JID, 0, len(mentions))
	for _, m := range mentions {
		jid, err := resolveJID(m)
		if err != nil {
			return nil, err
		}
		jids = append(jids, jid)
	}
	return jids, nil
}

func groupMembersExcept(participants []types.GroupParticipant, self ...types.JID) []types.JID {
	members := make([]types.JID, 0, len(participants))
	for _, p := range participants {
		if slices.ContainsFunc(self, func(s types.JID) bool { return s.User != "" && s.User == p.JID.User }) {
			continue
		}
		members = append(members, p.JID)
	}
	return members
}

// textMessage is a plain Conversation unless it carries mentions or a quote,
// which only an extended text can hold.
func textMessage(text string, ci *waE2E.ContextInfo) *waE2E.Message {
	if ci == nil {
		return &waE2E.Message{Conversation: proto.String(text)}
	}
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(text),
		ContextInfo: ci,
	}}
}

// statusText is a text status: phones draw it as a card, so it carries a
// background and a font like the ones they post themselves.
func statusText(text string) *waE2E.Message {
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:           proto.String(text),
		BackgroundArgb: proto.Uint32(0xFF1F6E5A),
		TextArgb:       proto.Uint32(0xFFFFFFFF),
		Font:           waE2E.ExtendedTextMessage_SYSTEM.Enum(),
	}}
}

// SendResult reports an interactive send: the message ID and whether the
// plain-text fallback was sent instead of the interactive message.
type SendResult struct {
	ID       string `json:"id"`
	Fallback bool   `json:"fallback,omitempty"`
	Err      string `json:"fallback_reason,omitempty"` // why the interactive send was refused, when Fallback is true
}

// SendButtons sends a NativeFlow buttons message. flavor picks the stanza-node
// shape (FlavorMixed by default). If WhatsApp refuses it and fallback is set, the
// same content goes out as plain text instead.
func (m *Manager) SendButtons(ctx context.Context, account, to string, spec ButtonsSpec, flavor string, fallback bool) (SendResult, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return SendResult{}, err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return SendResult{}, err
	}
	msg, err := buildButtonsMessage(spec)
	if err != nil {
		return SendResult{}, err
	}
	if flavor == "" {
		flavor = FlavorMixed
	}
	nodes := buttonsNodes(jid, flavor, time.Now())
	resp, err := cli.SendMessage(ctx, jid, msg, whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
	if err == nil {
		return SendResult{ID: resp.ID}, nil
	}
	if !fallback {
		return SendResult{}, fmt.Errorf("interactive send refused: %w", err)
	}
	resp, ferr := cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(buttonsFallbackText(spec))})
	if ferr != nil {
		return SendResult{}, fmt.Errorf("interactive send refused (%v) and fallback failed: %w", err, ferr)
	}
	return SendResult{ID: resp.ID, Fallback: true, Err: err.Error()}, nil
}

// SendCarousel sends a multi-card horizontal carousel message.
// Uses the same NativeFlow interactive stanza nodes as SendButtons.
func (m *Manager) SendCarousel(ctx context.Context, account, to string, spec CarouselSpec, flavor string, fallback bool) (SendResult, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return SendResult{}, err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return SendResult{}, err
	}
	for i := range spec.Cards {
		card := &spec.Cards[i]
		if imgData := strings.TrimSpace(card.Image); imgData != "" {
			raw, err := m.loadBytes(ctx, imgData)
			if err != nil {
				return SendResult{}, fmt.Errorf("card %d image load: %w", i+1, err)
			}
			up, err := cli.Upload(ctx, raw, whatsmeow.MediaImage)
			if err != nil {
				return SendResult{}, fmt.Errorf("card %d image upload: %w", i+1, err)
			}
			card.ImageMessage = &waE2E.ImageMessage{
				Mimetype:      proto.String("image/jpeg"),
				URL:           &up.URL,
				DirectPath:    &up.DirectPath,
				MediaKey:      up.MediaKey,
				FileEncSHA256: up.FileEncSHA256,
				FileSHA256:    up.FileSHA256,
				FileLength:    &up.FileLength,
			}
		}
	}
	msg, err := buildCarouselMessage(spec)
	if err != nil {
		return SendResult{}, err
	}
	if flavor == "" {
		flavor = FlavorMixed
	}
	nodes := buttonsNodes(jid, flavor, time.Now())
	resp, err := cli.SendMessage(ctx, jid, msg, whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
	if err == nil {
		return SendResult{ID: resp.ID}, nil
	}
	if !fallback {
		return SendResult{}, fmt.Errorf("carousel send refused: %w", err)
	}
	resp, ferr := cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(carouselFallbackText(spec))})
	if ferr != nil {
		return SendResult{}, fmt.Errorf("carousel send refused (%v) and fallback failed: %w", err, ferr)
	}
	return SendResult{ID: resp.ID, Fallback: true, Err: err.Error()}, nil
}

// SendFlow sends a WhatsApp Flow ("galaxy_message") message. EXPERIMENTAL: from
// a personal account the recipient may not be able to open it. Same stanza
// nodes and fallback as SendButtons.
func (m *Manager) SendFlow(ctx context.Context, account, to string, spec FlowSpec, flavor string, fallback bool) (SendResult, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return SendResult{}, err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return SendResult{}, err
	}
	msg, err := buildFlowMessage(spec)
	if err != nil {
		return SendResult{}, err
	}
	if flavor == "" {
		flavor = FlavorMixed
	}
	nodes := buttonsNodes(jid, flavor, time.Now())
	resp, err := cli.SendMessage(ctx, jid, msg, whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
	if err == nil {
		return SendResult{ID: resp.ID}, nil
	}
	if !fallback {
		return SendResult{}, fmt.Errorf("flow send refused: %w", err)
	}
	resp, ferr := cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(strings.TrimSpace(spec.Text))})
	if ferr != nil {
		return SendResult{}, fmt.Errorf("flow send refused (%v) and fallback failed: %w", err, ferr)
	}
	return SendResult{ID: resp.ID, Fallback: true, Err: err.Error()}, nil
}

// SendList sends a single-select list message. whatsmeow adds its <biz><list/>
// node itself. If WhatsApp refuses it and fallback is set, the rows go out as a
// numbered plain-text list instead.
func (m *Manager) SendList(ctx context.Context, account, to string, spec ListSpec, fallback bool) (SendResult, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return SendResult{}, err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return SendResult{}, err
	}
	msg, err := buildListMessage(spec)
	if err != nil {
		return SendResult{}, err
	}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err == nil {
		return SendResult{ID: resp.ID}, nil
	}
	if !fallback {
		return SendResult{}, fmt.Errorf("list send refused: %w", err)
	}
	resp, ferr := cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(listFallbackText(spec))})
	if ferr != nil {
		return SendResult{}, fmt.Errorf("list send refused (%v) and fallback failed: %w", err, ferr)
	}
	return SendResult{ID: resp.ID, Fallback: true, Err: err.Error()}, nil
}

// SendMedia uploads and sends an image/video/document/audio. `data` is base64, an
// http(s) URL or an upload id; kind is one of image|video|document|audio.
func (m *Manager) SendMedia(ctx context.Context, account, to, kind, data, caption, mimeType, fileName string) (string, error) {
	return m.SendMediaWith(ctx, account, to, kind, data, caption, mimeType, fileName, SendOptions{})
}

// SendMediaWith is SendMedia that can also mention people and quote a message.
// An uploaded file is deleted once sent; after a failed send it stays until it
// expires, so the send can be retried.
func (m *Manager) SendMediaWith(ctx context.Context, account, to, kind, data, caption, mimeType, fileName string, opts SendOptions) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return "", err
	}
	ci, err := m.contextInfo(ctx, cli, account, jid, opts)
	if err != nil {
		return "", err
	}
	uploaded := strings.HasPrefix(data, uploadPrefix)
	raw, err := m.loadMedia(ctx, account, data)
	if err != nil {
		return "", err
	}
	if uploaded && mimeType == "" && kind != "audio" {
		mimeType = sniffMime(raw)
	}
	if uploaded && kind == "image" && mimeType != "image/jpeg" && mimeType != "image/png" {
		return "", fmt.Errorf("WhatsApp shows only JPEG and PNG as photos and this file is %s; send it with mediatype document", mimeType)
	}
	var mt whatsmeow.MediaType
	switch kind {
	case "image":
		mt = whatsmeow.MediaImage
	case "video":
		mt = whatsmeow.MediaVideo
	case "audio":
		mt = whatsmeow.MediaAudio
	case "document":
		mt = whatsmeow.MediaDocument
	default:
		return "", fmt.Errorf("unknown media kind %q", kind)
	}
	var up whatsmeow.UploadResponse
	var extra whatsmeow.SendRequestExtra
	if jid.Server == types.NewsletterServer { // channels are public, so their media is not encrypted
		up, err = cli.UploadNewsletter(ctx, raw, mt)
		extra.MediaHandle = up.Handle
	} else {
		up, err = cli.Upload(ctx, raw, mt)
	}
	if err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}
	msg := &waE2E.Message{}
	switch kind {
	case "image":
		msg.ImageMessage = &waE2E.ImageMessage{
			ContextInfo: ci,
			Caption:     strPtrOrNil(caption), Mimetype: strPtrOrNil(mimeType),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}
	case "video":
		msg.VideoMessage = &waE2E.VideoMessage{
			ContextInfo: ci,
			Caption:     strPtrOrNil(caption), Mimetype: strPtrOrNil(mimeType),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}
	case "audio":
		msg.AudioMessage = &waE2E.AudioMessage{
			ContextInfo: ci,
			Mimetype:    proto.String(orDefault(mimeType, "audio/ogg; codecs=opus")), PTT: proto.Bool(true),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}
	case "document":
		msg.DocumentMessage = &waE2E.DocumentMessage{
			ContextInfo: ci,
			Caption:     strPtrOrNil(caption), Mimetype: strPtrOrNil(mimeType), FileName: strPtrOrNil(fileName),
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
		}
	}
	resp, err := cli.SendMessage(ctx, jid, msg, extra)
	if err != nil {
		return "", err
	}
	m.dropUpload(data)
	m.recordOutbound(cli, jid, resp, msg, orDefault(caption, fileName), kind)
	return resp.ID, nil
}

// recordOutbound stores a message we sent. For media it persists the upload metadata/keys already returned by
// cli.Upload on an outbound media send so whatsapp_download_media works for
// sent media without re-downloading or storing file bytes in Postgres.
func (m *Manager) recordOutbound(cli *whatsmeow.Client, chatJID types.JID, resp whatsmeow.SendResponse, msg *waE2E.Message, body, kind string) {
	if m.ingest == nil || cli == nil || cli.Store == nil {
		return
	}
	acct := accountKey(cli.Store.ID)
	if acct == "" {
		return
	}
	sender := ""
	if cli.Store.ID != nil {
		sender = cli.Store.ID.String()
	}
	ts := resp.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	mediaRaw, _ := slimMediaProto(msg)
	out := appstore.Message{
		ID:         resp.ID,
		ChatJID:    chatJID.String(),
		SenderJID:  sender,
		FromMe:     true,
		TS:         ts.UnixMilli(),
		Body:       body,
		MediaType:  kind,
		MediaProto: mediaRaw,
	}
	addExtras(&out, msg)
	m.enqueueMessage(acct, out, nil)
}

// React reacts to a message (empty emoji removes the reaction).
func (m *Manager) React(ctx context.Context, account, chat, sender, msgID, emoji string) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	chatJID, err := resolveJID(chat)
	if err != nil {
		return "", err
	}
	senderJID := chatJID
	if sender != "" {
		if senderJID, err = resolveJID(sender); err != nil {
			return "", err
		}
	}
	acct := m.acct(account)
	// WhatsApp files a reaction under the author of the message, which in a
	// group (or on our own message) is not the chat.
	if stored, err := m.store.GetMessage(ctx, acct, msgID); err == nil && stored != nil {
		if stored.FromMe {
			senderJID = cli.Store.GetJID().ToNonAD()
		} else if author, err := types.ParseJID(stored.SenderJID); err == nil && author.User != "" {
			senderJID = author.ToNonAD()
		}
	}
	msg := cli.BuildReaction(chatJID, senderJID, types.MessageID(msgID), emoji)
	resp, err := cli.SendMessage(ctx, chatJID, msg)
	if err != nil {
		return "", err
	}
	m.enqueueWork(acct, func(ctx context.Context) error {
		return m.saveEvents(ctx, acct, chatJID, []appstore.Event{{MsgID: msgID, Actor: appstore.ActorMe,
			Kind: appstore.EventReaction, Value: emoji, TS: resp.Timestamp.UnixMilli()}})
	})
	return resp.ID, nil
}

// Contact is a stored contact enriched with the resolved phone number.
type Contact struct {
	JID           string `json:"JID"`
	Number        string `json:"Number"` // full phone digits when known; empty for privacy-only (@lid) contacts with no mapping
	Found         bool   `json:"Found"`
	FirstName     string `json:"FirstName"`
	FullName      string `json:"FullName"`
	PushName      string `json:"PushName"`
	BusinessName  string `json:"BusinessName"`
	RedactedPhone string `json:"RedactedPhone"`
}

// Contacts returns the account's stored contacts, each enriched with the sender
// phone number and merged across @lid / @s.whatsapp.net counterparts via
// whatsmeow's LIDStore API (cli.Store.LIDs.GetPNForLID / GetLIDForPN).
func (m *Manager) Contacts(ctx context.Context, account string) (map[string]Contact, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	raw, err := cli.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Contact, len(raw))
	for jid, c := range raw {
		alt := alternateJID(ctx, cli, jid)
		num := ""
		switch jid.Server {
		case types.DefaultUserServer:
			num = jid.User
		case types.HiddenUserServer:
			if !alt.IsEmpty() {
				num = alt.User
			}
		}
		if !alt.IsEmpty() {
			if altInfo, ok := raw[alt]; ok {
				c = mergeContactInfo(c, altInfo)
			}
		}
		out[jid.String()] = Contact{
			JID:           jid.String(),
			Number:        num,
			Found:         c.Found,
			FirstName:     c.FirstName,
			FullName:      c.FullName,
			PushName:      c.PushName,
			BusinessName:  c.BusinessName,
			RedactedPhone: c.RedactedPhone,
		}
	}
	return out, nil
}

// CheckNumbers reports which numbers are on WhatsApp.
func (m *Manager) CheckNumbers(ctx context.Context, account string, numbers []string) ([]types.IsOnWhatsAppResponse, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	return cli.IsOnWhatsApp(ctx, numbers)
}

// Groups returns all joined groups.
func (m *Manager) Groups(ctx context.Context, account string) ([]*types.GroupInfo, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	return cli.GetJoinedGroups(ctx)
}

// GroupInfo returns info for one group.
func (m *Manager) GroupInfo(ctx context.Context, account, groupJID string) (*types.GroupInfo, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return nil, err
	}
	return cli.GetGroupInfo(ctx, jid)
}

// CreateGroup creates a group with the given participants (numbers or JIDs).
func (m *Manager) CreateGroup(ctx context.Context, account, name string, participants []string) (*types.GroupInfo, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	jids, err := resolveJIDs(participants)
	if err != nil {
		return nil, err
	}
	return cli.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: jids})
}

// InviteLink returns a group's invite link.
func (m *Manager) InviteLink(ctx context.Context, account, groupJID string, reset bool) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return "", err
	}
	return cli.GetGroupInviteLink(ctx, jid, reset)
}

// UpdateParticipants add/remove/promote/demote group members.
func (m *Manager) UpdateParticipants(ctx context.Context, account, groupJID, action string, participants []string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return err
	}
	jids, err := resolveJIDs(participants)
	if err != nil {
		return err
	}
	var change whatsmeow.ParticipantChange
	switch action {
	case "add":
		change = whatsmeow.ParticipantChangeAdd
	case "remove":
		change = whatsmeow.ParticipantChangeRemove
	case "promote":
		change = whatsmeow.ParticipantChangePromote
	case "demote":
		change = whatsmeow.ParticipantChangeDemote
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	res, err := cli.UpdateGroupParticipants(ctx, jid, jids, change)
	if err != nil {
		return err
	}
	return participantErrors(res)
}

// SetGroupName changes a group's subject.
func (m *Manager) SetGroupName(ctx context.Context, account, groupJID, name string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return err
	}
	return cli.SetGroupName(ctx, jid, name)
}

// LeaveGroup leaves a group.
func (m *Manager) LeaveGroup(ctx context.Context, account, groupJID string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, err := types.ParseJID(groupJID)
	if err != nil {
		return err
	}
	return cli.LeaveGroup(ctx, jid)
}

// SendSticker sends a webp sticker (URL or base64).
func (m *Manager) SendSticker(ctx context.Context, account, to, data string, opts SendOptions) (string, error) {
	cli, jid, raw, err := m.prep(ctx, account, to, data)
	if err != nil {
		return "", err
	}
	ci, err := m.contextInfo(ctx, cli, account, jid, opts)
	if err != nil {
		return "", err
	}
	up, err := cli.Upload(ctx, raw, whatsmeow.MediaImage)
	if err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}
	msg := &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		ContextInfo: ci,
		Mimetype:    proto.String("image/webp"),
		URL:         &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
		FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength,
	}}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", err
	}
	m.dropUpload(data)
	m.recordOutbound(cli, jid, resp, msg, "", "sticker")
	return resp.ID, nil
}

// SendLocation sends a location pin.
func (m *Manager) SendLocation(ctx context.Context, account, to string, lat, lon float64, name, address string, opts SendOptions) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return "", err
	}
	ci, err := m.contextInfo(ctx, cli, account, jid, opts)
	if err != nil {
		return "", err
	}
	msg := &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
		ContextInfo:     ci,
		DegreesLatitude: proto.Float64(lat), DegreesLongitude: proto.Float64(lon),
		Name: strPtrOrNil(name), Address: strPtrOrNil(address),
	}}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", err
	}
	m.recordOutbound(cli, jid, resp, msg, messageText(msg), "")
	return resp.ID, nil
}

// SendContact sends a single contact card.
func (m *Manager) SendContact(ctx context.Context, account, to, fullName, phone string, opts SendOptions) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return "", err
	}
	ci, err := m.contextInfo(ctx, cli, account, jid, opts)
	if err != nil {
		return "", err
	}
	waid := onlyDigits(phone)
	vcard := fmt.Sprintf("BEGIN:VCARD\nVERSION:3.0\nFN:%s\nTEL;type=CELL;type=VOICE;waid=%s:%s\nEND:VCARD", fullName, waid, phone)
	msg := &waE2E.Message{ContactMessage: &waE2E.ContactMessage{
		ContextInfo: ci,
		DisplayName: proto.String(fullName), Vcard: proto.String(vcard),
	}}
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", err
	}
	m.recordOutbound(cli, jid, resp, msg, fullName, "")
	return resp.ID, nil
}

// SendPoll sends a poll.
func (m *Manager) SendPoll(ctx context.Context, account, to, name string, options []string, selectable int, opts SendOptions) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return "", err
	}
	if selectable <= 0 {
		selectable = 1
	}
	ci, err := m.contextInfo(ctx, cli, account, jid, opts)
	if err != nil {
		return "", err
	}
	msg := cli.BuildPollCreation(name, options, selectable)
	msg.PollCreationMessage.ContextInfo = ci
	resp, err := cli.SendMessage(ctx, jid, msg)
	if err != nil {
		return "", err
	}
	m.recordOutbound(cli, jid, resp, msg, name, "")
	return resp.ID, nil
}

// DeleteMessage revokes (deletes for everyone) one of our own messages.
func (m *Manager) DeleteMessage(ctx context.Context, account, chat, msgID string) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	chatJID, err := resolveJID(chat)
	if err != nil {
		return "", err
	}
	own := types.EmptyJID
	if cli.Store.ID != nil {
		own = *cli.Store.ID
	}
	resp, err := cli.SendMessage(ctx, chatJID, cli.BuildRevoke(chatJID, own, types.MessageID(msgID)))
	if err != nil {
		return "", err
	}
	acct := m.acct(account)
	m.enqueueWork(acct, func(ctx context.Context) error {
		return m.changeMessage(ctx, acct, ownInfo(chatJID), msgID, func() error { return m.store.MarkDeleted(ctx, acct, msgID, resp.Timestamp.UnixMilli()) })
	})
	return resp.ID, nil
}

// EditMessage edits the text of one of our own messages.
func (m *Manager) EditMessage(ctx context.Context, account, chat, msgID, newText string) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	chatJID, err := resolveJID(chat)
	if err != nil {
		return "", err
	}
	newMsg := &waE2E.Message{Conversation: proto.String(newText)}
	resp, err := cli.SendMessage(ctx, chatJID, cli.BuildEdit(chatJID, types.MessageID(msgID), newMsg))
	if err != nil {
		return "", err
	}
	acct := m.acct(account)
	m.enqueueWork(acct, func(ctx context.Context) error {
		return m.changeMessage(ctx, acct, ownInfo(chatJID), msgID, func() error { return m.store.EditBody(ctx, acct, msgID, newText) })
	})
	return resp.ID, nil
}

// ownInfo describes a change this account made in chat.
func ownInfo(chat types.JID) types.MessageInfo {
	return types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, IsFromMe: true}}
}

// SetPresence sets global presence: available | unavailable.
func (m *Manager) SetPresence(ctx context.Context, account, presence string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	switch presence {
	case "available":
		return cli.SendPresence(ctx, types.PresenceAvailable)
	case "unavailable":
		return cli.SendPresence(ctx, types.PresenceUnavailable)
	default:
		return fmt.Errorf("presence must be available|unavailable")
	}
}

// ChatPresence sends a typing/recording indicator to a chat.
func (m *Manager) ChatPresence(ctx context.Context, account, to, state string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return err
	}
	switch state {
	case "composing":
		return cli.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaText)
	case "recording":
		return cli.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaAudio)
	case "paused":
		return cli.SendChatPresence(ctx, jid, types.ChatPresencePaused, types.ChatPresenceMediaText)
	default:
		return fmt.Errorf("state must be composing|recording|paused")
	}
}

// MarkRead marks messages as read in a chat.
func (m *Manager) MarkRead(ctx context.Context, account, chat, sender string, ids []string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	chatJID, err := resolveJID(chat)
	if err != nil {
		return err
	}
	senderJID := chatJID
	if sender != "" {
		if senderJID, err = resolveJID(sender); err != nil {
			return err
		}
	}
	msgIDs := make([]types.MessageID, 0, len(ids))
	for _, s := range ids {
		msgIDs = append(msgIDs, types.MessageID(s))
	}
	now := time.Now()
	if err := cli.MarkRead(ctx, msgIDs, now, chatJID, senderJID); err != nil {
		return err
	}
	return m.markChatRead(ctx, m.acct(account), chatJID, ids, now)
}

// prep resolves the client + JID and loads media bytes in one shot.
func (m *Manager) prep(ctx context.Context, account, to, data string) (*whatsmeow.Client, types.JID, []byte, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, types.JID{}, nil, err
	}
	jid, err := resolveJID(to)
	if err != nil {
		return nil, types.JID{}, nil, err
	}
	raw, err := m.loadMedia(ctx, account, data)
	if err != nil {
		return nil, types.JID{}, nil, err
	}
	return cli, jid, raw, nil
}

func onlyDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// GroupParticipants returns a group's participant list.
func (m *Manager) GroupParticipants(ctx context.Context, account, groupJID string) ([]types.GroupParticipant, error) {
	info, err := m.GroupInfo(ctx, account, groupJID)
	if err != nil {
		return nil, err
	}
	return info.Participants, nil
}

// FetchProfile returns basic user info for a number.
func (m *Manager) FetchProfile(ctx context.Context, account, number string) (map[types.JID]types.UserInfo, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	jid, err := resolveJID(number)
	if err != nil {
		return nil, err
	}
	return cli.GetUserInfo(ctx, []types.JID{jid})
}

// FetchBusinessProfile returns a number's WhatsApp Business profile.
func (m *Manager) FetchBusinessProfile(ctx context.Context, account, number string) (*types.BusinessProfile, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	jid, err := resolveJID(number)
	if err != nil {
		return nil, err
	}
	return cli.GetBusinessProfile(ctx, jid)
}

// ProfilePictureURL returns a contact's profile picture URL.
func (m *Manager) ProfilePictureURL(ctx context.Context, account, number string) (string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return "", err
	}
	jid, err := resolveJID(number)
	if err != nil {
		return "", err
	}
	info, err := cli.GetProfilePictureInfo(ctx, jid, nil)
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", nil
	}
	return info.URL, nil
}

// GetPrivacy returns the account's privacy settings.
func (m *Manager) GetPrivacy(ctx context.Context, account string) (types.PrivacySettings, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return types.PrivacySettings{}, err
	}
	return cli.GetPrivacySettings(ctx), nil
}

// UpdateProfileStatus sets the account's "about" text.
func (m *Manager) UpdateProfileStatus(ctx context.Context, account, status string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	return cli.SetStatusMessage(ctx, types.SetStatusInput{Text: proto.String(status)})
}

// BlockContact blocks or unblocks a number.
func (m *Manager) BlockContact(ctx context.Context, account, number, action string) error {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return err
	}
	jid, err := resolveJID(number)
	if err != nil {
		return err
	}
	var act events.BlocklistChangeAction
	switch action {
	case "block":
		act = events.BlocklistChangeActionBlock
	case "unblock":
		act = events.BlocklistChangeActionUnblock
	default:
		return fmt.Errorf("action must be block|unblock")
	}
	_, err = cli.UpdateBlocklist(ctx, jid, act)
	return err
}

// InstanceState reports connection/login state of an account.
func (m *Manager) InstanceState(ctx context.Context, account string) (map[string]any, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, err
	}
	jid := ""
	if cli.Store.ID != nil {
		jid = cli.Store.ID.String()
	}
	return map[string]any{"jid": jid, "connected": cli.IsConnected(), "loggedIn": cli.IsLoggedIn()}, nil
}

// Logout unlinks the account's device and deletes everything stored for it.
func (m *Manager) Logout(ctx context.Context, account string) error {
	m.mu.RLock()
	key := m.resolveLocked(account)
	m.mu.RUnlock()
	if key == "" {
		return fmt.Errorf("no connected WhatsApp account to log out")
	}
	unlinked, err := m.Purge(ctx, key)
	if err != nil {
		return err
	}
	if !unlinked {
		return fmt.Errorf("stored data deleted, but WhatsApp could not be reached: remove the device under Linked devices on the phone")
	}
	return nil
}

// ListDevices lists the linked-account JIDs known to the store.
func (m *Manager) ListDevices(ctx context.Context) ([]string, error) {
	devices, err := m.container.GetAllDevices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(devices))
	for _, d := range devices {
		if d.ID != nil {
			out = append(out, d.ID.String())
		}
	}
	return out, nil
}

// ListChats / ListMessages delegate to our store. ListChats additionally
// resolves a display name for each chat — the store only records JIDs — using
// joined-group subjects (cached) for groups and the contact store for
// individuals.
func (m *Manager) ListChats(ctx context.Context, account string, limit int) ([]appstore.Chat, error) {
	chats, err := m.store.ListChats(ctx, m.acct(account), limit)
	if err != nil {
		return nil, err
	}
	m.fillChatNames(ctx, account, chats)
	return chats, nil
}

func (m *Manager) ListMessages(ctx context.Context, account, chatJID string, limit int) ([]appstore.Message, error) {
	if m.store == nil {
		return []appstore.Message{}, nil
	}
	variants := m.chatJIDVariants(ctx, account, chatJID)
	return m.store.ListMessagesForJIDs(ctx, m.acct(account), variants, limit)
}

// chatJIDVariants normalizes a chat identifier (expanding bare phone digits to
// @s.whatsapp.net) and returns both its @s.whatsapp.net and @lid forms when a
// LID<->PN mapping is known for the caller's account.
func (m *Manager) chatJIDVariants(ctx context.Context, account, chatJID string) []string {
	chatJID = strings.TrimSpace(chatJID)
	if chatJID == "" {
		return nil
	}
	if !strings.Contains(chatJID, "@") {
		if r, err := resolveJID(chatJID); err == nil {
			chatJID = r.String()
		}
	}
	out := []string{chatJID}
	parsed, err := types.ParseJID(chatJID)
	if err != nil {
		return out
	}
	if alt := alternateJID(ctx, m.lookupClient(account), parsed); !alt.IsEmpty() && alt.String() != chatJID {
		out = append(out, alt.String())
	}
	return out
}

// maxMediaBytes caps a single media download so the base64 result stays within
// what the transport can carry.
const maxMediaBytes = 20 << 20 // 20 MiB

// DownloadMedia fetches the media bytes of a stored message (image, audio/voice,
// video, document, sticker) by message ID, using the message proto we persisted
// at receive/send time. Returns the bytes, mime type and a suggested filename.
// Only messages stored after media support was enabled carry the proto.
func (m *Manager) DownloadMedia(ctx context.Context, account, msgID string) ([]byte, string, string, error) {
	cli, err := m.clientFor(ctx, account)
	if err != nil {
		return nil, "", "", err
	}
	msg, err := m.storedMedia(ctx, m.acct(account), msgID)
	if err != nil {
		return nil, "", "", err
	}
	dl, mime, name := mediaPart(msg, msgID)
	if dl == nil {
		return nil, "", "", fmt.Errorf("message %q carries no downloadable media", msgID)
	}
	data, err := cli.Download(ctx, dl)
	if err != nil {
		return nil, "", "", fmt.Errorf("download: %w", err)
	}
	if len(data) > maxMediaBytes {
		return nil, "", "", fmt.Errorf("media is %d bytes, over the %d limit", len(data), maxMediaBytes)
	}
	return data, mime, name, nil
}

// mediaPart returns the downloadable media part of a message plus its mime type
// and a suggested filename (msgID + extension derived from the mime type).
func mediaPart(msg *waE2E.Message, msgID string) (whatsmeow.DownloadableMessage, string, string) {
	if isViewOnceMessage(msg) {
		return nil, "", ""
	}
	msg = unwrapMessage(msg)
	switch {
	case msg.GetImageMessage() != nil:
		p := msg.GetImageMessage()
		return p, p.GetMimetype(), mediaFilename(msgID, p.GetMimetype(), "jpg")
	case msg.GetVideoMessage() != nil:
		p := msg.GetVideoMessage()
		return p, p.GetMimetype(), mediaFilename(msgID, p.GetMimetype(), "mp4")
	case msg.GetAudioMessage() != nil:
		p := msg.GetAudioMessage()
		return p, p.GetMimetype(), mediaFilename(msgID, p.GetMimetype(), "ogg")
	case msg.GetDocumentMessage() != nil:
		p := msg.GetDocumentMessage()
		name := p.GetFileName()
		if name == "" {
			name = mediaFilename(msgID, p.GetMimetype(), "bin")
		}
		return p, p.GetMimetype(), name
	case msg.GetStickerMessage() != nil:
		p := msg.GetStickerMessage()
		return p, p.GetMimetype(), mediaFilename(msgID, p.GetMimetype(), "webp")
	default:
		return nil, "", ""
	}
}

// mediaFilename builds "<msgID>.<ext>" from a mime type, falling back to def.
func mediaFilename(msgID, mime, def string) string {
	ext := def
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = mime[:i]
	}
	if j := strings.IndexByte(mime, '/'); j >= 0 {
		if sub := strings.TrimSpace(mime[j+1:]); sub != "" {
			switch sub {
			case "jpeg":
				ext = "jpg"
			case "mpeg":
				ext = "mp3"
			default:
				ext = sub
			}
		}
	}
	return msgID + "." + ext
}

func (m *Manager) acct(account string) string {
	if account != "" {
		return account
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.strict {
		return ""
	}
	// store keys chats/messages by the full account JID string; resolve via client
	if cli := m.clients[m.def]; cli != nil && cli.Store.ID != nil {
		return cli.Store.ID.String()
	}
	return m.def
}

// groupNameTTL bounds how long resolved group and newsletter names are reused.
//
// It is long on purpose. Refreshing means asking WhatsApp for every joined
// group, which makes whatsmeow write thousands of rows and — because it handles
// nodes serially — holds up message reception while it does. Names barely ever
// change, and a stale one costs nothing, so this is worth paying roughly once a
// day rather than every few minutes. Resolved names are written to the chats
// table as well, so after the first pass a listing usually needs no lookup at
// all and this never fires.
const groupNameTTL = 12 * time.Hour

// fillChatNames resolves a display name for every chat that has none. It is
// best-effort: any lookup failure leaves that chat's name empty rather than
// failing the whole listing. Groups use joined-group subjects (cached);
// individuals use the whatsmeow contact store; status/newsletter are special.
// chatNameLookupTimeout bounds the WhatsApp round-trips one chat listing may
// wait on before it gives up and returns the names it already has.
const chatNameLookupTimeout = 5 * time.Second

func (m *Manager) fillChatNames(ctx context.Context, account string, chats []appstore.Chat) {
	needGroup, needNewsletter, needOther := false, false, false
	for i := range chats {
		if chats[i].Name != "" {
			continue
		}
		switch {
		case strings.HasSuffix(chats[i].JID, "@g.us"):
			needGroup = true
		case strings.HasSuffix(chats[i].JID, "@newsletter"):
			needNewsletter = true
		case chats[i].JID == "status@broadcast":
			// handled without a lookup
		default:
			needOther = true
		}
	}
	if !needGroup && !needNewsletter && !needOther {
		return
	}
	cli := m.lookupClient(account)
	if cli == nil {
		return // no registered client: leave names empty rather than error the listing
	}
	// Group and newsletter names come from a cache that refreshes in the
	// background over the WhatsApp socket; only require a live connection when
	// one of those is actually needed. Local 1:1 contact lookups read straight
	// from the database and work even while the socket is reconnecting.
	var groups, newsletters map[string]string
	if needGroup || needNewsletter {
		if connCli, err := m.clientFor(ctx, account); err == nil {
			if needGroup {
				groups = m.groupNames(ctx, account, connCli)
			}
			if needNewsletter {
				newsletters = m.newsletterNames(ctx, account, connCli)
			}
		}
	}
	// The contact reads below are local, but there is one per chat; bound the
	// loop so a contended pool cannot stretch a listing past its caller's
	// patience. These are reads, so cutting one short damages nothing.
	ctx, cancel := context.WithTimeout(ctx, chatNameLookupTimeout)
	defer cancel()
	learned := map[string]string{}
	defer func() { m.rememberChatNames(account, learned) }()
	for i := range chats {
		c := &chats[i]
		if c.Name != "" {
			continue
		}
		if ctx.Err() != nil {
			return // out of time; the rest keep their JID-derived names
		}
		switch {
		case strings.HasSuffix(c.JID, "@g.us"):
			c.Name = groups[c.JID]
		case strings.HasSuffix(c.JID, "@newsletter"):
			c.Name = newsletters[c.JID]
		case c.JID == "status@broadcast":
			c.Name = "Status"
		default:
			jid, err := types.ParseJID(c.JID)
			if err != nil {
				continue
			}
			c.Name = bestContactName(resolveContactInfo(ctx, cli, jid))
		}
		if c.Name != "" {
			learned[c.JID] = c.Name
		}
	}
}

// rememberChatNames stores the names a listing just resolved, so the next one
// reads them from the database instead of asking WhatsApp again. It runs in the
// background on its own context: nobody is waiting on a cache warm-up, and the
// caller's context is about to be cancelled.
func (m *Manager) rememberChatNames(account string, names map[string]string) {
	if len(names) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := m.store.SaveChatNames(ctx, m.acct(account), names); err != nil {
			m.log.Warnf("storing chat names: %v", err)
		}
	}()
}

// bestContactName picks the most human name from a whatsmeow contact, following
// the precedence WhatsApp itself uses.
func bestContactName(c types.ContactInfo) string {
	switch {
	case c.FullName != "":
		return c.FullName
	case c.FirstName != "":
		return c.FirstName
	case c.PushName != "":
		return c.PushName
	case c.BusinessName != "":
		return c.BusinessName
	default:
		return c.RedactedPhone
	}
}

// alternateJID returns the counterpart JID (@lid -> @s.whatsapp.net or
// @s.whatsapp.net -> @lid) using whatsmeow's LIDStore API, or EmptyJID when
// unknown.
//
// Note: whatsmeow's LID map is process-global (keyed by LID alone, not per
// account), since a WhatsApp LID<->PN mapping is a global identity property.
// Tenant isolation is enforced by scoping all chat, message, and contact reads
// by account_jid / device store.
func alternateJID(ctx context.Context, cli *whatsmeow.Client, jid types.JID) types.JID {
	if cli == nil || cli.Store == nil || cli.Store.LIDs == nil {
		return types.EmptyJID
	}
	base := jid.ToNonAD()
	switch base.Server {
	case types.HiddenUserServer:
		if pn, err := cli.Store.LIDs.GetPNForLID(ctx, base); err == nil && !pn.IsEmpty() && pn.User != "" {
			return pn.ToNonAD()
		}
	case types.DefaultUserServer:
		if lid, err := cli.Store.LIDs.GetLIDForPN(ctx, base); err == nil && !lid.IsEmpty() && lid.User != "" {
			return lid.ToNonAD()
		}
	}
	return types.EmptyJID
}

// resolveContactInfo reads a contact by its non-AD JID and merges any fields
// stored under its @lid / @s.whatsapp.net counterpart so address-book names on
// @s.whatsapp.net resolve for @lid chats/senders and vice-versa.
func resolveContactInfo(ctx context.Context, cli *whatsmeow.Client, jid types.JID) types.ContactInfo {
	if cli == nil || cli.Store == nil || cli.Store.Contacts == nil {
		return types.ContactInfo{}
	}
	base := jid.ToNonAD()
	info, _ := cli.Store.Contacts.GetContact(ctx, base)
	if alt := alternateJID(ctx, cli, base); !alt.IsEmpty() {
		if altInfo, err := cli.Store.Contacts.GetContact(ctx, alt); err == nil {
			info = mergeContactInfo(info, altInfo)
		}
	}
	return info
}

func mergeContactInfo(a, b types.ContactInfo) types.ContactInfo {
	return types.ContactInfo{
		Found:         a.Found || b.Found,
		FirstName:     orDefault(a.FirstName, b.FirstName),
		FullName:      orDefault(a.FullName, b.FullName),
		PushName:      orDefault(a.PushName, b.PushName),
		BusinessName:  orDefault(a.BusinessName, b.BusinessName),
		RedactedPhone: orDefault(a.RedactedPhone, b.RedactedPhone),
	}
}

// groupNames returns a JID->subject map for the account's joined groups, cached
// for groupNameTTL so find_chats doesn't pay a GetJoinedGroups round-trip on
// every call. On refresh failure it falls back to any (stale) cached map.
func (m *Manager) groupNames(ctx context.Context, account string, cli *whatsmeow.Client) map[string]string {
	return m.groupNameCache.lookup(ctx, m.acct(account), chatNameLookupTimeout, func(ctx context.Context) (map[string]string, error) {
		groups, err := cli.GetJoinedGroups(ctx)
		if err != nil {
			return nil, err
		}
		names := make(map[string]string, len(groups))
		for _, g := range groups {
			names[g.JID.String()] = g.Name
		}
		// Store the whole set, not just what a listing happened to show. This
		// refresh is the expensive one; writing everything it learned is what
		// lets the next process start find the names already in the database and
		// skip it entirely.
		m.rememberChatNames(account, names)
		return names, nil
	})
}

// newsletterNames returns a JID->name map for the account's subscribed
// newsletters (channels), cached for groupNameTTL so find_chats doesn't pay a
// GetSubscribedNewsletters round-trip on every call. Falls back to any stale
// cache on failure.
func (m *Manager) newsletterNames(ctx context.Context, account string, cli *whatsmeow.Client) map[string]string {
	return m.newsletterNameCache.lookup(ctx, m.acct(account), chatNameLookupTimeout, func(ctx context.Context) (map[string]string, error) {
		list, err := cli.GetSubscribedNewsletters(ctx)
		if err != nil {
			return nil, err
		}
		names := make(map[string]string, len(list))
		for _, nl := range list {
			if nl != nil {
				names[nl.ID.String()] = nl.ThreadMeta.Name.Text
			}
		}
		m.rememberChatNames(account, names)
		return names, nil
	})
}

// ---- small helpers -------------------------------------------------------

// isViewOnceMessage reports whether m is wrapped in any ViewOnce container.
func isViewOnceMessage(m *waE2E.Message) bool {
	for depth := 0; depth < 8 && m != nil; depth++ {
		if m.GetViewOnceMessage().GetMessage() != nil ||
			m.GetViewOnceMessageV2().GetMessage() != nil ||
			m.GetViewOnceMessageV2Extension().GetMessage() != nil {
			return true
		}
		switch {
		case m.GetDeviceSentMessage().GetMessage() != nil:
			m = m.GetDeviceSentMessage().GetMessage()
		case m.GetBotInvokeMessage().GetMessage() != nil:
			m = m.GetBotInvokeMessage().GetMessage()
		case m.GetEphemeralMessage().GetMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetLottieStickerMessage().GetMessage() != nil:
			m = m.GetLottieStickerMessage().GetMessage()
		case m.GetDocumentWithCaptionMessage().GetMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetEditedMessage().GetMessage() != nil:
			m = m.GetEditedMessage().GetMessage()
		case m.GetProtocolMessage().GetEditedMessage() != nil:
			m = m.GetProtocolMessage().GetEditedMessage()
		default:
			return false
		}
	}
	return false
}

// unwrapMessage peels off non-ViewOnce container wrappers (DeviceSentMessage,
// EphemeralMessage, DocumentWithCaptionMessage, EditedMessage, etc.) so media
// and text helpers see the inner payload. ViewOnce containers are deliberately
// NOT unwrapped so their content/keys are never persisted.
func unwrapMessage(m *waE2E.Message) *waE2E.Message {
	for depth := 0; depth < 8 && m != nil; depth++ {
		if m.GetViewOnceMessage().GetMessage() != nil ||
			m.GetViewOnceMessageV2().GetMessage() != nil ||
			m.GetViewOnceMessageV2Extension().GetMessage() != nil {
			return m
		}
		switch {
		case m.GetDeviceSentMessage().GetMessage() != nil:
			m = m.GetDeviceSentMessage().GetMessage()
		case m.GetBotInvokeMessage().GetMessage() != nil:
			m = m.GetBotInvokeMessage().GetMessage()
		case m.GetEphemeralMessage().GetMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetLottieStickerMessage().GetMessage() != nil:
			m = m.GetLottieStickerMessage().GetMessage()
		case m.GetDocumentWithCaptionMessage().GetMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetEditedMessage().GetMessage() != nil:
			m = m.GetEditedMessage().GetMessage()
		case m.GetProtocolMessage().GetEditedMessage() != nil:
			m = m.GetProtocolMessage().GetEditedMessage()
		default:
			return m
		}
	}
	return m
}

// slimMediaProto builds a minimal serialized waE2E.Message containing only the
// CDN pointers and cryptographic keys needed by whatsmeow.Client.Download
// (DirectPath, URL, MediaKey, FileSHA256, FileEncSHA256, FileLength, Mimetype,
// FileName), stripping JPEGThumbnail, ContextInfo, Waveform, and sidecars so no
// media or thumbnail bytes are stored in Postgres. Returns nil for ViewOnce.
func slimMediaProto(m *waE2E.Message) ([]byte, error) {
	if m == nil || isViewOnceMessage(m) {
		return nil, nil
	}
	m = unwrapMessage(m)
	var slim waE2E.Message
	switch {
	case m.GetImageMessage() != nil:
		src := m.GetImageMessage()
		slim.ImageMessage = &waE2E.ImageMessage{
			URL:           src.URL,
			DirectPath:    src.DirectPath,
			MediaKey:      src.MediaKey,
			FileSHA256:    src.FileSHA256,
			FileEncSHA256: src.FileEncSHA256,
			FileLength:    src.FileLength,
			Mimetype:      src.Mimetype,
		}
	case m.GetVideoMessage() != nil:
		src := m.GetVideoMessage()
		slim.VideoMessage = &waE2E.VideoMessage{
			URL:           src.URL,
			DirectPath:    src.DirectPath,
			MediaKey:      src.MediaKey,
			FileSHA256:    src.FileSHA256,
			FileEncSHA256: src.FileEncSHA256,
			FileLength:    src.FileLength,
			Mimetype:      src.Mimetype,
		}
	case m.GetAudioMessage() != nil:
		src := m.GetAudioMessage()
		slim.AudioMessage = &waE2E.AudioMessage{
			URL:           src.URL,
			DirectPath:    src.DirectPath,
			MediaKey:      src.MediaKey,
			FileSHA256:    src.FileSHA256,
			FileEncSHA256: src.FileEncSHA256,
			FileLength:    src.FileLength,
			Mimetype:      src.Mimetype,
			PTT:           src.PTT,
		}
	case m.GetDocumentMessage() != nil:
		src := m.GetDocumentMessage()
		slim.DocumentMessage = &waE2E.DocumentMessage{
			URL:           src.URL,
			DirectPath:    src.DirectPath,
			MediaKey:      src.MediaKey,
			FileSHA256:    src.FileSHA256,
			FileEncSHA256: src.FileEncSHA256,
			FileLength:    src.FileLength,
			Mimetype:      src.Mimetype,
			FileName:      src.FileName,
		}
	case m.GetStickerMessage() != nil:
		src := m.GetStickerMessage()
		slim.StickerMessage = &waE2E.StickerMessage{
			URL:           src.URL,
			DirectPath:    src.DirectPath,
			MediaKey:      src.MediaKey,
			FileSHA256:    src.FileSHA256,
			FileEncSHA256: src.FileEncSHA256,
			FileLength:    src.FileLength,
			Mimetype:      src.Mimetype,
		}
	default:
		return nil, nil
	}
	return proto.Marshal(&slim)
}

func messageText(m *waE2E.Message) string {
	if m == nil {
		return ""
	}
	if isViewOnceMessage(m) {
		return viewOnceBody
	}
	m = unwrapMessage(m)
	if m.Conversation != nil {
		return m.GetConversation()
	}
	if et := m.GetExtendedTextMessage(); et != nil {
		return et.GetText()
	}
	if im := m.GetImageMessage(); im != nil {
		return im.GetCaption()
	}
	if vm := m.GetVideoMessage(); vm != nil {
		return vm.GetCaption()
	}
	if dm := m.GetDocumentMessage(); dm != nil {
		if s := dm.GetCaption(); s != "" {
			return s
		}
		if s := dm.GetTitle(); s != "" {
			return s
		}
		return dm.GetFileName()
	}
	if r := interactiveReply(m); r != nil {
		return replyText(r)
	}
	if im := m.GetInteractiveMessage(); im != nil {
		return im.GetBody().GetText()
	}
	if lm := m.GetListMessage(); lm != nil {
		return lm.GetDescription()
	}
	if pm := pollOf(m); pm != nil {
		return pm.GetName()
	}
	if loc := m.GetLocationMessage(); loc != nil {
		if s := orDefault(loc.GetName(), loc.GetAddress()); s != "" {
			return s
		}
		return fmt.Sprintf("[location %.6f, %.6f]", loc.GetDegreesLatitude(), loc.GetDegreesLongitude())
	}
	if loc := m.GetLiveLocationMessage(); loc != nil {
		return strings.TrimSpace(fmt.Sprintf("[live location %.6f, %.6f] %s", loc.GetDegreesLatitude(), loc.GetDegreesLongitude(), loc.GetCaption()))
	}
	if ca := m.GetContactsArrayMessage(); ca != nil {
		names := make([]string, 0, len(ca.GetContacts()))
		for _, c := range ca.GetContacts() {
			names = append(names, c.GetDisplayName())
		}
		return "[contacts] " + strings.Join(names, ", ")
	}
	if cm := m.GetContactMessage(); cm != nil {
		return cm.GetDisplayName()
	}
	return ""
}

// replyText is how a button/list tap is stored as a message body. The id is kept
// so readers of find_messages can tell which option was picked.
func replyText(r *Reply) string {
	if r.Kind == "flow" {
		keys := make([]string, 0, len(r.Form))
		for k := range r.Form {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+": "+r.Form[k])
		}
		return fmt.Sprintf("[flow:%s] %s", r.ID, strings.Join(parts, "; "))
	}
	switch {
	case r.Text != "" && r.ID != "" && r.ID != r.Text:
		return fmt.Sprintf("%s [%s:%s]", r.Text, r.Kind, r.ID)
	case r.Text != "":
		return r.Text
	default:
		return fmt.Sprintf("[%s:%s]", r.Kind, r.ID)
	}
}

func mediaType(m *waE2E.Message) string {
	if m == nil {
		return ""
	}
	if isViewOnceMessage(m) {
		return "view_once"
	}
	m = unwrapMessage(m)
	switch {
	case m.GetImageMessage() != nil:
		return "image"
	case m.GetVideoMessage() != nil:
		return "video"
	case m.GetAudioMessage() != nil:
		return "audio"
	case m.GetDocumentMessage() != nil:
		return "document"
	case m.GetStickerMessage() != nil:
		return "sticker"
	default:
		return ""
	}
}

func resolveJIDs(items []string) ([]types.JID, error) {
	out := make([]types.JID, 0, len(items))
	for _, it := range items {
		j, err := resolveJID(it)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, nil
}

// loadMedia returns the bytes of an upload id, URL or base64 string.
func (m *Manager) loadMedia(ctx context.Context, account, data string) ([]byte, error) {
	if strings.HasPrefix(data, uploadPrefix) {
		return m.uploads.get(m.acct(account), data)
	}
	return m.loadBytes(ctx, data)
}

func (m *Manager) loadBytes(ctx context.Context, data string) ([]byte, error) {
	if strings.HasPrefix(data, "http://") || strings.HasPrefix(data, "https://") {
		if m.fetchURL != nil {
			return m.fetchURL(ctx, data)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, data, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	}
	if i := strings.Index(data, ","); strings.HasPrefix(data, "data:") && i > 0 {
		data = data[i+1:]
	}
	return base64.StdEncoding.DecodeString(data)
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return proto.String(s)
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// DefaultNumber returns the default (stdio) account's phone number, or "".
func (m *Manager) DefaultNumber() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if cli := m.clients[m.def]; cli != nil && cli.Store.ID != nil {
		return cli.Store.ID.User
	}
	return ""
}

// WaitReady blocks until the default client is logged in and connected, or the
// timeout elapses.
func (m *Manager) WaitReady(ctx context.Context, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		cli := m.clients[m.def]
		m.mu.RUnlock()
		if cli != nil && cli.IsConnected() && cli.IsLoggedIn() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
	return false
}
