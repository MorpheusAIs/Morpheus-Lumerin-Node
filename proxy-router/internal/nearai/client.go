// Package nearai is the consumer's client for NEAR AI Cloud behind a relaying
// provider: it verifies NEAR's gateway key and the model's TEE hosts, encrypts
// each chat request to an attested model key and checks the model-signed receipt
// of the reply.
//
// It is the only package that imports the NEAR SDK. It is wired in cmd only,
// so the SDK stays out of everything the mobile build links.
package nearai

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

// verificationTTL is how long a passed verification of a model is reused.
const verificationTTL = time.Hour

// Client implements nearrelay.Client.
type Client struct {
	log     lib.ILogger
	saltKey []byte

	// The places where the client needs NEAR on the other end. They are fields
	// so that tests can stand in for it.
	build          func(ctx context.Context, upstream string, keyConfig json.RawMessage, r nearrelay.Routes) (*verification, error)
	seal           func(clear *http.Request, key sdk.E2EEModelKey) (decryptor, *http.Request, error)
	fetchSignature func(ctx context.Context, v *verification, route http.RoundTripper, completionID string) (sdk.CompletionSignature, error)

	mu       sync.Mutex
	verified map[string]*verification // by NEAR model id; passed ones only
}

var _ nearrelay.Client = (*Client)(nil)

// NewClient does not touch the network: a model is verified when it is first
// asked for.
func NewClient(log lib.ILogger) *Client {
	saltKey := make([]byte, 32)
	_, _ = rand.Read(saltKey) // never fails
	return &Client{
		log:            log,
		saltKey:        saltKey,
		build:          attest,
		seal:           sealV4,
		fetchSignature: fetchCompletionSignature,
		verified:       make(map[string]*verification),
	}
}

func (c *Client) Prepare(ctx context.Context, upstream string, keyConfig json.RawMessage, r nearrelay.Routes) error {
	_, err := c.ensure(ctx, upstream, keyConfig, r)
	return err
}

// Chat returns a client without a Timeout, which would cut a stream short (the
// request context bounds the call), and without redirects, so the adapter's
// plaintext body is never sent again toward another URL.
func (c *Client) Chat(session common.Hash, upstream string, keyConfig json.RawMessage, r nearrelay.Routes) (*http.Client, func(context.Context) nearrelay.Reply) {
	rt := &roundTripper{c: c, upstream: upstream, keyConfig: keyConfig, routes: r, cacheSalt: c.cacheSalt(session)}
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, rt.settle
}

// cacheSalt names the session's own prompt cache at NEAR. Nobody else can tell
// the value, so nobody else can look into that cache.
func (c *Client) cacheSalt(session common.Hash) string {
	mac := hmac.New(sha256.New, c.saltKey)
	mac.Write(session[:])
	return hex.EncodeToString(mac.Sum(nil))
}

// ensure returns a passed verification of the model, and verifies through the
// caller's own routes if there is none younger than verificationTTL. Callers do
// not wait for each other, and a failure is not kept: one bad relay must not
// stop the others.
func (c *Client) ensure(ctx context.Context, upstream string, keyConfig json.RawMessage, r nearrelay.Routes) (*verification, error) {
	c.mu.Lock()
	v := c.verified[upstream]
	c.mu.Unlock()
	if v != nil && time.Since(v.at) < verificationTTL {
		return v, nil
	}

	ctx, cancel := context.WithTimeout(ctx, attestationTimeout)
	defer cancel()
	v, err := c.build(ctx, upstream, keyConfig, r)
	if err != nil {
		c.log.Warnf("NEAR verification failed for model %q: %s%s", upstream, err, causeOf(err))
		return nil, fmt.Errorf("nearai: verification of model %q failed: %w", upstream, err)
	}
	// Wall clock: the monotonic one stands still while a laptop sleeps.
	v.at = time.Now().Round(0)
	c.log.Infof("NEAR verification passed for model %q", upstream)

	c.mu.Lock()
	c.verified[upstream] = v
	c.mu.Unlock()
	return v, nil
}

// drop forgets a verification that turned out not to hold. It stays if another
// request has already replaced it.
func (c *Client) drop(upstream string, stale *verification) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.verified[upstream] == stale {
		delete(c.verified, upstream)
	}
}
