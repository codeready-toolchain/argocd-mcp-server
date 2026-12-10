package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewHTTPHandler returns the HTTP handler for the given MCP server, serving:
//   - the MCP endpoint on `/mcp`
//   - the Prometheus metrics on `/metrics` (default registry)
//   - a health check on `/health`
//
// All endpoints are served by a single listener, with no option to disable
// the metrics or health endpoints.
func NewHTTPHandler(srv *mcp.Server, stateless bool) http.Handler {
	mux := http.NewServeMux()

	// MCP endpoint
	// Stateless mode configuration from server settings.
	// When Stateless is true, the server will not send notifications to clients
	// (e.g., tools/list_changed, prompts/list_changed). This disables dynamic
	// tool and prompt updates but is useful for container deployments, load
	// balancing, and serverless environments where maintaining client state
	// is not desired or possible.
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  stateless,
		DisableLocalhostProtection: true,
	}))

	// Metrics endpoint
	mux.Handle("/metrics", promhttp.Handler())

	// HealthCheck endpoint
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{ //nolint:errchkjson // map[string]string cannot fail to encode, and nothing can be done mid-write anyway
			"status": "healthy",
			"time":   time.Now().Format(time.RFC3339),
		})
	})

	return mux
}
