package server

import (
	"encoding/json"
	"net/http"

	"github.com/kanurag94/go-reverse-proxy/internal/cache"
)

// adminHandler returns the handler of the admin endpoint. GET /stats reports
// store's statistics as JSON.
func adminHandler(store *cache.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Cache cache.Stats `json:"cache"`
		}{store.Stats()})
	})
	return mux
}
