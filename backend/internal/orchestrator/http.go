package orchestrator

import (
	"encoding/json"
	"net/http"
)

// HealthHandler answers GET /health for the orchestrator's probes (the deploy
// check and the container health check). Its API is gRPC (grpc.go).
func HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "role": "orchestrator"})
	})
	return mux
}
