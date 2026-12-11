package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/codeready-toolchain/argocd-mcp-server/internal/argocd"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverName is the product name identifying this server in its metrics:
// it is the name passed to the mcp-common metrics middleware, see server.New.
const serverName = "argocd-mcp-server"

// TestNewHTTPHandler verifies the HTTP wiring of the whole server: MCP clients
// can connect on `/mcp`, their calls are recorded by the mcp-common metrics
// middleware and exported on `/metrics`, and `/health` responds for probes.
//
// Note: successful tool calls (i.e. `mcp_calls_total{method="tools/call",success="true"}`)
// are not covered here because they require a reachable Argo CD server;
// they are covered by the e2e suite against the mock Argo CD stack instead.
func TestNewHTTPHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// the Argo CD server is unreachable at this address, so tool calls fail
	// fast during the test, without any network access.
	cl := argocd.NewClient("http://127.0.0.1:1", "irrelevant-token", false)
	srv := New(logger, cl, false)
	handler := NewHTTPHandler(srv, false)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	t.Run("health", func(t *testing.T) {
		// when
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/health", nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()

		// then
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		var body struct {
			Status string `json:"status"`
			Time   string `json:"time"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, "healthy", body.Status)
		_, err = time.Parse(time.RFC3339, body.Time)
		require.NoError(t, err, "time should be formatted as RFC3339")
	})

	t.Run("unknown path returns 404", func(t *testing.T) {
		// when
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/unknown", nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()

		// then
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("metrics", func(t *testing.T) {
		metricsURL := ts.URL + "/metrics"

		t.Run("metrics endpoint serves the default registry", func(t *testing.T) {
			// before any MCP traffic, the mcp_* metrics have no samples yet, but
			// the Go runtime metrics of the default registry prove that `/metrics`
			// is served by promhttp:
			families := getMetricFamilies(t, metricsURL)
			assert.Contains(t, families, "go_goroutines")
		})

		t.Run("mcp calls are recorded and exported", func(t *testing.T) {
			labels := map[string]string{
				"server":  serverName,
				"method":  "tools/list",
				"name":    "",
				"success": "true",
			}
			callsTotalBefore := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfBefore := getHistogramInfCount(t, metricsURL, labels)

			// when - listing tools goes through the metrics middleware
			session := newSession(t, ts.URL+"/mcp")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tools, err := session.ListTools(ctx, &mcp.ListToolsParams{})

			// then
			require.NoError(t, err, "should list tools successfully")
			assert.Len(t, tools.Tools, 2, "should have 2 tools")

			// also, check the metrics
			callsTotalAfter := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfAfter := getHistogramInfCount(t, metricsURL, labels)
			assert.Equal(t, callsTotalBefore+1, callsTotalAfter)
			assert.Equal(t, callsDurationInfBefore+1, callsDurationInfAfter)

			// the `initialize` call of the session is recorded, too, with an empty `name`
			initializeLabels := map[string]string{
				"server":  serverName,
				"method":  "initialize",
				"name":    "",
				"success": "true",
			}
			assert.GreaterOrEqual(t, getMCPCallsTotalValue(t, metricsURL, initializeLabels), int64(1))
		})

		t.Run("failed tool calls are recorded as success=false", func(t *testing.T) {
			labels := map[string]string{
				"server":  serverName,
				"method":  "tools/call",
				"name":    "argocd_list_unhealthy_applications",
				"success": "false",
			}
			callsTotalBefore := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfBefore := getHistogramInfCount(t, metricsURL, labels)

			// when - calling the tool fails because the Argo CD server is unreachable
			session := newSession(t, ts.URL+"/mcp")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "argocd_list_unhealthy_applications",
			})

			// then - should return an error result because Argo CD is unreachable
			require.NoError(t, err, "CallTool should not error at MCP protocol level")
			require.NotNil(t, result, "should have result")
			assert.True(t, result.IsError, "should indicate tool execution error")

			// also, check the metrics
			callsTotalAfter := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfAfter := getHistogramInfCount(t, metricsURL, labels)
			assert.Equal(t, callsTotalBefore+1, callsTotalAfter)
			assert.Equal(t, callsDurationInfBefore+1, callsDurationInfAfter)
		})

		t.Run("invalid tool arguments are recorded as success=false", func(t *testing.T) {
			labels := map[string]string{
				"server":  serverName,
				"method":  "tools/call",
				"name":    "argocd_list_unhealthy_application_resources",
				"success": "false",
			}
			callsTotalBefore := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfBefore := getHistogramInfCount(t, metricsURL, labels)

			// when - calling the tool with a `name` that violates its input
			// schema, so the call is rejected by the SDK before the Argo CD
			// client is ever used
			session := newSession(t, ts.URL+"/mcp")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "argocd_list_unhealthy_application_resources",
				Arguments: map[string]any{
					"name": 42, // not a string
				},
			})

			// then - should return an error result about the invalid arguments
			require.NoError(t, err, "CallTool should not error at MCP protocol level")
			require.NotNil(t, result, "should have result")
			assert.True(t, result.IsError, "should indicate tool execution error")

			// also, check the metrics
			callsTotalAfter := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfAfter := getHistogramInfCount(t, metricsURL, labels)
			assert.Equal(t, callsTotalBefore+1, callsTotalAfter)
			assert.Equal(t, callsDurationInfBefore+1, callsDurationInfAfter)
		})

		t.Run("unknown tool calls are recorded as success=false", func(t *testing.T) {
			labels := map[string]string{
				"server":  serverName,
				"method":  "tools/call",
				"name":    "some_unknown_tool",
				"success": "false",
			}
			callsTotalBefore := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfBefore := getHistogramInfCount(t, metricsURL, labels)

			// when - calling a tool that does not exist on the server: the SDK
			// responds with a JSON-RPC error and a nil CallToolResult, which is
			// the exact call shape that made the mcp-common metrics middleware
			// panic before nil results were checked - this subtest would fail
			// on the previous mcp-common pin
			session := newSession(t, ts.URL+"/mcp")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "some_unknown_tool",
			})

			// then - should return a protocol-level error, unlike the error
			// results of the subtests above
			require.Error(t, err, "CallTool should return a JSON-RPC error")
			assert.Contains(t, err.Error(), "unknown tool")
			assert.Nil(t, result)

			// also, check the metrics
			callsTotalAfter := getMCPCallsTotalValue(t, metricsURL, labels)
			callsDurationInfAfter := getHistogramInfCount(t, metricsURL, labels)
			assert.Equal(t, callsTotalBefore+1, callsTotalAfter)
			assert.Equal(t, callsDurationInfBefore+1, callsDurationInfAfter)
		})
	})
}

// newSession connects a new MCP client session to the server at the given endpoint.
func newSession(t *testing.T, endpoint string) *mcp.ClientSession {
	t.Helper()
	cl := mcp.NewClient(&mcp.Implementation{Name: "unit-test-client", Version: "1.0.0"}, nil)
	session, err := cl.Connect(context.Background(), &mcp.StreamableClientTransport{
		MaxRetries: 5,
		Endpoint:   endpoint,
	}, nil)
	require.NoError(t, err, "should connect to http server")
	t.Cleanup(func() {
		_ = session.Close()
	})
	return session
}

// getMetricFamilies scrapes and parses the metrics exposed on the given URL.
func getMetricFamilies(t *testing.T, metricsURL string) map[string]*dto.MetricFamily {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, metricsURL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	require.NoError(t, err)
	return families
}

// getMCPCallsTotalValue returns the value of the `mcp_calls_total` counter for
// the given labels, or 0 if no sample exists for these labels yet.
func getMCPCallsTotalValue(t *testing.T, metricsURL string, labels map[string]string) int64 {
	t.Helper()
	families := getMetricFamilies(t, metricsURL)
	f, ok := families["mcp_calls_total"]
	if !ok {
		return 0
	}
	for _, m := range f.GetMetric() {
		if hasLabels(m, labels) {
			return int64(m.GetCounter().GetValue())
		}
	}
	return 0
}

// getHistogramInfCount returns the cumulative count of the `+Inf` bucket of
// `mcp_call_duration_seconds` for the given labels, or 0 if no sample exists
// for these labels yet.
func getHistogramInfCount(t *testing.T, metricsURL string, labels map[string]string) int64 {
	t.Helper()
	families := getMetricFamilies(t, metricsURL)
	f, ok := families["mcp_call_duration_seconds"]
	if !ok {
		return 0
	}
	for _, m := range f.GetMetric() {
		if hasLabels(m, labels) {
			for _, b := range m.GetHistogram().GetBucket() {
				if math.IsInf(b.GetUpperBound(), 1) {
					return int64(b.GetCumulativeCount()) //nolint:gosec // uint64 -> int64: bucket counts are small values
				}
			}
		}
	}
	return 0
}

// hasLabels returns true when the given metric carries exactly the expected labels.
func hasLabels(m *dto.Metric, expected map[string]string) bool {
	if len(m.GetLabel()) != len(expected) {
		return false
	}
	actual := make(map[string]string, len(m.GetLabel()))
	for _, l := range m.GetLabel() {
		actual[l.GetName()] = l.GetValue()
	}
	for k, v := range expected {
		if actual[k] != v {
			return false
		}
	}
	return true
}
