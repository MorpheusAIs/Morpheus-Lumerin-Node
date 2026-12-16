package nearai

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
)

const (
	// signingAlgo selects the model key that requests are encrypted to and
	// that receipts are signed with.
	signingAlgo = sdk.Ed25519

	// evidenceTimeout bounds one request for evidence, attestationTimeout one
	// whole verification: a quote and a GPU check per model host, each a
	// handful of calls to Intel and NVIDIA.
	evidenceTimeout    = time.Minute
	attestationTimeout = 3 * time.Minute

	// evidenceRetryWait is the pause before a failed step is repeated. NEAR
	// serves only a few anonymous reports at a time.
	evidenceRetryWait = time.Second
)

var errNoAttestedTEE = errors.New("NEAR serves no attested TEE for this model")

// acceptedTCBStatuses is the SDK's default list, spelled out so that what is
// accepted is visible here and can be tightened in one place.
func acceptedTCBStatuses() []string {
	return []string{"UpToDate", "OutOfDate", "TDRelaunchAdvised"}
}

// verificationOptions is what every report of NEAR must meet. The SDK looks for
// GPU evidence in model reports only.
func verificationOptions() sdk.VerificationOptions {
	return sdk.VerificationOptions{
		Policy:      sdk.AttestationPolicy{AcceptedTCBStatuses: acceptedTCBStatuses(), RequireGPUEvidence: true},
		GPUVerifier: sdk.CreateGPUEvidenceVerifier(sdk.GPUVerifierOptions{HTTPClient: directClient()}),
	}
}

// directClient is for the hosts that the consumer asks itself, not through a
// provider: NEAR's gateway and NVIDIA. It checks certificates against the
// system roots and gives up soon where a host cannot be reached.
func directClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     10 * time.Second,
		},
		Timeout: evidenceTimeout,
	}
}

// directAPI asks NEAR itself, not through a provider.
func directAPI() (*sdk.AttestationClient, error) {
	return sdk.NewAttestationClient(sdk.ClientOptions{BaseURL: nearrelay.BaseURL, HTTPClient: directClient()})
}

// verification is the outcome of one passed verification of a model. It is
// read-only once built, and holds for any provider that relays the model.
type verification struct {
	at time.Time

	// key is what requests are encrypted to, and selected the report of that
	// key. Only its holder can read a request, so only its receipt counts.
	key      sdk.E2EEModelKey
	selected sdk.VerifiedAttestation

	// ohttp wraps a provider's route, so that only NEAR's gateway can read
	// what goes through it.
	ohttp func(route http.RoundTripper) (http.RoundTripper, error)
}

// attestGateway fetches the report of NEAR's gateway directly, with a fresh
// nonce, and returns the OHTTP key config that the attested gateway key signed.
func attestGateway(ctx context.Context, api *sdk.AttestationClient, options sdk.VerificationOptions) ([]byte, error) {
	// The SDK asks for the TLS binding unless it is told not to.
	fetched, err := retryOnce(ctx, func() (sdk.FetchedGatewayAttestation, error) {
		return api.FetchGatewayAttestation(ctx, sdk.FetchOptions{SigningAlgo: signingAlgo})
	})
	if err != nil {
		return nil, gatewayError("gateway report", err)
	}
	return checkGateway(ctx, fetched, options)
}

// checkGateway returns the OHTTP key config of a fetched gateway report if the
// attested gateway key signed it. The report must bind the TLS key of the
// connection that served it, and the SDK compares the two. So only a holder of
// NEAR's TLS certificate, inside an attested TEE, can have sent it.
func checkGateway(ctx context.Context, fetched sdk.FetchedGatewayAttestation, options sdk.VerificationOptions) ([]byte, error) {
	gateway, err := retryOnce(ctx, func() (sdk.VerifiedAttestation, error) {
		return sdk.VerifyGatewayAttestation(ctx, fetched.Attestation, fetched.ClientBinding, options)
	})
	if err != nil {
		return nil, gatewayError("gateway attestation", err)
	}
	// FetchGatewayAttestation already refuses a report that binds no TLS key,
	// but VerifyGatewayAttestation passes one, so the refusal is kept here too:
	// without the binding nothing ties the gateway key to the connection.
	if gateway.SPKIFingerprint == "" {
		return nil, errors.New("gateway attestation: the report binds no TLS key")
	}
	if fetched.OHTTPAttestation == nil {
		return nil, errors.New("gateway key config: NEAR sent none")
	}
	config, err := sdk.VerifyOHTTPKeyConfig(*fetched.OHTTPAttestation, gateway.Signer)
	if err != nil {
		return nil, stepError("gateway key config", err)
	}
	return config, nil
}

// attest verifies NEAR for one model through a provider's routes. The provider
// is not trusted: the key config that wraps them comes from NEAR's gateway
// directly, and the model hosts are asked inside OHTTP with a nonce of our own.
// A result the SDK returns together with an error is never used.
func (c *Client) attest(ctx context.Context, upstream string, r nearrelay.Routes) (*verification, error) {
	config, err := c.gatewayKeyConfig(ctx)
	if err != nil {
		return nil, err
	}
	trusted, err := trustedHosts(ctx, upstream)
	if err != nil {
		return nil, err
	}
	ohttp := func(route http.RoundTripper) (http.RoundTripper, error) {
		return sdk.NewOHTTPTransport(config, nearrelay.BaseURL, route, nil)
	}
	api, err := evidenceClient(ohttp, r.Anonymous)
	if err != nil {
		return nil, stepError("evidence client", err)
	}
	fetched, err := modelReports(ctx, api, upstream)
	if err != nil {
		return nil, stepError("model reports", err)
	}

	// Any of the hosts may serve a request, so one that does not verify fails
	// the whole verification.
	options := verificationOptions()
	models := make([]sdk.VerifiedAttestation, 0, len(fetched.Attestations))
	for _, report := range fetched.Attestations {
		verified, err := retryOnce(ctx, func() (sdk.VerifiedAttestation, error) {
			return sdk.VerifyModelAttestation(ctx, report, fetched.ClientBinding, options)
		})
		if err != nil {
			return nil, stepError("model attestation", err)
		}
		if err := checkIdentity(verified.Report, trusted); err != nil {
			return nil, stepError("model identity", err)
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
	return &verification{
		key:      sdk.E2EEModelKey{SigningAlgo: signingAlgo, PublicKey: models[selected].SigningPublicKey},
		selected: models[selected],
		ohttp:    ohttp,
	}, nil
}

// modelReports fetches a fresh report of every host that serves the model.
func modelReports(ctx context.Context, api *sdk.AttestationClient, upstream string) (sdk.FetchedModelAttestations, error) {
	fetched, err := retryOnce(ctx, func() (sdk.FetchedModelAttestations, error) {
		return api.FetchModelAttestations(ctx, upstream, sdk.FetchOptions{SigningAlgo: signingAlgo})
	})
	if refusedByCatalogue(err) {
		return fetched, fmt.Errorf("%w: %w", errNoAttestedTEE, err)
	}
	if err != nil {
		return fetched, err
	}
	// The SDK returns an empty list without an error when NEAR sends none.
	if len(fetched.Attestations) == 0 {
		return fetched, errNoAttestedTEE
	}
	return fetched, nil
}

// evidenceClient builds the SDK client for evidence and receipts, inside OHTTP
// on the given route.
func evidenceClient(ohttp func(http.RoundTripper) (http.RoundTripper, error), route http.RoundTripper) (*sdk.AttestationClient, error) {
	transport, err := ohttp(route)
	if err != nil {
		return nil, err
	}
	return sdk.NewAttestationClient(sdk.ClientOptions{
		BaseURL:    nearrelay.BaseURL,
		HTTPClient: &http.Client{Transport: transport, Timeout: evidenceTimeout},
	})
}

// retryOnce repeats a step once if the SDK says that may help.
func retryOnce[T any](ctx context.Context, step func() (T, error)) (T, error) {
	result, err := step()
	var sdkErr *sdk.Error
	if !errors.As(err, &sdkErr) || !sdkErr.Retryable {
		return result, err
	}
	select {
	case <-ctx.Done():
		return result, err
	case <-time.After(evidenceRetryWait):
	}
	return step()
}

// refusedByCatalogue is true when NEAR has no reports of the model to give. It
// answers 400 for a name it does not know and 503 for a model that a third
// party serves.
func refusedByCatalogue(err error) bool {
	var sdkErr *sdk.Error
	return errors.As(err, &sdkErr) && sdkErr.Code == "api.http_status" && sdkErr.Details["status"] != http.StatusTooManyRequests
}
