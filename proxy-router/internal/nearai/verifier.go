// Package nearai makes NEAR AI Cloud a verified model backend: it attests the
// Gateway and the model's TEE fleet, encrypts chat content to an attested
// model key and checks a model-signed receipt for every response.
//
// It is the only package that imports the NEAR SDK. It is wired in cmd only,
// so the SDK stays out of everything the mobile build links.
package nearai

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	sdk "github.com/nearai/inference-sdk/go"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

// Everything here is compiled in on purpose: a host, a URL or a lifetime of
// this scheme is part of what is trusted, so no environment variable or config
// field may reach it.
const (
	SchemeName         = "near"
	GatewayHost        = "cloud-api.near.ai"
	BaseURL            = "https://cloud-api.near.ai/v1"
	ChatCompletionsURL = BaseURL + "/chat/completions"

	// AttestationTTL is how long a verified session is reused before the
	// Gateway and the model are verified again.
	AttestationTTL = time.Hour

	// MaxCapturedBody caps the wire bytes kept, per request and per response,
	// until the receipt for them has been checked.
	MaxCapturedBody = 32 << 20

	attestationReportURL = BaseURL + "/attestation/report"
)

// ModelInfo is what the verifier needs to know about a configured model.
type ModelInfo struct {
	UpstreamModel string // models-config modelName: the canonical NEAR model id
	APIURL        string
	APIKey        string
}

// ModelResolver looks a model up by its on-chain id (hex). ok=false if not configured.
type ModelResolver func(modelID string) (ModelInfo, bool)

// Options configures a Verifier. Log and Models are required.
type Options struct {
	Log          lib.ILogger
	Models       ModelResolver
	OnTeeFailure func(modelID string) // may be nil; called when a receipt check fails
}

// Verifier is the NEAR AI Cloud scheme of attestation.BackendDispatcher. It
// holds one attestation session per model and hands the adapter the only HTTP
// client that may reach a NEAR backend.
type Verifier struct {
	log    lib.ILogger
	models ModelResolver

	// build and fetchSignature are the two places where the verifier reaches
	// the network. They are fields so that tests can stand in for NEAR.
	build          func(ctx context.Context, info ModelInfo) (*session, error)
	fetchSignature func(ctx context.Context, s *session, apiKey string, completionID string) (sdk.CompletionSignature, error)

	mu           sync.Mutex
	states       map[string]*modelState
	onTeeFailure func(modelID string)
}

var (
	_ attestation.BackendScheme         = (*Verifier)(nil)
	_ attestation.EndpointMatcher       = (*Verifier)(nil)
	_ attestation.BackendClientProvider = (*Verifier)(nil)
	_ attestation.ChatOnlyScheme        = (*Verifier)(nil)
)

// NewVerifier builds the scheme without touching the network: a model is
// verified when it is first asked for.
func NewVerifier(o Options) *Verifier {
	return &Verifier{
		log:            o.Log,
		models:         o.Models,
		build:          attest,
		fetchSignature: fetchCompletionSignature,
		states:         make(map[string]*modelState),
		onTeeFailure:   o.OnTeeFailure,
	}
}

// SetTeeFailureReporter sets who is told when a receipt check fails. It exists
// next to Options.OnTeeFailure because the health checker that receives the
// report is built after the verifier.
func (v *Verifier) SetTeeFailureReporter(f func(modelID string)) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.onTeeFailure = f
}

func (v *Verifier) Name() string {
	return SchemeName
}

// ChatOnly is true because only chat completions can be encrypted to the
// model key; any other request would reach NEAR in the clear.
func (v *Verifier) ChatOnly() bool {
	return true
}

// HandlesEndpoint claims a backend by its host alone. The on-chain "tee" tag
// plays no part: the P-Node reads it through the operator's own RPC, so it
// cannot be what decides whether a backend gets verified.
func (v *Verifier) HandlesEndpoint(apiURL string) bool {
	return attestation.EndpointMatchesHost(apiURL, GatewayHost)
}

// FastVerifyBackend returns nil while the model has a passed session younger
// than AttestationTTL, and otherwise verifies the backend before it returns.
func (v *Verifier) FastVerifyBackend(ctx context.Context, modelID string) error {
	_, err := v.ensure(ctx, modelID, false)
	return err
}

// ReattestBackend verifies the backend anew whatever the current session is.
// The endpoint argument is not used: the model's current configuration is read
// from the resolver, which also knows the upstream model name.
func (v *Verifier) ReattestBackend(ctx context.Context, modelID string, _ string) error {
	_, err := v.ensure(ctx, modelID, true)
	return err
}

func (v *Verifier) GetStatus(modelID string) *attestation.BackendAttestationSnapshot {
	v.mu.Lock()
	defer v.mu.Unlock()

	st := v.states[modelID]
	if st == nil {
		return nil
	}
	return st.snapshot(modelID)
}

func (v *Verifier) GetAllStatuses() map[string]*attestation.BackendAttestationSnapshot {
	v.mu.Lock()
	defer v.mu.Unlock()

	result := make(map[string]*attestation.BackendAttestationSnapshot, len(v.states))
	for modelID, st := range v.states {
		if snapshot := st.snapshot(modelID); snapshot != nil {
			result[modelID] = snapshot
		}
	}
	return result
}

// Forget drops everything known about the model. The dispatcher calls it for
// every model that another scheme owns, so it has to stay cheap.
func (v *Verifier) Forget(modelID string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	st := v.states[modelID]
	if st == nil {
		return
	}
	if st.session != nil {
		st.session.release()
	}
	delete(v.states, modelID)
}

// BackendHTTPClient returns the client the adapter must use for the model. It
// has no Timeout, which would cut a stream short (the request context bounds
// the call), and follows no redirect, so the adapter's plaintext body is never
// sent again toward another URL.
func (v *Verifier) BackendHTTPClient(modelID string, apiURL string) (*http.Client, error) {
	if !v.HandlesEndpoint(apiURL) {
		return nil, fmt.Errorf("nearai: backend of model %s is not on %s", modelID, GatewayHost)
	}
	return &http.Client{
		Transport: &roundTripper{v: v, modelID: modelID},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// resolve returns the model's current configuration, or an error when the
// model is not, or is no longer, a NEAR backend.
func (v *Verifier) resolve(modelID string) (ModelInfo, error) {
	info, ok := v.models(modelID)
	if !ok {
		return ModelInfo{}, fmt.Errorf("nearai: model %s is not configured", modelID)
	}
	if !v.HandlesEndpoint(info.APIURL) {
		return ModelInfo{}, fmt.Errorf("nearai: backend of model %s is not on %s", modelID, GatewayHost)
	}
	// The scheme claims every URL on the Gateway's host, but only this one is
	// served. Failing here keeps a misspelled apiUrl from showing as attested
	// while every request to it is refused.
	if info.APIURL != ChatCompletionsURL {
		return ModelInfo{}, fmt.Errorf("nearai: apiUrl of model %s must be exactly %s", modelID, ChatCompletionsURL)
	}
	if info.UpstreamModel == "" {
		return ModelInfo{}, fmt.Errorf("nearai: model %s has no upstream model name", modelID)
	}
	return info, nil
}

// modelState is what the verifier remembers about one model.
type modelState struct {
	session *session      // nil until a verification passed, and again once one failed
	pending *pendingBuild // the verification in flight, if any

	// The outcome of the last verification or receipt check. status is empty
	// until there is one.
	status        attestation.BackendAttestationStatus
	checkedAt     time.Time
	failure       string
	upstreamModel string
	details       map[string]string // what the last passed verification established

	receiptsVerified uint64
	receiptsMissing  uint64
}

func (st *modelState) passed(s *session) {
	st.status = attestation.StatusPassed
	st.checkedAt = s.verifiedAt
	st.failure = ""
	st.upstreamModel = s.upstreamModel
	st.details = s.details
}

func (st *modelState) failed(reason string) {
	st.status = attestation.StatusFailed
	st.checkedAt = time.Now()
	st.failure = reason
	st.details = nil
}

// snapshot builds a fresh copy on every call, so a reader can keep or change
// what it was handed. It never carries the API key.
func (st *modelState) snapshot(modelID string) *attestation.BackendAttestationSnapshot {
	if st.status == "" {
		return nil
	}

	details := maps.Clone(st.details)
	if details == nil {
		details = make(map[string]string)
	}
	details["upstreamModel"] = st.upstreamModel
	details["signingAlgo"] = string(signingAlgo)
	details["receiptsVerified"] = strconv.FormatUint(st.receiptsVerified, 10)
	details["receiptsMissing"] = strconv.FormatUint(st.receiptsMissing, 10)

	return &attestation.BackendAttestationSnapshot{
		ModelID:        modelID,
		Scheme:         SchemeName,
		AttestationURL: attestationReportURL,
		TEEType:        attestation.TEETypeTDX,
		VerifiedAt:     st.checkedAt,
		Status:         st.status,
		Error:          st.failure,
		Details:        details,
	}
}
