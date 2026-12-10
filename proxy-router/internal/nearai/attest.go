package nearai

import (
	"context"
	"encoding/json"
	"errors"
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

// attest verifies NEAR for one model through a provider's routes. The provider
// is not trusted: the gateway key is compiled in, and the model hosts are asked
// inside OHTTP with a nonce of our own. A result the SDK returns together with
// an error is never used.
func attest(ctx context.Context, upstream string, keyConfig json.RawMessage, r nearrelay.Routes) (*verification, error) {
	config, err := acceptKeyConfig(keyConfig)
	if err != nil {
		return nil, stepError("gateway key config", err)
	}
	ohttp := func(route http.RoundTripper) (http.RoundTripper, error) {
		return sdk.NewOHTTPTransport(config, nearrelay.BaseURL, route, nil)
	}
	api, err := evidenceClient(ohttp, r.Anonymous)
	if err != nil {
		return nil, stepError("evidence client", err)
	}

	fetched, err := retryOnce(ctx, func() (sdk.FetchedModelAttestations, error) {
		return api.FetchModelAttestations(ctx, upstream, sdk.FetchOptions{SigningAlgo: signingAlgo})
	})
	if refusedByCatalogue(err) {
		return nil, stepError(errNoAttestedTEE.Error(), err)
	}
	if err != nil {
		return nil, stepError("model reports", err)
	}
	// The SDK returns an empty list without an error when NEAR sends none.
	if len(fetched.Attestations) == 0 {
		return nil, errNoAttestedTEE
	}

	// NVIDIA is asked directly, on a transport of its own that gives up soon
	// where NVIDIA cannot be reached.
	nvidia := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     10 * time.Second,
	}
	options := sdk.VerificationOptions{
		Policy: sdk.AttestationPolicy{AcceptedTCBStatuses: acceptedTCBStatuses(), RequireGPUEvidence: true},
		GPUVerifier: sdk.CreateGPUEvidenceVerifier(sdk.GPUVerifierOptions{
			HTTPClient: &http.Client{Transport: nvidia, Timeout: evidenceTimeout},
		}),
	}
	// Any of the hosts may serve a request, so one that does not verify fails
	// the whole verification.
	models := make([]sdk.VerifiedAttestation, 0, len(fetched.Attestations))
	for _, report := range fetched.Attestations {
		verified, err := retryOnce(ctx, func() (sdk.VerifiedAttestation, error) {
			return sdk.VerifyModelAttestation(ctx, report, fetched.ClientBinding, options)
		})
		if err != nil {
			return nil, stepError("model attestation", err)
		}
		if err := checkIdentity(verified.Report); err != nil {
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

// acceptKeyConfig returns the OHTTP key config in NEAR's ohttp_attestation
// object if a compiled gateway key signed it.
func acceptKeyConfig(keyConfig json.RawMessage) ([]byte, error) {
	var signed sdk.OHTTPAttestation
	if err := json.Unmarshal(keyConfig, &signed); err != nil {
		return nil, errors.New("the provider sent none")
	}
	if !slices.Contains(trusted().GatewayKeys, signed.SigningKey) {
		return nil, errors.New("signed by an unknown gateway key: NEAR may have changed it, which needs a new version of this app")
	}
	return sdk.VerifyOHTTPKeyConfig(signed, sdk.SigningIdentity{SigningAlgo: signingAlgo, SigningAddress: signed.SigningKey})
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
