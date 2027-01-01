package api

import (
	"net/http"

	"go.kenn.io/docbank/internal/promo"
)

const promoClaimPath = "/api/daemon/promo/claim"

// registerPromoNotice gives the bundled web app the one-time Kenn app notice.
// Only the owner's own browser on this computer gets it, so shared and proxied
// vaults never show it. The route stays out of the API contract because nothing
// else uses it.
func registerPromoNotice(mux *http.ServeMux, d Deps) {
	mux.HandleFunc("POST "+promoClaimPath, func(w http.ResponseWriter, r *http.Request) {
		if !hostedBrowserAllowed(r, d, browserLoginSession(r.Context()), true) || !promo.Claim(d.VaultRoot, d.Cfg.DisablePromo) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"text": promo.Text, "url": promo.URL})
	})
}
