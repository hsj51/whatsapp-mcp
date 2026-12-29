package wa

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// MaxUploadBytes stays under the 100 MB request limit of Cloudflare's proxy.
	MaxUploadBytes = 95 << 20
	// UploadTTL is how long a link waits for its file, and then how long the
	// file waits to be sent.
	UploadTTL = 10 * time.Minute

	maxHeldBytes         = 512 << 20 // across all accounts; files are held in memory
	maxUploadsPerAccount = 10
	uploadPrefix         = "upload:"
)

var (
	ErrUploadLink = errors.New("this upload link is invalid, expired or already used; create a new one")
	ErrUploadSize = fmt.Errorf("a file must be between 1 byte and %d MB", MaxUploadBytes>>20)
	ErrUploadFull = errors.New("too many files are waiting to be sent; try again in a few minutes")
)

type upload struct {
	account string
	msgID   string // set on a download link: the message whose file it serves
	size    int64  // reserved before the body is read
	used    bool
	data    []byte // nil until the whole file has arrived
	expiry  *time.Timer
}

// uploads holds files between their upload and their send, in memory only.
// The ticket is the secret in the upload link; the media id is its hash, so
// seeing one does not give the other.
type uploads struct {
	mu   sync.Mutex
	byID map[string]*upload
	held int64
}

func newUploads() *uploads { return &uploads{byID: map[string]*upload{}} }

func uploadID(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:16])
}

func (u *uploads) create(account, msgID string) (ticket, media string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	ticket = hex.EncodeToString(b)
	id := uploadID(ticket)
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, up := range u.byID {
		if up.account == account {
			n++
		}
	}
	if n >= maxUploadsPerAccount {
		return "", "", ErrUploadFull
	}
	u.byID[id] = &upload{account: account, msgID: msgID, expiry: time.AfterFunc(UploadTTL, func() { u.drop(id) })}
	return ticket, uploadPrefix + id, nil
}

// receive stores the file for ticket, which works once. size is the declared
// length, reserved up front so parallel uploads cannot exhaust memory.
func (u *uploads) receive(ticket string, body io.Reader, size int64) ([]byte, error) {
	id := uploadID(ticket)
	u.mu.Lock()
	up := u.byID[id]
	var err error
	switch {
	case up == nil || up.used || up.msgID != "":
		err = ErrUploadLink
	case size <= 0 || size > MaxUploadBytes:
		err = ErrUploadSize
	case u.held+size > maxHeldBytes:
		err = ErrUploadFull
	default:
		up.used, up.size = true, size
		u.held += size
	}
	u.mu.Unlock()
	if err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(body, data); err != nil {
		u.drop(id)
		return nil, fmt.Errorf("upload interrupted, create a new link: %w", err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byID[id] != up {
		return nil, ErrUploadLink // expired while the file was arriving
	}
	up.data = data
	up.expiry.Reset(UploadTTL)
	return data, nil
}

// takeDownload uses up a download ticket.
func (u *uploads) takeDownload(ticket string) (account, msgID string, ok bool) {
	id := uploadID(ticket)
	u.mu.Lock()
	defer u.mu.Unlock()
	up := u.byID[id]
	if up == nil || up.msgID == "" {
		return "", "", false
	}
	up.expiry.Stop()
	delete(u.byID, id)
	return up.account, up.msgID, true
}

func (u *uploads) get(account, media string) ([]byte, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	up := u.byID[strings.TrimPrefix(media, uploadPrefix)]
	if up == nil || up.account != account {
		return nil, errors.New("no such upload: it was already sent or has expired; upload the file again")
	}
	if up.data == nil {
		return nil, errors.New("the file has not been uploaded to its link yet")
	}
	return up.data, nil
}

func (u *uploads) drop(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if up := u.byID[id]; up != nil {
		up.expiry.Stop()
		u.held -= up.size
		delete(u.byID, id)
	}
}

// dropUpload deletes an uploaded file once it was used; other media is ignored.
func (m *Manager) dropUpload(data string) {
	if id, ok := strings.CutPrefix(data, uploadPrefix); ok {
		m.uploads.drop(id)
	}
}

// CreateUpload opens a one-time upload for account. ticket goes in the upload
// link; media is what SendMedia takes once the file has arrived.
func (m *Manager) CreateUpload(account string) (ticket, media string, err error) {
	return m.uploads.create(m.acct(account), "")
}

// ReceiveUpload stores the file sent to an upload link.
func (m *Manager) ReceiveUpload(ticket string, body io.Reader, size int64) ([]byte, error) {
	return m.uploads.receive(ticket, body, size)
}

// sniffMime is http.DetectContentType plus the phone formats it does not know.
func sniffMime(data []byte) string {
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		switch string(data[8:12]) {
		case "heic", "heix", "mif1", "msf1":
			return "image/heic"
		case "qt  ":
			return "video/quicktime"
		}
	}
	return http.DetectContentType(data)
}
