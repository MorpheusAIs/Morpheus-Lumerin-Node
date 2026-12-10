package nearai

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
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

// A reply is verified only by a receipt signed inside the model's TEE, by the
// key the request was encrypted to, over the exact bytes exchanged on the wire.
// Any other receipt, a malformed one included, is a failure and drops the
// verification; a receipt that cannot be had only leaves the reply unverified.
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
		{"another key", "provider_tee", foreignKey, "", nil, "failed"},
		{"changed response bytes", "provider_tee", testModelKey, `{"id":"c1","choices":[{}]}`, nil, "failed"},
		{"malformed receipt", "", nil, "", &sdk.Error{Code: receiptMalformed}, "failed"},
		{"cannot be fetched", "", nil, "", errors.New("not found"), "unverified"},
	}
	for _, tc := range cases {
		c, upstream, builds := receiptClient("application/json", response, func(request, sent []byte) (sdk.CompletionSignature, error) {
			if tc.err != nil {
				return sdk.CompletionSignature{}, tc.err
			}
			if tc.response != "" {
				sent = []byte(tc.response)
			}
			return signReceipt(tc.kind, tc.key, request, sent), nil
		})
		resp, settle, err := post(c, testSession, upstream, chatBody(`"messages":[]`))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		reply := settle(context.Background())

		// The next request verifies NEAR again only if the verification was dropped.
		wantBuilds := int32(1)
		if tc.want == "failed" {
			wantBuilds = 2
		}
		_ = c.Prepare(context.Background(), testUpstreamModel, nil, nearrelay.Routes{})
		if reply != (nearrelay.Reply{ID: "c1", Receipt: tc.want}) || builds.Load() != wantBuilds {
			t.Errorf("%s: reply %+v, %d verification(s); want %s, %d", tc.name, reply, builds.Load(), tc.want, wantBuilds)
		}
	}
}
