package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AriOliv/whatsapp-mcp/internal/wa"
)

// AddUploadTool registers the tool that lets a caller send a file from their
// own computer: the file goes over HTTP, so it never has to be typed into a
// tool call. Only for modes that mount UploadHandler.
func AddUploadTool(s *mcp.Server, mgr *wa.Manager, publicURL string) {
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
