package utils

import (
	"context"
	"sync"
	"time"

	"github.com/Gpay-Remit/gpay-remit/metrics"
)

// Contract health statuses reported by CheckContracts (#513).
const (
	ContractStatusHealthy      = "healthy"
	ContractStatusDegraded     = "degraded"
	ContractStatusPaused       = "paused"
	ContractStatusUnreachable  = "unreachable"
	ContractStatusUnconfigured = "unconfigured"
)

// ContractTarget names one deployed contract and the read-only functions that
// describe its state, keyed by the field they fill in the report.
type ContractTarget struct {
	Name       string
	ContractID string
	Views      map[string]string
}

// Field names a view can fill. "paused" is required: a contract whose pause
// state cannot be read is reported unreachable.
const (
	viewPaused       = "paused"
	viewVersion      = "version"
	viewAdmin        = "admin"
	viewOracleConfig = "oracle_config"
	viewAMLConfig    = "aml_config"
	viewKYCEnabled   = "kyc_enabled"
	viewKYCConfig    = "kyc_config"
)

// DefaultContractTargets returns the remittance hub (CONTRACT_ID) and payment
// escrow (ESCROW_CONTRACT_ID) with the views each one exposes. A contract whose
// ID is empty is left out.
func DefaultContractTargets(hubID, escrowID string) []ContractTarget {
	var targets []ContractTarget
	if hubID != "" {
		targets = append(targets, ContractTarget{
			Name:       "remittance_hub",
			ContractID: hubID,
			Views: map[string]string{
				viewPaused:       "is_paused",
				viewVersion:      "version",
				viewAdmin:        "get_admin",
				viewOracleConfig: "get_oracle_config",
				viewAMLConfig:    "get_aml_config",
			},
		})
	}
	if escrowID != "" {
		targets = append(targets, ContractTarget{
			Name:       "payment_escrow",
			ContractID: escrowID,
			Views: map[string]string{
				viewPaused:     "is_paused",
				viewAdmin:      "get_admin",
				viewKYCEnabled: "is_kyc_enabled",
				viewKYCConfig:  "get_kyc_config",
			},
		})
	}
	return targets
}

// KYCState is the escrow's KYC enforcement switch and its configuration.
type KYCState struct {
	Enabled *bool       `json:"enabled,omitempty"`
	Config  interface{} `json:"config,omitempty"`
}

// ContractState is the health report for one contract.
type ContractState struct {
	Name         string            `json:"name"`
	ContractID   string            `json:"contract_id"`
	Status       string            `json:"status"`
	Paused       *bool             `json:"paused,omitempty"`
	Version      interface{}       `json:"version,omitempty"`
	Admin        interface{}       `json:"admin,omitempty"`
	OracleConfig interface{}       `json:"oracle_config,omitempty"`
	AMLConfig    interface{}       `json:"aml_config,omitempty"`
	KYC          *KYCState         `json:"kyc,omitempty"`
	Warnings     []string          `json:"warnings,omitempty"`
	Errors       map[string]string `json:"errors,omitempty"`
	Latency      string            `json:"latency"`
}

// ContractHealthReport is the body of GET /health/contracts.
type ContractHealthReport struct {
	Status    string          `json:"status"`
	Timestamp string          `json:"timestamp"`
	Contracts []ContractState `json:"contracts"`
}

// CheckContracts reads every target's state concurrently and records the
// result in the contract_up and contract_paused gauges.
func CheckContracts(ctx context.Context, caller ContractViewCaller, targets []ContractTarget) ContractHealthReport {
	report := ContractHealthReport{
		Status:    ContractStatusHealthy,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Contracts: make([]ContractState, len(targets)),
	}
	if len(targets) == 0 {
		report.Status = ContractStatusUnconfigured
		return report
	}

	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(i int, t ContractTarget) {
			defer wg.Done()
			report.Contracts[i] = checkContract(ctx, caller, t)
		}(i, t)
	}
	wg.Wait()

	for _, c := range report.Contracts {
		recordContractMetrics(c)
		report.Status = worseContractStatus(report.Status, c.Status)
	}
	return report
}

func checkContract(ctx context.Context, caller ContractViewCaller, t ContractTarget) ContractState {
	start := time.Now()
	state := ContractState{Name: t.Name, ContractID: t.ContractID}

	type result struct {
		field string
		value interface{}
		err   error
	}
	results := make(chan result, len(t.Views))
	for field, fn := range t.Views {
		go func(field, fn string) {
			v, err := caller.CallView(ctx, t.ContractID, fn)
			if err != nil {
				results <- result{field: field, err: err}
				return
			}
			results <- result{field: field, value: ScValToNative(v)}
		}(field, fn)
	}

	for range t.Views {
		r := <-results
		if r.err != nil {
			if state.Errors == nil {
				state.Errors = map[string]string{}
			}
			state.Errors[r.field] = r.err.Error()
			continue
		}
		switch r.field {
		case viewPaused:
			if b, ok := r.value.(bool); ok {
				state.Paused = &b
			}
		case viewVersion:
			state.Version = r.value
		case viewAdmin:
			state.Admin = r.value
		case viewOracleConfig:
			state.OracleConfig = r.value
		case viewAMLConfig:
			state.AMLConfig = r.value
		case viewKYCEnabled:
			if b, ok := r.value.(bool); ok {
				state.kyc().Enabled = &b
			}
		case viewKYCConfig:
			state.kyc().Config = r.value
		}
	}
	state.Latency = time.Since(start).String()

	// An Option::None from a getter decodes to nil: the call worked but the
	// contract was never configured, which an operator needs to know about.
	if _, wanted := t.Views[viewAdmin]; wanted && state.Errors[viewAdmin] == "" && state.Admin == nil {
		state.Warnings = append(state.Warnings, "admin not set: contract is not initialized")
	}
	if _, wanted := t.Views[viewOracleConfig]; wanted && state.Errors[viewOracleConfig] == "" && state.OracleConfig == nil {
		state.Warnings = append(state.Warnings, "oracle not configured")
	}
	if _, wanted := t.Views[viewAMLConfig]; wanted && state.Errors[viewAMLConfig] == "" && state.AMLConfig == nil {
		state.Warnings = append(state.Warnings, "AML screening not configured")
	}
	if state.KYC != nil && state.KYC.Enabled != nil && *state.KYC.Enabled && state.KYC.Config == nil && state.Errors[viewKYCConfig] == "" {
		state.Warnings = append(state.Warnings, "KYC enabled but no KYC config stored")
	}

	switch {
	case state.Paused == nil:
		state.Status = ContractStatusUnreachable
	case *state.Paused:
		state.Status = ContractStatusPaused
	case len(state.Errors) > 0 || len(state.Warnings) > 0:
		state.Status = ContractStatusDegraded
	default:
		state.Status = ContractStatusHealthy
	}
	return state
}

func (s *ContractState) kyc() *KYCState {
	if s.KYC == nil {
		s.KYC = &KYCState{}
	}
	return s.KYC
}

var contractStatusRank = map[string]int{
	ContractStatusHealthy:     0,
	ContractStatusDegraded:    1,
	ContractStatusPaused:      2,
	ContractStatusUnreachable: 3,
}

func worseContractStatus(a, b string) string {
	if contractStatusRank[b] > contractStatusRank[a] {
		return b
	}
	return a
}

func recordContractMetrics(c ContractState) {
	if c.Paused == nil {
		metrics.ContractUp.WithLabelValues(c.Name).Set(0)
		return
	}
	metrics.ContractUp.WithLabelValues(c.Name).Set(1)
	if *c.Paused {
		metrics.ContractPaused.WithLabelValues(c.Name).Set(1)
	} else {
		metrics.ContractPaused.WithLabelValues(c.Name).Set(0)
	}
}

// StartContractMonitor checks the contracts every interval (60s by default) so
// gpay_remit_contract_paused stays current between /health/contracts calls and
// the ContractPaused alert can fire without anyone polling the endpoint.
func StartContractMonitor(ctx context.Context, caller ContractViewCaller, targets []ContractTarget, interval time.Duration) {
	if len(targets) == 0 {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	probe := func() {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		CheckContracts(pctx, caller, targets)
	}
	go func() {
		probe()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				probe()
			}
		}
	}()
}
