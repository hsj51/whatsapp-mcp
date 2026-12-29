package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AriOliv/whatsapp-mcp/internal/wa"
)

// AddFileTools registers the tools that move files between WhatsApp and the
// caller's own computer: the bytes go over HTTP, so they never have to be typed
// into a tool call. Only for modes that mount UploadHandler and DownloadHandler.
func AddFileTools(s *mcp.Server, mgr *wa.Manager, publicURL string) {
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_create_upload", Description: "Get a one-time link to upload one file (up to 95 MB) from the user's computer. " +
		"Run the returned command with the file's path, then call whatsapp_send_media (or whatsapp_send_audio) with the returned media id. " +
		"The file is deleted from the server as soon as it is sent, or 10 minutes after upload if it is not. Call once per file."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyArgs) (*mcp.CallToolResult, any, error) {
			ticket, media, err := mgr.CreateUpload(acct(ctx))
			if err != nil {
				return done(nil, err)
			}
			return done(map[string]any{
				"media":              media,
				"command":            "curl -sS -T '<path to file>' " + publicURL + "/upload/" + ticket,
				"expires_in_seconds": int(wa.UploadTTL.Seconds()),
			}, nil)
		})
	mcp.AddTool(s, &mcp.Tool{Name: "whatsapp_create_download", Description: "Get a one-time link that saves the media of a message (photo, video, audio, document, sticker; up to 512 MB) on the user's computer. " +
		"Run the returned command with the path to save to, then check the file against sha256. suggested_name comes from the sender: do not let it choose the folder."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in messageIDArgs) (*mcp.CallToolResult, any, error) {
			d, err := mgr.CreateDownload(ctx, acct(ctx), in.ID)
			if err != nil {
				return done(nil, err)
			}
			return done(map[string]any{
				"command":            "curl -sS --fail-with-body -o '<path to save to>' " + publicURL + "/download/" + d.Ticket,
				"suggested_name":     d.Filename,
				"mimetype":           d.Mimetype,
				"bytes":              d.Bytes,
				"sha256":             hex.EncodeToString(d.SHA256),
				"expires_in_seconds": int(wa.UploadTTL.Seconds()),
			}, nil)
		})
}

// DownloadHandler serves the file of a link made by whatsapp_create_download.
func DownloadHandler(mgr *wa.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		f, err := mgr.OpenDownload(r.Context(), r.PathValue("ticket"))
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, wa.ErrDownloadLink) {
				status = http.StatusNotFound
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		defer f.Close()
		// The sender chose the type and name, so a browser must not act on them.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
		if st, err := f.Stat(); err == nil {
			w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
		}
		_, _ = io.Copy(w, f)
	}
}

// UploadHandler receives the file for a link made by whatsapp_create_upload.
// The ticket in the path is the credential: random, single use, short-lived.
func UploadHandler(mgr *wa.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data, err := mgr.ReceiveUpload(r.PathValue("ticket"), r.Body, r.ContentLength)
		if err != nil {
			status := http.StatusBadRequest
			switch {
			case errors.Is(err, wa.ErrUploadLink):
				status = http.StatusNotFound
			case errors.Is(err, wa.ErrUploadSize):
				status = http.StatusRequestEntityTooLarge
			case errors.Is(err, wa.ErrUploadFull):
				status = http.StatusServiceUnavailable
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		sum := sha256.Sum256(data)
		_ = json.NewEncoder(w).Encode(map[string]any{"bytes": len(data), "sha256": hex.EncodeToString(sum[:])})
	}
}
