package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"conduit/internal/config"
	"conduit/internal/monitoring"
)

func TestHandleStatus(t *testing.T) {
	cfg := &config.Config{DataDir: t.TempDir()}
	tokens := monitoring.NewTokenWindowTracker()
	tokens.Record(100, 20, 0, 0)
	tokens.RecordError()
	gw := &Gateway{config: cfg, monitoring: &MonitoringService{
		GatewayMetrics: monitoring.NewGatewayMetrics(),
		TokenWindow:    tokens,
	}}

	rec := httptest.NewRecorder()
	gw.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	var resp StatusResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Equal(t, runtime.GOOS, resp.Host.OS)
	assert.GreaterOrEqual(t, resp.Host.CPUs, 1)
	assert.Positive(t, resp.Process.Goroutines)
	assert.NotEmpty(t, resp.Build.GoVersion)
	assert.EqualValues(t, 1, resp.Tokens.Hour.Errors)

	// One failed AI call in the hour is a warning, and a warning makes the
	// whole status degraded.
	var ai string
	for _, check := range resp.Checks {
		if check.Name == "ai" {
			ai = check.State + ": " + check.Detail
		}
	}
	assert.Equal(t, "warn: 1 AI call failed in the last hour", ai)
	assert.Equal(t, "degraded", resp.Status)
	if runtime.GOOS == "linux" {
		assert.NotZero(t, resp.Host.DiskTotalBytes, "the data directory's filesystem")
	}
}

func TestHandleStatusWithNothingWired(t *testing.T) {
	gw := &Gateway{config: &config.Config{}}
	rec := httptest.NewRecorder()
	gw.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var raw map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&raw))
	assert.Contains(t, raw, "checks", "checks is always an array, never absent")

	rec = httptest.NewRecorder()
	gw.handleStatus(rec, httptest.NewRequest(http.MethodPost, "/api/status", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}
