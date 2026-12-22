// Package nearai is the consumer's client for NEAR AI Cloud behind a relaying
// provider: it attests NEAR's gateway over a direct TLS connection and the
// model's TEE hosts through the provider, encrypts each chat request to an
// attested model key and checks the model-signed receipt of the reply. For the
// provider's health check it reads NEAR's catalog of models.
//
// It is the only package that imports the NEAR SDK. It is wired in cmd and in
// mobile.NewSDK, so the mobile build links the SDK as well. Keeping it out of
// the mobile build was a scoping decision that has since been lifted on purpose.
package nearai

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/sync/singleflight"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	sdk "github.com/nearai/inference-sdk/go"
)

// verificationTTL is how long a passed attestation of NEAR's gateway, and a
// passed verification of a model, is reused.
const verificationTTL = time.Hour

// Client implements nearrelay.Client.
type Client struct {
	log     lib.ILogger
	saltKey []byte

	// The places where the client needs NEAR on the other end. They are fields
	// so that tests can stand in for it.
	build          func(ctx context.Context, upstream string, r nearrelay.Routes) (*verification, error)
	seal           func(clear *http.Request, key sdk.E2EEModelKey) (decryptor, *http.Request, error)
	fetchSignature func(ctx context.Context, v *verification, route http.RoundTripper, completionID string) (sdk.CompletionSignature, error)

	gatewayFlight singleflight.Group // one attestation of the gateway at a time

	mu       sync.Mutex
	gateway  *attestedGateway         // the last one that passed
	verified map[string]*verification // by NEAR model id; passed ones only
}

// attestedGateway is a passed attestation of NEAR's gateway.
type attestedGateway struct {
	keyConfig []byte // the OHTTP key config that the attested gateway key signed
	at        time.Time
}

var _ nearrelay.Client = (*Client)(nil)

// NewClient does not touch the network: a model is verified when it is first
// asked for.
func NewClient(log lib.ILogger) *Client {
	saltKey := make([]byte, 32)
	_, _ = rand.Read(saltKey) // never fails
	c := &Client{
		log:            log,
		saltKey:        saltKey,
		seal:           sealV4,
		fetchSignature: fetchCompletionSignature,
		verified:       make(map[string]*verification),
	}
	c.build = c.attest
	return c
}

func (c *Client) Prepare(ctx context.Context, upstream string, r nearrelay.Routes) error {
	_, err := c.ensure(ctx, upstream, r)
	return err
}

// Chat returns a client without a Timeout, which would cut a stream short (the
// request context bounds the call), and without redirects, so the adapter's
// plaintext body is never sent again toward another URL.
func (c *Client) Chat(session common.Hash, upstream string, r nearrelay.Routes) (*http.Client, func(context.Context) nearrelay.Reply) {
	rt := &roundTripper{c: c, upstream: upstream, routes: r, cacheSalt: c.cacheSalt(session)}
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
// caller's own routes if there is none younger than verificationTTL. Callers
// share an attestation of the gateway that is in flight, and each can leave it.
// They do not wait for each other's routes, and a failure is not kept: one bad
// relay must not stop the others.
func (c *Client) ensure(ctx context.Context, upstream string, r nearrelay.Routes) (*verification, error) {
	c.mu.Lock()
	v := c.verified[upstream]
	c.mu.Unlock()
	if v != nil && time.Since(v.at) < verificationTTL {
		return v, nil
	}

	ctx, cancel := context.WithTimeout(ctx, attestationTimeout)
	defer cancel()
	v, err := c.build(ctx, upstream, r)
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

// gatewayKeyConfig returns the OHTTP key config of NEAR's gateway, and attests
// the gateway again, directly, if its last attestation is older than
// verificationTTL. Callers share one attestation in flight, and a failure is
// not kept. A caller can leave the attestation without ending it for the
// others.
func (c *Client) gatewayKeyConfig(ctx context.Context) ([]byte, error) {
	c.mu.Lock()
	last := c.gateway
	c.mu.Unlock()
	if last != nil && time.Since(last.at) < verificationTTL {
		return last.keyConfig, nil
	}

	flight := c.gatewayFlight.DoChan("", func() (any, error) {
		// Shared, so not bound to the caller that happened to start it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attestationTimeout)
		defer cancel()
		api, err := directAPI()
		if err != nil {
			return nil, stepError("NEAR client", err)
		}
		keyConfig, err := attestGateway(ctx, api, verificationOptions())
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.gateway = &attestedGateway{keyConfig: keyConfig, at: time.Now().Round(0)}
		c.mu.Unlock()
		c.log.Infof("NEAR's gateway passed its attestation")
		return keyConfig, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-flight:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.([]byte), nil
	}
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
