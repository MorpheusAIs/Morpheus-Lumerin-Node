package nearai

import (
	"context"
	"errors"
	"fmt"
	"time"

	sdk "github.com/nearai/inference-sdk/go"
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
	receiptTimeout = time.Minute
)

// receiptRetryWaits are the pauses between attempts to fetch a receipt, which
// the Gateway publishes shortly after the response has ended.
var receiptRetryWaits = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

// receipt is what a completed exchange leaves behind to be checked: the bytes
// that went over the wire in both directions and the session they went under.
type receipt struct {
	modelID      string
	session      *session
	apiKey       string
	completionID string
	request      []byte
	response     []byte
}

// settle is called once for every exchange that returned a completion. It
// starts the receipt check on its own, bounded context, so that the check
// never holds a response back, or counts the receipt as missing when there is
// nothing to check it against. unverifiable says why, if the caller knows.
func (v *Verifier) settle(r receipt, unverifiable string) {
	switch {
	case unverifiable != "":
	case r.completionID == "":
		unverifiable = "the response carries no completion id"
	case len(r.request) > MaxCapturedBody:
		unverifiable = "the request is larger than a receipt can cover"
	}
	if unverifiable != "" {
		v.receiptMissing(r.modelID, unverifiable)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), receiptTimeout)
		defer cancel()
		v.checkReceipt(ctx, r)
	}()
}

// checkReceipt fetches the receipt of a response and verifies it. A receipt
// that cannot be fetched is counted; one that is wrong fails the model.
func (v *Verifier) checkReceipt(ctx context.Context, r receipt) {
	signature, err := v.fetchReceipt(ctx, r)
	var sdkErr *sdk.Error
	switch {
	case errors.As(err, &sdkErr) && sdkErr.Code == receiptMalformed:
		// The Gateway answered with something that is not a receipt the
		// model could have signed: a wrong receipt, not a missing one.
		v.receiptFailed(r.modelID, "receipt is malformed or of an unknown kind")
		return
	case err != nil:
		// The cause under the SDK's code is left out: it quotes the request
		// URL, which holds the completion id.
		v.receiptMissing(r.modelID, stepError("fetching it", err).Error())
		return
	}
	if err := verifyReceipt(r, signature); err != nil {
		v.receiptFailed(r.modelID, err.Error())
		return
	}
	v.receiptVerified(r.modelID)
}

func (v *Verifier) fetchReceipt(ctx context.Context, r receipt) (sdk.CompletionSignature, error) {
	for attempt := 0; ; attempt++ {
		signature, err := v.fetchSignature(ctx, r.session, r.apiKey, r.completionID)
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
// Another verified candidate could not have read the request, so its
// signature says nothing about this response. The SDK also checks the
// signing algorithm against that report's.
func verifyReceipt(r receipt, signature sdk.CompletionSignature) error {
	if signature.Kind != receiptKind {
		return errors.New("receipt is not signed by the model's TEE")
	}
	if err := sdk.VerifyModelResponse(r.request, r.response, signature, r.session.selected); err != nil {
		return fmt.Errorf("receipt does not match the response: %w", err)
	}
	return nil
}

// fetchCompletionSignature asks the Gateway for a receipt over the session's
// pinned connection, with the key the request was made with.
func fetchCompletionSignature(ctx context.Context, s *session, apiKey string, completionID string) (sdk.CompletionSignature, error) {
	api, err := evidenceClient(apiKey, s.transport)
	if err != nil {
		return sdk.CompletionSignature{}, err
	}
	return api.FetchCompletionSignature(ctx, completionID, signingAlgo)
}

func (v *Verifier) receiptVerified(modelID string) {
	v.mu.Lock()
	if st := v.states[modelID]; st != nil {
		st.receiptsVerified++
	}
	v.mu.Unlock()

	v.log.Debugf("NEAR receipt verified for model %s", modelID)
}

// receiptMissing counts a response whose receipt could not be checked. It is a
// signal for the operator and does not fail the model.
func (v *Verifier) receiptMissing(modelID string, reason string) {
	v.mu.Lock()
	if st := v.states[modelID]; st != nil {
		st.receiptsMissing++
	}
	v.mu.Unlock()

	v.log.Warnf("NEAR receipt missing for model %s: %s", modelID, reason)
}

// receiptFailed is the answer to a response that turned out not to come, as
// signed, from a verified model: the model is marked failed and its session
// dropped, so the next request has to verify the backend again, and the health
// checker is told at once.
func (v *Verifier) receiptFailed(modelID string, reason string) {
	v.mu.Lock()
	st := v.states[modelID]
	if st != nil {
		if st.session != nil {
			st.session.release()
			st.session = nil
		}
		st.failed(reason)
	}
	report := v.onTeeFailure
	v.mu.Unlock()

	v.log.Errorf("NEAR receipt check failed for model %s: %s", modelID, reason)
	// A model that was forgotten meanwhile has moved to another scheme, which
	// answers for it now.
	if st != nil && report != nil {
		report(modelID)
	}
}
