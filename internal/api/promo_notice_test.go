package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/promo"
)

func TestPromoClaim(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, home)
	}
	t.Setenv(promo.OptOutEnv, "")
	root := t.TempDir()
	claim := func(peer, origin string, disabled bool) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		registerPromoNotice(mux, Deps{
			Cfg:       config.Config{Web: config.WebConfig{Enabled: true}, DisablePromo: disabled},
			WebURL:    "http://127.0.0.1:8765",
			VaultRoot: root,
		})
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:8765"+promoClaimPath, nil)
		r.RemoteAddr = peer
		r.Header.Set("Origin", origin)
		assert.True(t, webSessionRequestAllowed(r))
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, r)
		return recorder
	}
	const local, origin = "127.0.0.1:50000", "http://127.0.0.1:8765"

	assert.Equal(t, http.StatusNoContent, claim("192.0.2.1:50000", origin, false).Code, "another computer")
	assert.Equal(t, http.StatusNoContent, claim(local, "https://docs.example.com", false).Code, "proxied origin")
	assert.Equal(t, http.StatusNoContent, claim(local, origin, true).Code, "opted out")
	first := claim(local, origin, false)
	assert.Equal(t, http.StatusOK, first.Code)
	assert.JSONEq(t, `{"text":"`+promo.Text+`","url":"`+promo.URL+`"}`, first.Body.String())
	assert.Equal(t, http.StatusNoContent, claim(local, origin, false).Code, "already seen")
}
