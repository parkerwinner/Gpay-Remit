package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Gpay-Remit/gpay-remit/config"
	"github.com/Gpay-Remit/gpay-remit/utils"
	"github.com/gin-gonic/gin"
	"github.com/stellar/go/strkey"
	"github.com/stellar/go/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pausedCaller answers is_paused with the configured value and every other
// view with Option::None.
type pausedCaller struct{ paused bool }

func (p pausedCaller) CallView(_ context.Context, _, fn string) (xdr.ScVal, error) {
	if fn == "is_paused" {
		b := p.paused
		return xdr.ScVal{Type: xdr.ScValTypeScvBool, B: &b}, nil
	}
	return xdr.ScVal{Type: xdr.ScValTypeScvVoid}, nil
}

func contractHealthRequest(t *testing.T, cfg *config.Config, caller utils.ContractViewCaller) (*httptest.ResponseRecorder, utils.ContractHealthReport) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &HealthHandler{Cfg: cfg, Contracts: caller}
	router := gin.New()
	router.GET("/health/contracts", h.ContractHealth)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health/contracts", nil))
	var report utils.ContractHealthReport
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
	return w, report
}

func TestContractHealthReportsPausedAs503(t *testing.T) {
	hub := strkey.MustEncode(strkey.VersionByteContract, make([]byte, 32))
	w, report := contractHealthRequest(t, &config.Config{ContractID: hub}, pausedCaller{paused: true})

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, utils.ContractStatusPaused, report.Status)
	require.Len(t, report.Contracts, 1)
	assert.Equal(t, hub, report.Contracts[0].ContractID)
	assert.True(t, *report.Contracts[0].Paused)
}

func TestContractHealthUnpausedIs200(t *testing.T) {
	hub := strkey.MustEncode(strkey.VersionByteContract, make([]byte, 32))
	w, report := contractHealthRequest(t, &config.Config{ContractID: hub}, pausedCaller{paused: false})

	// Unpaused but with no admin/oracle/AML config: readable, so not a 503.
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, utils.ContractStatusDegraded, report.Status)
}

func TestContractHealthUnconfigured(t *testing.T) {
	w, report := contractHealthRequest(t, &config.Config{}, nil)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, utils.ContractStatusUnconfigured, report.Status)
}
