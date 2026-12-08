package nearai

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/nearai/inference-sdk/go"
)

const (
	// signingAlgo selects the model key that requests are encrypted to and
	// that receipts are signed with.
	signingAlgo = sdk.Ed25519

	// fleetProviderType is what model metadata says for a model served by
	// NEAR's own TEE fleet. Any other provider is a third party behind the
	// Gateway, which has no model attestation to verify.
	fleetProviderType = "vllm"

	// evidenceTimeout bounds one evidence request to the Gateway. The whole
	// verification is bounded by attestationTimeout.
	evidenceTimeout = time.Minute
)

// acceptedTCBStatuses is the SDK's default list, spelled out so that what is
// accepted is visible here and can be tightened in one place.
func acceptedTCBStatuses() []string {
	return []string{"UpToDate", "OutOfDate", "TDRelaunchAdvised"}
}

// deploymentPolicy is where an image or OS-image policy for the Gateway and
// the model deployments plugs in. None is enforced yet, so it is nil and the
// SDK reports the provenance as "not_checked". A verifier that accepts
// everything must not be put here: the SDK would report "verified" for it.
var deploymentPolicy sdk.DeploymentVerifier

// verificationOptions is the compiled-in policy for Gateway and model reports.
// Quotes from a debug-enabled TD are rejected by the SDK without an option.
func verificationOptions() sdk.VerificationOptions {
	return sdk.VerificationOptions{
		Policy: sdk.AttestationPolicy{
			AcceptedTCBStatuses: acceptedTCBStatuses(),
			// Decides for model reports only: the SDK looks for no GPU
			// evidence in a Gateway report.
			RequireGPUEvidence: true,
		},
		DeploymentVerifier: deploymentPolicy,
	}
}

// attest runs one full verification of a model against the live Gateway and
// returns the session it established. Nothing of an earlier session is reused.
// A result the SDK returns together with an error is never used.
func attest(ctx context.Context, info ModelInfo) (*session, error) {
	base := newTransport()
	// The pinned transport is a clone with its own connections, so the
	// unpinned ones are done with once this returns.
	defer base.CloseIdleConnections()

	// The Gateway report is the one request made before the connection is
	// pinned, so it is made without the operator's key: the key goes only to
	// a Gateway whose TLS key its own report binds.
	anonymous, err := evidenceClient("", base)
	if err != nil {
		return nil, stepError("evidence client", err)
	}
	fetchedGateway, err := anonymous.FetchGatewayAttestation(ctx, sdk.FetchOptions{SigningAlgo: signingAlgo})
	if err != nil {
		return nil, stepError("gateway report", err)
	}
	gateway, err := sdk.VerifyGatewayAttestation(ctx, fetchedGateway.Attestation, fetchedGateway.ClientBinding, verificationOptions())
	if err != nil {
		return nil, stepError("gateway attestation", err)
	}
	// The SDK passes a Gateway report that binds no TLS key; without one there
	// is nothing to pin the connection to.
	if gateway.SPKIFingerprint == "" {
		return nil, errors.New("gateway report binds no TLS key")
	}

	pinned, err := sdk.NewPinnedTransport(base, gateway.SPKIFingerprint)
	if err != nil {
		return nil, stepError("pinned transport", err)
	}
	s, err := attestModel(ctx, info, pinned)
	if err != nil {
		pinned.CloseIdleConnections()
		return nil, err
	}
	s.details["gatewayTcbStatus"] = gateway.TCBStatus
	s.details["gatewayOsImageHash"] = gateway.Deployment.RuntimeMeasurements.OSImageHash
	return s, nil
}

// attestModel verifies every candidate the Gateway reports for the model, over
// the connection pinned to the Gateway's attested key, and picks the key that
// requests are encrypted to.
func attestModel(ctx context.Context, info ModelInfo, pinned *http.Transport) (*session, error) {
	api, err := evidenceClient(info.APIKey, pinned)
	if err != nil {
		return nil, stepError("evidence client", err)
	}

	// The gate comes before the model reports because it is one request,
	// while the reports cost a round of quote verifications. Its answer only
	// lets the verification go on: what it lets through still has to produce
	// model reports that verify.
	metadata, err := api.FetchModelMetadata(ctx, info.UpstreamModel)
	if err != nil {
		return nil, stepError("model metadata", err)
	}
	if metadata.ProviderType != fleetProviderType || !metadata.AttestationSupported {
		return nil, errors.New("model is not served by NEAR's attested TEE fleet")
	}

	fetched, err := api.FetchModelAttestations(ctx, info.UpstreamModel, sdk.FetchOptions{SigningAlgo: signingAlgo})
	if err != nil {
		return nil, stepError("model reports", err)
	}
	// The SDK returns an empty list without an error when the Gateway sends none.
	if len(fetched.Attestations) == 0 {
		return nil, errors.New("gateway returned no model attestation")
	}

	// Any of the candidates may serve a request, so one that does not verify
	// fails the whole session.
	models := make([]sdk.VerifiedAttestation, 0, len(fetched.Attestations))
	for _, report := range fetched.Attestations {
		verified, err := sdk.VerifyModelAttestation(ctx, report, fetched.ClientBinding, verificationOptions())
		if err != nil {
			return nil, stepError("model attestation", err)
		}
		models = append(models, verified)
	}

	// Same choice as the SDK's own client: the first verified report that has
	// the wanted algorithm and a public key.
	selected := slices.IndexFunc(models, func(a sdk.VerifiedAttestation) bool {
		return a.Signer.SigningAlgo == signingAlgo && a.SigningPublicKey != ""
	})
	if selected < 0 {
		return nil, errors.New("no verified model report carries a public key to encrypt to")
	}

	return &session{
		transport: pinned,
		key:       sdk.E2EEModelKey{SigningAlgo: signingAlgo, PublicKey: models[selected].SigningPublicKey},
		selected:  models[selected],
		models:    models,
		details: map[string]string{
			"modelCandidates": strconv.Itoa(len(models)),
			"modelTcbStatus":  distinct(models, func(a sdk.VerifiedAttestation) string { return a.TCBStatus }),
			"gpuEvidence":     distinct(models, func(a sdk.VerifiedAttestation) string { return a.GPUEvidence }),
			"deploymentProvenance": distinct(models, func(a sdk.VerifiedAttestation) string {
				return a.DeploymentProvenance
			}),
			"osImageHash": distinct(models, func(a sdk.VerifiedAttestation) string {
				return a.Deployment.RuntimeMeasurements.OSImageHash
			}),
		},
	}, nil
}

// distinct lists the different values a field takes across the verified
// reports, so a fleet that is not uniform shows as such.
func distinct(reports []sdk.VerifiedAttestation, field func(sdk.VerifiedAttestation) string) string {
	var values []string
	for _, report := range reports {
		if value := field(report); value != "" && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	slices.Sort(values)
	return strings.Join(values, ",")
}

// evidenceClient builds the SDK client for evidence and receipts on the given
// transport. An empty apiKey sends no Authorization header.
func evidenceClient(apiKey string, transport http.RoundTripper) (*sdk.AttestationClient, error) {
	return sdk.NewAttestationClient(sdk.ClientOptions{
		APIKey:     apiKey,
		BaseURL:    BaseURL,
		HTTPClient: &http.Client{Transport: transport, Timeout: evidenceTimeout},
	})
}

// newTransport returns a transport of its own that verifies certificates
// against the system roots. It is deliberately not derived from
// http.DefaultTransport, which anything else in the process could have changed.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
}
