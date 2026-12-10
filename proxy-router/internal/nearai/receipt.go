package nearai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

const (
	// receiptKind is the only receipt accepted: one signed inside the model's
	// TEE. The Gateway can sign one too, and the SDK's own client takes it,
	// but it says nothing about which model produced the response.
	receiptKind = "provider_tee"

	// receiptUnavailable is the SDK's code for a receipt that is not published yet.
	receiptUnavailable = "api.completion_signature_unavailable"

	// receiptMalformed is the SDK's code for a receipt that was fetched but is
	// not one: an unknown kind, a missing text or signature, a bad signer.
	receiptMalformed = "api.invalid_response"

	// receiptTimeout bounds the whole check of one response, retries included.
	receiptTimeout = 20 * time.Second
)

// receiptRetryWaits are the pauses between attempts to fetch a receipt, which
// NEAR publishes shortly after the response has ended.
var receiptRetryWaits = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// receipt is what a completed exchange leaves behind to be checked: the bytes
// that went over the wire in both directions and the verification they went under.
type receipt struct {
	verification *verification
	completionID string
	request      []byte
	response     []byte
	unverifiable string // why there is nothing to check the receipt against, if so
}

// settle checks the receipt of the exchange. It returns an empty Reply if no
// completion arrived.
func (rt *roundTripper) settle(ctx context.Context) nearrelay.Reply {
	if rt.receipt == nil {
		return nearrelay.Reply{}
	}
	ctx, cancel := context.WithTimeout(ctx, receiptTimeout)
	defer cancel()

	r := rt.receipt()
	return nearrelay.Reply{ID: r.completionID, Receipt: rt.checkReceipt(ctx, r)}
}

// checkReceipt fetches the receipt of a response and verifies it. A receipt
// that cannot be fetched leaves the reply unverified; one that is wrong means
// that the reply did not come, as signed, from the verified model, so the
// verification is dropped as well.
func (rt *roundTripper) checkReceipt(ctx context.Context, r receipt) string {
	if r.unverifiable == "" && r.completionID == "" {
		r.unverifiable = "the response carries no completion id"
	}
	if r.unverifiable != "" {
		rt.c.log.Warnf("NEAR receipt missing for model %q: %s", rt.upstream, r.unverifiable)
		return nearrelay.ReceiptUnverified
	}

	signature, err := rt.fetchReceipt(ctx, r)
	var sdkErr *sdk.Error
	switch {
	case errors.As(err, &sdkErr) && sdkErr.Code == receiptMalformed:
		// NEAR answered with something that is not a receipt the model could
		// have signed: a wrong receipt, not a missing one.
		err = errors.New("receipt is malformed or of an unknown kind")
	case err != nil:
		// The cause under the SDK's code is left out: it quotes the request
		// URL, which holds the completion id.
		rt.c.log.Warnf("NEAR receipt missing for model %q: %s", rt.upstream, stepError("fetching it", err))
		return nearrelay.ReceiptUnverified
	default:
		err = verifyReceipt(r, signature)
	}
	if err != nil {
		rt.c.log.Errorf("NEAR receipt check failed for model %q: %s", rt.upstream, err)
		rt.c.drop(rt.upstream, r.verification)
		return nearrelay.ReceiptFailed
	}
	return nearrelay.ReceiptVerified
}

func (rt *roundTripper) fetchReceipt(ctx context.Context, r receipt) (sdk.CompletionSignature, error) {
	for attempt := 0; ; attempt++ {
		signature, err := rt.c.fetchSignature(ctx, r.verification, rt.routes.InSession, r.completionID)
		if err == nil || attempt == len(receiptRetryWaits) || !receiptRetryable(err) {
			return signature, err
		}
		select {
		case <-ctx.Done():
			return sdk.CompletionSignature{}, ctx.Err()
		case <-time.After(receiptRetryWaits[attempt]):
		}
	}
}

// receiptRetryable follows the SDK's own receipt logic: its retryable errors,
// plus the answer that says the receipt is not there yet.
func receiptRetryable(err error) bool {
	var sdkErr *sdk.Error
	return errors.As(err, &sdkErr) && (sdkErr.Retryable || sdkErr.Code == receiptUnavailable)
}

// verifyReceipt requires a model-signed receipt over the exact wire bytes of
// the request and the response, by the key the request was encrypted to.
// Another verified host could not have read the request, so its signature says
// nothing about this response. The SDK also checks the signing algorithm
// against that report's.
func verifyReceipt(r receipt, signature sdk.CompletionSignature) error {
	if signature.Kind != receiptKind {
		return errors.New("receipt is not signed by the model's TEE")
	}
	if err := sdk.VerifyModelResponse(r.request, r.response, signature, r.verification.selected); err != nil {
		return fmt.Errorf("receipt does not match the response: %w", err)
	}
	return nil
}

// fetchCompletionSignature asks NEAR for a receipt, inside OHTTP on the given
// route.
func fetchCompletionSignature(ctx context.Context, v *verification, route http.RoundTripper, completionID string) (sdk.CompletionSignature, error) {
	api, err := evidenceClient(v.ohttp, route)
	if err != nil {
		return sdk.CompletionSignature{}, err
	}
	return api.FetchCompletionSignature(ctx, completionID, signingAlgo)
}
