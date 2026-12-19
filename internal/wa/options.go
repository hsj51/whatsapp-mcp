package wa

import (
	"context"
	"strings"
)

// Option adjusts a Manager at construction.
type Option func(*Manager)

// WithStrictAccounts stops an empty account from falling back to the default
// (first paired) account. Multi-tenant deployments need this so a caller with
// no number of their own can never act on someone else's.
func WithStrictAccounts() Option {
	return func(m *Manager) { m.strict = true }
}

// WithHistorySyncDefaultOff turns history sync off unless WA_HISTORY_SYNC
// explicitly enables it.
func WithHistorySyncDefaultOff() Option {
	return func(m *Manager) { m.historyDefaultOff = true }
}

// WithMediaFetcher replaces the HTTP client used for media given by URL.
func WithMediaFetcher(fetch func(ctx context.Context, url string) ([]byte, error)) Option {
	return func(m *Manager) { m.fetchURL = fetch }
}

// WithPurgeHook runs fn for every account whose data is deleted, so state kept
// outside this package (OAuth refresh tokens) goes with it.
func WithPurgeHook(fn func(ctx context.Context, account string) error) Option {
	return func(m *Manager) { m.purgeHook = fn }
}

// WithPairApprover vets every web (OAuth) pairing, by flow id and paired
// account, once WhatsApp has confirmed the link and before the account is
// activated. An error unlinks and deletes the new device, and the login page
// shows the error.
func WithPairApprover(fn func(flowID, account string) error) Option {
	return func(m *Manager) { m.pairApprover = fn }
}

// WithHistoryLimits bounds stored history: importDays caps the history a
// newly linked phone sends (asked of WhatsApp at pairing, and enforced when
// storing it; on-demand requests are exempt), keepDays deletes messages older
// than that every hour. 0 means no limit.
func WithHistoryLimits(importDays, keepDays int) Option {
	return func(m *Manager) { m.historyImportDays, m.historyKeepDays = importDays, keepDays }
}

func historySyncOff(envVal string, defaultOff bool) bool {
	if strings.TrimSpace(envVal) == "" {
		return defaultOff
	}
	return isHistorySyncDisabled(envVal)
}
