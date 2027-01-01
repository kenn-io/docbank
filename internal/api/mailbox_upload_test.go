package api_test

import (
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestMailboxUploadBodyLimits(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"chunk", "transfer"} {
		for _, variant := range []string{"exact", "short", "changed", "extra"} {
			t.Run(kind+"/"+variant, func(t *testing.T) {
				ts, s := newTestServer(t, nil)
				raw := "abc"
				method, path := http.MethodPut, "/api/v1/mailbox/containers/synthetic-container/chunks/0"
				if kind == "transfer" {
					raw = "Subject: Synthetic\r\n\r\nBody\r\n"
					method, path = http.MethodPost, "/api/v1/mailbox/transfers"
				}
				hash := testHash(raw)
				body, want := raw, http.StatusOK
				switch variant {
				case "short":
					body, want = raw[:len(raw)-1], http.StatusConflict
				case "changed":
					body, want = "x"+raw[1:], http.StatusConflict
				case "extra":
					body, want = raw+"x", http.StatusRequestEntityTooLarge
				}
				request, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, io.NopCloser(strings.NewReader(body)))
				require.NoError(t, err)
				if kind == "chunk" {
					_, err = s.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{
						ID: "synthetic-container", Owner: "vault:" + s.VaultID(), SHA256: hash, Size: int64(len(raw)), Format: "mbox",
					})
					require.NoError(t, err)
					request.Header.Set(api.BlobSizeHeader, strconv.Itoa(len(raw)))
					request.Header.Set(api.BlobHashHeader, hash)
				} else {
					require.NoError(t, s.RegisterMailboxArchive(t.Context(), productionstore.MailboxArchive{
						ID: "synthetic-archive", Owner: "vault:" + s.VaultID(), Description: "Synthetic archive",
					}))
					declaration, err := json.Marshal(productionstore.MailboxTransferRequest{
						ArchiveID: "synthetic-archive", Reference: "message-1", SHA256: hash,
						Size: int64(len(raw)), Settings: "synthetic-settings", DestinationID: s.RootID(), Name: "message.eml",
					})
					require.NoError(t, err)
					request.Header.Set("X-Docbank-Transfer", base64.RawURLEncoding.EncodeToString(declaration))
				}
				response, err := ts.Client().Do(request)
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				result, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, want, response.StatusCode, string(result))
			})
		}
	}
}
