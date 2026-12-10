// Package nearrelay holds what the consumer, the provider and the NEAR client
// share about a NEAR relay: a P-Node that serves a NEAR AI Cloud model by
// forwarding opaque bytes, while the consumer verifies NEAR itself.
//
// It imports no SDK, so the mobile build may link it.
package nearrelay

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/ethereum/go-ethereum/common"
)

// Everything here is compiled in on purpose: no environment variable or config
// field may reach a host or a URL that content or a key is sent to.
const (
	Scheme             = "near-ohttp"
	BaseURL            = "https://cloud-api.near.ai/v1"
	ChatCompletionsURL = BaseURL + "/chat/completions"
	OHTTPURL           = "https://cloud-api.near.ai/ohttp"
	ReportURL          = BaseURL + "/attestation/report"
)

// Outcomes of the receipt check of one reply.
const (
	ReceiptVerified   = "verified"
	ReceiptUnverified = "unverified" // no receipt could be checked
	ReceiptFailed     = "failed"     // the receipt is wrong
)

// Routes are the ways to the outside that one provider gives.
type Routes struct {
	Anonymous http.RoundTripper // network.relay
	InSession http.RoundTripper // session.relay; nil before a session exists
}

// Reply is what is known about a delivered completion once its receipt check
// has ended.
type Reply struct {
	ID      string // completion id
	Receipt string // one of the outcomes above; "" if there was no completion
}

// Client verifies NEAR for a consumer and talks to it through a provider's
// routes. upstream is the NEAR model id and keyConfig NEAR's ohttp_attestation
// object, both as the provider stated them.
type Client interface {
	// Prepare returns nil once NEAR is verified for the model.
	Prepare(ctx context.Context, upstream string, keyConfig json.RawMessage, r Routes) error
	// Chat returns the HTTP client for one chat request of the stock OpenAI
	// adapter, and settle, which checks the receipt of that exchange. Call
	// settle once the adapter has returned. The session separates the prompt
	// cache: no other session shares it.
	Chat(session common.Hash, upstream string, keyConfig json.RawMessage, r Routes) (client *http.Client, settle func(context.Context) Reply)
}
