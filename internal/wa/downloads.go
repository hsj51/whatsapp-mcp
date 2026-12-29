package wa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

// MaxDownloadBytes bounds the temporary file a download may take on disk.
const (
	MaxDownloadBytes  = 512 << 20
	maxDownloadOnDisk = MaxDownloadBytes + 1<<10 // plus padding and signature
)

// ErrDownloadLink is returned for a link that cannot be used (again).
var ErrDownloadLink = errors.New("this download link is invalid, expired or already used; create a new one")

// Download describes a file that a download link will serve.
type Download struct {
	Ticket   string
	Filename string
	Mimetype string
	Bytes    uint64
	SHA256   []byte
}

func (m *Manager) storedMedia(ctx context.Context, acct, msgID string) (*waE2E.Message, error) {
	raw, _, err := m.store.GetMedia(ctx, acct, msgID)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("no downloadable media stored for message %q — only media received or sent after media support was enabled can be downloaded", msgID)
	}
	msg := &waE2E.Message{}
	if err := proto.Unmarshal(raw, msg); err != nil {
		return nil, fmt.Errorf("decode stored media: %w", err)
	}
	return msg, nil
}

// CreateDownload opens a one-time link to the media of a stored message.
func (m *Manager) CreateDownload(ctx context.Context, account, msgID string) (Download, error) {
	acct := m.acct(account)
	msg, err := m.storedMedia(ctx, acct, msgID)
	if err != nil {
		return Download{}, err
	}
	part, mime, name := mediaPart(msg, msgID)
	if part == nil {
		return Download{}, fmt.Errorf("message %q carries no downloadable media", msgID)
	}
	d := Download{Filename: name, Mimetype: mime, SHA256: part.GetFileSHA256()}
	if sized, ok := part.(interface{ GetFileLength() uint64 }); ok {
		d.Bytes = sized.GetFileLength()
	}
	if d.Bytes > MaxDownloadBytes {
		return Download{}, fmt.Errorf("the file is %d MB, over the %d MB limit", d.Bytes>>20, MaxDownloadBytes>>20)
	}
	d.Ticket, _, err = m.uploads.create(acct, msgID)
	return d, err
}

// OpenDownload uses up a ticket and returns its file, already fetched from
// WhatsApp. The file has no name on disk, so closing it deletes it.
func (m *Manager) OpenDownload(ctx context.Context, ticket string) (*os.File, error) {
	acct, msgID, ok := m.uploads.takeDownload(ticket)
	if !ok {
		return nil, ErrDownloadLink
	}
	cli, err := m.clientFor(ctx, acct)
	if err != nil {
		return nil, err
	}
	msg, err := m.storedMedia(ctx, acct, msgID)
	if err != nil {
		return nil, err
	}
	part, _, _ := mediaPart(msg, msgID)
	f, err := os.CreateTemp("", "wa-download-")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := cli.DownloadToFile(ctx, part, &cappedFile{File: f, left: maxDownloadOnDisk}); err != nil {
		f.Close()
		return nil, fmt.Errorf("WhatsApp did not deliver the file (old media expires; ask for it to be sent again): %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// cappedFile refuses to grow past its budget: the size a message declares is
// the sender's word, not a fact.
type cappedFile struct {
	*os.File
	left int64
}

func (c *cappedFile) Write(p []byte) (int, error) {
	if c.left -= int64(len(p)); c.left < 0 {
		return 0, fmt.Errorf("the file is over the %d MB limit", MaxDownloadBytes>>20)
	}
	return c.File.Write(p)
}

// Seek to the start means a fresh attempt, with a fresh budget.
func (c *cappedFile) Seek(offset int64, whence int) (int64, error) {
	if offset == 0 && whence == io.SeekStart {
		c.left = maxDownloadOnDisk
	}
	return c.File.Seek(offset, whence)
}

// ReadFrom hides os.File's own, which would bypass Write.
func (c *cappedFile) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{c}, r)
}
