package utils

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Gpay-Remit/gpay-remit/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stellar/go/strkey"
	"github.com/stellar/go/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	testHubID    = strkey.MustEncode(strkey.VersionByteContract, make([]byte, 32))
	testEscrowID = strkey.MustEncode(strkey.VersionByteContract, append(make([]byte, 31), 1))
	testAdmin    = "GBRPYHIL2CI3FNQ4BXLFMNDLFJUNPU2HY3ZMFSHONUCEOASW7QC7OX2H"
)

// fakeCaller returns canned results per contract and function.
type fakeCaller struct {
	mu      sync.Mutex
	results map[string]xdr.ScVal
	errs    map[string]error
	calls   []string
}

func (f *fakeCaller) CallView(_ context.Context, contractID, fn string) (xdr.ScVal, error) {
	key := contractID + "/" + fn
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.mu.Unlock()
	if err, ok := f.errs[key]; ok {
		return xdr.ScVal{}, err
	}
	if v, ok := f.results[key]; ok {
		return v, nil
	}
	return xdr.ScVal{Type: xdr.ScValTypeScvVoid}, nil
}

func scBool(b bool) xdr.ScVal { return xdr.ScVal{Type: xdr.ScValTypeScvBool, B: &b} }

func scU32(n uint32) xdr.ScVal {
	v := xdr.Uint32(n)
	return xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &v}
}

func scAddr(t *testing.T, g string) xdr.ScVal {
	t.Helper()
	var id xdr.AccountId
	require.NoError(t, id.SetAddress(g))
	addr := xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeAccount, AccountId: &id}
	return xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: &addr}
}

func scStruct(fields map[string]xdr.ScVal) xdr.ScVal {
	m := xdr.ScMap{}
	for k, v := range fields {
		sym := xdr.ScSymbol(k)
		m = append(m, xdr.ScMapEntry{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sym}, Val: v})
	}
	mp := &m
	return xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mp}
}

func healthyCaller(t *testing.T) *fakeCaller {
	return &fakeCaller{results: map[string]xdr.ScVal{
		testHubID + "/is_paused":         scBool(false),
		testHubID + "/version":           scU32(3),
		testHubID + "/get_admin":         scAddr(t, testAdmin),
		testHubID + "/get_oracle_config": scStruct(map[string]xdr.ScVal{"admin": scAddr(t, testAdmin), "max_staleness": scU32(300)}),
		testHubID + "/get_aml_config":    scStruct(map[string]xdr.ScVal{"enabled": scBool(true), "risk_threshold": scU32(70)}),
		testEscrowID + "/is_paused":      scBool(false),
		testEscrowID + "/get_admin":      scAddr(t, testAdmin),
		testEscrowID + "/is_kyc_enabled": scBool(true),
		testEscrowID + "/get_kyc_config": scStruct(map[string]xdr.ScVal{"use_oracle": scBool(false)}),
	}}
}

func TestCheckContractsHealthy(t *testing.T) {
	report := CheckContracts(context.Background(), healthyCaller(t), DefaultContractTargets(testHubID, testEscrowID))

	assert.Equal(t, ContractStatusHealthy, report.Status)
	require.Len(t, report.Contracts, 2)

	hub := report.Contracts[0]
	assert.Equal(t, "remittance_hub", hub.Name)
	assert.Equal(t, ContractStatusHealthy, hub.Status)
	require.NotNil(t, hub.Paused)
	assert.False(t, *hub.Paused)
	assert.Equal(t, testAdmin, hub.Admin)
	assert.Equal(t, uint32(3), hub.Version)
	assert.Equal(t, uint32(70), hub.AMLConfig.(map[string]interface{})["risk_threshold"])
	assert.Empty(t, hub.Errors)
	assert.Empty(t, hub.Warnings)

	escrow := report.Contracts[1]
	assert.Equal(t, ContractStatusHealthy, escrow.Status)
	require.NotNil(t, escrow.KYC)
	assert.True(t, *escrow.KYC.Enabled)
	assert.Equal(t, false, escrow.KYC.Config.(map[string]interface{})["use_oracle"])

	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.ContractUp.WithLabelValues("remittance_hub")))
	assert.Equal(t, 0.0, testutil.ToFloat64(metrics.ContractPaused.WithLabelValues("remittance_hub")))
}

func TestCheckContractsPaused(t *testing.T) {
	caller := healthyCaller(t)
	caller.results[testEscrowID+"/is_paused"] = scBool(true)

	report := CheckContracts(context.Background(), caller, DefaultContractTargets(testHubID, testEscrowID))

	assert.Equal(t, ContractStatusPaused, report.Status)
	assert.Equal(t, ContractStatusHealthy, report.Contracts[0].Status)
	assert.Equal(t, ContractStatusPaused, report.Contracts[1].Status)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.ContractPaused.WithLabelValues("payment_escrow")))
}

func TestCheckContractsUnreachableWhenPauseStateUnreadable(t *testing.T) {
	caller := healthyCaller(t)
	caller.errs = map[string]error{testHubID + "/is_paused": errors.New("connection refused")}

	report := CheckContracts(context.Background(), caller, DefaultContractTargets(testHubID, ""))

	assert.Equal(t, ContractStatusUnreachable, report.Status)
	assert.Nil(t, report.Contracts[0].Paused)
	assert.Equal(t, "connection refused", report.Contracts[0].Errors["paused"])
	assert.Equal(t, 0.0, testutil.ToFloat64(metrics.ContractUp.WithLabelValues("remittance_hub")))
}

func TestCheckContractsDegradedOnMissingConfig(t *testing.T) {
	caller := healthyCaller(t)
	delete(caller.results, testHubID+"/get_oracle_config") // Option::None
	caller.errs = map[string]error{testHubID + "/get_aml_config": errors.New("function not found")}

	report := CheckContracts(context.Background(), caller, DefaultContractTargets(testHubID, ""))

	hub := report.Contracts[0]
	assert.Equal(t, ContractStatusDegraded, report.Status)
	assert.Equal(t, ContractStatusDegraded, hub.Status)
	assert.Contains(t, hub.Warnings, "oracle not configured")
	assert.NotContains(t, hub.Warnings, "AML screening not configured", "a failed read is an error, not a missing config")
	assert.Equal(t, "function not found", hub.Errors["aml_config"])
}

func TestCheckContractsUninitializedAdminWarns(t *testing.T) {
	caller := healthyCaller(t)
	delete(caller.results, testEscrowID+"/get_admin")
	delete(caller.results, testEscrowID+"/get_kyc_config")

	report := CheckContracts(context.Background(), caller, DefaultContractTargets("", testEscrowID))

	escrow := report.Contracts[0]
	assert.Equal(t, ContractStatusDegraded, escrow.Status)
	assert.Contains(t, escrow.Warnings, "admin not set: contract is not initialized")
	assert.Contains(t, escrow.Warnings, "KYC enabled but no KYC config stored")
}

func TestCheckContractsUnconfigured(t *testing.T) {
	report := CheckContracts(context.Background(), nil, DefaultContractTargets("", ""))
	assert.Equal(t, ContractStatusUnconfigured, report.Status)
	assert.Empty(t, report.Contracts)
}

func TestBuildViewCallEnvelopeInvokesFunction(t *testing.T) {
	envelope, err := BuildViewCallEnvelope(testHubID, "is_paused", "Test SDF Network ; September 2015")
	require.NoError(t, err)

	var env xdr.TransactionEnvelope
	require.NoError(t, xdr.SafeUnmarshalBase64(envelope, &env))
	ops := env.Operations()
	require.Len(t, ops, 1)
	invoke := ops[0].Body.MustInvokeHostFunctionOp().HostFunction.MustInvokeContract()
	assert.Equal(t, xdr.ScSymbol("is_paused"), invoke.FunctionName)
	addr, err := invoke.ContractAddress.String()
	require.NoError(t, err)
	assert.Equal(t, testHubID, addr)
	assert.Empty(t, invoke.Args)
}

func TestBuildViewCallEnvelopeRejectsBadContractID(t *testing.T) {
	_, err := BuildViewCallEnvelope("GNOTACONTRACT", "is_paused", "")
	assert.Error(t, err)
}

func TestSorobanContractReaderCallView(t *testing.T) {
	result, err := xdr.MarshalBase64(scBool(true))
	require.NoError(t, err)

	var gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method string            `json:"method"`
			Params map[string]string `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		gotMethod = req.Method
		if req.Params["transaction"] == "" {
			http.Error(w, "missing transaction", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"latestLedger":10,"results":[{"auth":[],"xdr":"` + result + `"}]}}`))
	}))
	defer srv.Close()

	v, err := NewSorobanContractReader(srv.URL, "Test SDF Network ; September 2015").CallView(context.Background(), testHubID, "is_paused")
	require.NoError(t, err)
	assert.Equal(t, "simulateTransaction", gotMethod)
	assert.Equal(t, true, ScValToNative(v))
}

func TestSorobanContractReaderReportsSimulationError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"latestLedger":10,"error":"HostError: Error(Storage, MissingValue)\nEvent log (newest first):\n   0: ..."}}`))
	}))
	defer srv.Close()

	_, err := NewSorobanContractReader(srv.URL, "").CallView(context.Background(), testHubID, "get_kyc_config")
	require.Error(t, err)
	assert.Equal(t, "get_kyc_config failed: HostError: Error(Storage, MissingValue)", err.Error())
	assert.False(t, strings.Contains(err.Error(), "Event log"), "diagnostic dump is trimmed")
}

func TestSorobanContractReaderUnconfigured(t *testing.T) {
	_, err := NewSorobanContractReader("", "").CallView(context.Background(), testHubID, "is_paused")
	assert.EqualError(t, err, "soroban rpc url not configured")
}

func TestScValToNativeI128(t *testing.T) {
	v := xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi: -1, Lo: xdr.Uint64(^uint64(0) - 41)}}
	assert.Equal(t, "-42", ScValToNative(v))

	big := xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi: 1, Lo: 0}}
	assert.Equal(t, "18446744073709551616", ScValToNative(big))
}

func TestScValToNativeVecAndVoid(t *testing.T) {
	sym := xdr.ScSymbol("Active")
	vec := xdr.ScVec{{Type: xdr.ScValTypeScvSymbol, Sym: &sym}}
	pv := &vec
	assert.Equal(t, []interface{}{"Active"}, ScValToNative(xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &pv}))
	assert.Nil(t, ScValToNative(xdr.ScVal{Type: xdr.ScValTypeScvVoid}))
}

func TestScValToNativeZeroValueDoesNotPanic(t *testing.T) {
	assert.Nil(t, ScValToNative(xdr.ScVal{}))
}
