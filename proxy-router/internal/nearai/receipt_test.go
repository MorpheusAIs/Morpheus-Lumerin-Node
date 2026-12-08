package nearai

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	sdk "github.com/nearai/inference-sdk/go"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
)

// signReceipt is the receipt a model with key would sign over the exchange.
func signReceipt(kind string, key ed25519.PrivateKey, request, response []byte) sdk.CompletionSignature {
	text := fmt.Sprintf("%s:%x:%x", testUpstreamModel, sha256.Sum256(request), sha256.Sum256(response))
	return sdk.CompletionSignature{
		Kind:       kind,
		SignedText: text,
		Signature:  hex.EncodeToString(ed25519.Sign(key, []byte(text))),
		Signer:     signerOf(key),
	}
}

// receiptOutcome waits for the receipt of the one exchange made so far to be
// settled and says how: verified, missing or failed.
func receiptOutcome(v *Verifier) string {
	outcome := "never settled"
	eventually(func() bool {
		switch status := v.GetStatus(testModelID); {
		case status.Status == attestation.StatusFailed:
			outcome = "failed"
		case status.Details["receiptsVerified"] != "0":
			outcome = "verified"
		case status.Details["receiptsMissing"] != "0":
			outcome = "missing"
		default:
			return false
		}
		return true
	})
	return outcome
}

// A response stands only with a receipt signed inside the model's TEE, by the
// key the request was encrypted to, over the exact bytes exchanged on the wire.
// Any other receipt, a malformed one included, fails the model, drops its
// session and is reported as a TEE failure.
func TestReceiptRule(t *testing.T) {
	const response = `{"id":"c1","choices":[]}`
	foreignKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))

	cases := []struct {
		name     string
		kind     string
		key      ed25519.PrivateKey
		response string // what the receipt covers, if not the response sent
		err      error  // what fetching the receipt returns instead
		want     string
	}{
		{"model receipt from the selected key", "provider_tee", testModelKey, "", nil, "verified"},
		{"gateway receipt", "gateway", testModelKey, "", nil, "failed"},
		{"foreign signer", "provider_tee", foreignKey, "", nil, "failed"},
		{"another verified candidate", "provider_tee", otherCandidateKey, "", nil, "failed"},
		{"changed response bytes", "provider_tee", testModelKey, `{"id":"c1","choices":[{}]}`, nil, "failed"},
		{"malformed receipt", "", nil, "", &sdk.Error{Code: receiptMalformed}, "failed"},
	}
	for _, c := range cases {
		v, builds := receiptVerifier("application/json", response, func(request, sent []byte) (sdk.CompletionSignature, error) {
			if c.err != nil {
				return sdk.CompletionSignature{}, c.err
			}
			if c.response != "" {
				sent = []byte(c.response)
			}
			return signReceipt(c.kind, c.key, request, sent), nil
		})
		reported := new(atomic.Int32)
		v.SetTeeFailureReporter(func(string) { reported.Add(1) })

		resp, err := post(t, v, chatBody(testUpstreamModel, "hi"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()

		outcome := receiptOutcome(v)
		wantReported, wantBuilds := int32(0), int32(1)
		if c.want == "failed" {
			wantReported, wantBuilds = 1, 2
		}
		eventually(func() bool { return reported.Load() == wantReported })
		// The next request verifies the backend again only if the session was dropped.
		if err := v.FastVerifyBackend(context.Background(), testModelID); err != nil {
			t.Fatal(err)
		}
		if outcome != c.want || reported.Load() != wantReported || builds.Load() != wantBuilds {
			t.Errorf("%s: receipt %s, %d failure report(s), %d session(s) built; want %s, %d, %d",
				c.name, outcome, reported.Load(), builds.Load(), c.want, wantReported, wantBuilds)
		}
	}
}
