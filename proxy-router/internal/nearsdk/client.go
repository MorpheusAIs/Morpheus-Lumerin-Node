package nearai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type session struct {
	result    AttestationVerificationResult
	selected  *VerifiedAttestation
	api       *AttestationClient
	transport http.RoundTripper
	expires   time.Time
}
type pendingSession struct {
	done  chan struct{}
	value *session
	err   error
}
type responseRecord struct {
	request, response []byte
	session           *session
	expires           time.Time
	verifying         *pendingResponse
	gatewayOnly       bool
}
type pendingResponse struct {
	done  chan struct{}
	value VerifiedCompletionResult
	err   error
}

// InferenceClient implements http.RoundTripper for OpenAI-compatible Chat
// Completions. Always Close it when finished. Verification precedes transmission;
// callers must explicitly VerifyResponse after consuming a completion or stream.
type InferenceClient struct {
	options                     InferenceOptions
	api                         *AttestationClient
	ctx                         context.Context
	cancel                      context.CancelFunc
	mu                          sync.Mutex
	sessions                    map[string]*session
	pending                     map[string]*pendingSession
	responses                   map[string]*responseRecord
	responseGeneration          uint64
	transports                  map[string]*http.Transport
	wg                          sync.WaitGroup
	closed                      bool
	attestationTTL, responseTTL time.Duration
}

func NewInferenceClient(o InferenceOptions) (*InferenceClient, error) {
	return newInferenceClient(o, false)
}

// NewDirectInferenceClient is experimental: no Gateway or direct TLS attestation
// binding. E2EE is opt-in, as with NewInferenceClient.
func NewDirectInferenceClient(o DirectInferenceOptions) (*InferenceClient, error) {
	if o.DisableE2EE {
		o.E2EE = false
	}
	return newInferenceClient(o.InferenceOptions, true)
}

func newInferenceClient(o InferenceOptions, direct bool) (*InferenceClient, error) {
	if o.SigningAlgo == "" {
		o.SigningAlgo = Ed25519
	}
	if (o.SigningAlgo != Ed25519 && o.SigningAlgo != ECDSA) || (o.OHTTP && o.SigningAlgo != Ed25519) {
		return nil, failure("api.invalid_input", nil)
	}
	if o.E2EEVersion != 0 && o.E2EEVersion != E2EEVersion3 && o.E2EEVersion != E2EEVersion4 {
		return nil, failure("api.invalid_input", nil)
	}
	a, e := newAPIClient(o.ClientOptions, direct)
	if e != nil {
		return nil, e
	}
	at, rt := time.Hour, time.Hour
	if o.AttestationTTL != nil {
		at = *o.AttestationTTL
	}
	if o.ResponseTTL != nil {
		rt = *o.ResponseTTL
	}
	if at < 0 || rt < 0 {
		return nil, failure("api.invalid_input", nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &InferenceClient{
		options:        o,
		api:            a,
		ctx:            ctx,
		cancel:         cancel,
		sessions:       map[string]*session{},
		pending:        map[string]*pendingSession{},
		responses:      map[string]*responseRecord{},
		transports:     map[string]*http.Transport{},
		attestationTTL: at,
		responseTTL:    rt,
	}
	// Expiry also runs while idle so sensitive retained bodies do not linger.
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				c.mu.Lock()
				c.prune(now)
				c.mu.Unlock()
			}
		}
	}()
	return c, nil
}

func (c *InferenceClient) prune(now time.Time) {
	for k, v := range c.sessions {
		if !now.Before(v.expires) {
			delete(c.sessions, k)
		}
	}
	for k, v := range c.responses {
		if !now.Before(v.expires) {
			delete(c.responses, k)
		}
	}
}

// HTTPClient returns an adapter that can be supplied to openai-go WithHTTPClient.
func (c *InferenceClient) HTTPClient() *http.Client {
	return &http.Client{Transport: c, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *InferenceClient) BaseURL() string { return c.api.base.String() }

// ClearResponseCache releases captured responses while keeping the client reusable.
func (c *InferenceClient) ClearResponseCache() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.responseGeneration++
	clear(c.responses)
}

func (c *InferenceClient) responseCacheGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.responseGeneration
}

func (c *InferenceClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.cancel()
	c.sessions = map[string]*session{}
	c.responses = map[string]*responseRecord{}
	transports := c.transports
	c.mu.Unlock()
	for _, t := range transports {
		t.CloseIdleConnections()
	}
	c.wg.Wait()
	return nil
}

func cloneAttestation(a VerifiedAttestation) VerifiedAttestation {
	a.AdvisoryIDs = append([]string(nil), a.AdvisoryIDs...)
	a.Deployment = cloneDeployment(a.Deployment)
	return a
}

func cloneResult(r AttestationVerificationResult) AttestationVerificationResult {
	if r.Gateway != nil {
		v := cloneAttestation(*r.Gateway)
		r.Gateway = &v
	}
	r.Models = append([]VerifiedAttestation(nil), r.Models...)
	for i := range r.Models {
		r.Models[i] = cloneAttestation(r.Models[i])
	}
	return r
}

func (c *InferenceClient) Verify(ctx context.Context, model string) (AttestationVerificationResult, error) {
	return c.VerifyWithOptions(ctx, model, VerifyOptions{})
}

// VerifyWithOptions verifies a model's deployment with the requested cache behavior.
func (c *InferenceClient) VerifyWithOptions(ctx context.Context, model string, options VerifyOptions) (AttestationVerificationResult, error) {
	s, e := c.getSessionWithOptions(ctx, model, options)
	if e != nil {
		return AttestationVerificationResult{}, e
	}
	return cloneResult(s.result), nil
}

func (c *InferenceClient) getSession(ctx context.Context, model string) (*session, error) {
	return c.getSessionWithOptions(ctx, model, VerifyOptions{})
}

func (c *InferenceClient) getSessionWithOptions(ctx context.Context, model string, options VerifyOptions) (*session, error) {
	key := model

	if model == "" {
		return nil, failure("api.invalid_input", nil)
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, failure("api.client_closed", nil)
	}
	if s := c.sessions[key]; !options.ForceRefresh && s != nil && time.Now().Before(s.expires) {
		c.mu.Unlock()
		return s, nil
	}
	p := c.pending[key]
	if p == nil {
		p = &pendingSession{done: make(chan struct{})}
		c.pending[key] = p
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			ctx, cancel := context.WithTimeout(c.ctx, 2*time.Minute)
			defer cancel()
			s, e := c.createSession(ctx, model)
			c.mu.Lock()
			defer c.mu.Unlock()
			p.value, p.err = s, e
			delete(c.pending, key)
			if e == nil && !c.closed && c.attestationTTL > 0 {
				c.prune(time.Now())
				s.expires = time.Now().Add(c.attestationTTL)
				c.sessions[key] = s
			}
			close(p.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, failure("api.client_closed", nil)
	case <-p.done:
		return p.value, p.err
	}
}

func (c *InferenceClient) createSession(ctx context.Context, model string) (*session, error) {
	o := c.options
	s := &session{api: c.api}
	transport := c.api.http.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	s.transport = transport
	opts := o.ModelVerification
	original := opts.DeploymentVerifier
	if o.DeploymentPolicy != nil {
		opts.DeploymentVerifier = func(ctx context.Context, d MeasuredDeployment) error {
			if original != nil {
				if e := original(ctx, d); e != nil {
					return e
				}
			}
			return o.DeploymentPolicy(ctx, model, d)
		}
	}
	var fetchedModelAttestations FetchedModelAttestations
	var ohttp *OHTTPAttestation
	var ohttpSigner SigningIdentity
	configureOHTTP := func(attestation *OHTTPAttestation, signer SigningIdentity) error {
		if !o.OHTTP {
			return nil
		}
		if attestation == nil {
			return failure("ohttp.attestation_required", nil)
		}
		config, e := VerifyOHTTPKeyConfig(*attestation, signer)
		if e != nil {
			return e
		}
		s.transport, e = NewOHTTPTransport(config, c.BaseURL(), s.transport, headerNames(c.api.headers))
		return e
	}
	if c.api.direct {
		var e error
		fetchedModelAttestations, e = c.api.FetchModelAttestations(ctx, model, FetchOptions{SigningAlgo: o.SigningAlgo})
		if e != nil {
			return nil, e
		}
		ohttp = fetchedModelAttestations.OHTTPAttestation
	} else {
		fetched, e := c.api.FetchGatewayAttestation(ctx, FetchOptions{SigningAlgo: o.SigningAlgo, DisableTLSBinding: o.DisableTLSBinding})
		if e != nil {
			return nil, e
		}
		verified, e := VerifyGatewayAttestation(ctx, fetched.Attestation, fetched.ClientBinding, o.GatewayVerification)
		if e != nil {
			return nil, e
		}
		if verified.Signer.SigningAlgo != o.SigningAlgo {
			return nil, failure("signature.signer_mismatch", nil)
		}
		s.result.Gateway = &verified
		if !o.DisableTLSBinding {
			base, ok := transport.(*http.Transport)
			if !ok {
				return nil, detail("api.invalid_input", "reason", "TLS pinning requires *http.Transport")
			}
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return nil, failure("api.client_closed", nil)
			}
			pinned := c.transports[verified.SPKIFingerprint]
			if pinned == nil {
				pinned, e = NewPinnedTransport(base, verified.SPKIFingerprint)
				if e != nil {
					c.mu.Unlock()
					return nil, e
				}
				// Bound pools across Gateway key rotations. Eviction closes idle
				// sockets; sessions still holding a pool may finish normally.
				if len(c.transports) >= 16 {
					for key, old := range c.transports {
						old.CloseIdleConnections()
						delete(c.transports, key)
						break
					}
				}
				c.transports[verified.SPKIFingerprint] = pinned
			}
			c.mu.Unlock()
			s.transport = pinned
			api := *c.api
			client := *c.api.http
			client.Transport = pinned
			api.http = &client
			s.api = &api
		}
		if e := configureOHTTP(fetched.OHTTPAttestation, verified.Signer); e != nil {
			return nil, e
		}
		metadata, e := s.api.FetchModelMetadata(ctx, model)
		if e != nil {
			return nil, e
		}
		if metadata.ProviderType == "vllm" && metadata.AttestationSupported {
			fetchedModelAttestations, e = s.api.FetchModelAttestations(ctx, model, FetchOptions{SigningAlgo: o.SigningAlgo})
			if e != nil {
				return nil, e
			}
			if len(fetchedModelAttestations.Attestations) == 0 {
				return nil, failure("policy.model_attestation_required", nil)
			}
		} else if o.E2EE || o.DeploymentPolicy != nil || opts.DeploymentVerifier != nil || opts.Policy.AcceptedTCBStatuses != nil || opts.Policy.RequireGPUEvidence {
			return nil, failure("policy.model_attestation_required", nil)
		}
	}
	for _, report := range fetchedModelAttestations.Attestations {
		var verified VerifiedAttestation
		var e error
		if c.api.direct {
			verified, e = VerifyDirectModelAttestation(ctx, report, fetchedModelAttestations.ClientBinding, opts)
		} else {
			verified, e = VerifyModelAttestation(ctx, report, fetchedModelAttestations.ClientBinding, opts)
		}
		if e != nil {
			return nil, e
		}
		s.result.Models = append(s.result.Models, verified)
		if c.api.direct && fetchedModelAttestations.ServingAttestation != nil && sameAttestation(report, *fetchedModelAttestations.ServingAttestation) {
			ohttpSigner = verified.Signer
		}
		if s.selected == nil &&
			verified.Signer.SigningAlgo == o.SigningAlgo &&
			verified.SigningPublicKey != "" &&
			(!c.api.direct || !o.OHTTP ||
				(fetchedModelAttestations.ServingAttestation != nil &&
					verified.Signer.SigningAlgo == fetchedModelAttestations.ServingAttestation.Signer.SigningAlgo &&
					sameHex(verified.Signer.SigningAddress, fetchedModelAttestations.ServingAttestation.Signer.SigningAddress))) {
			copy := verified
			s.selected = &copy
		}
	}
	if len(s.result.Models) > 0 && s.selected == nil {
		return nil, failure("e2ee.model_public_key_required", nil)
	}
	if c.api.direct && len(s.result.Models) == 0 {
		return nil, failure("policy.model_attestation_required", nil)
	}
	if c.api.direct {
		if e := configureOHTTP(ohttp, ohttpSigner); e != nil {
			return nil, e
		}
	}
	s.result.VerifiedAt = time.Now()
	return s, nil
}

func headerNames(h http.Header) []string {
	out := make([]string, 0, len(h))
	for k := range h {
		out = append(out, k)
	}
	return out
}

// RoundTrip accepts POSTs to Chat Completions, Responses, and Messages creation.
func (c *InferenceClient) RoundTrip(req *http.Request) (*http.Response, error) {
	generation := c.responseCacheGeneration()
	expected := *c.api.base
	expected.Path += "chat/completions"
	responsesURL := *c.api.base
	responsesURL.Path += "responses"
	messagesURL := *c.api.base
	messagesURL.Path += "messages"
	u := *req.URL
	u.RawQuery = ""
	u.ForceQuery = false
	responses := u.String() == responsesURL.String()
	messages := u.String() == messagesURL.String()
	gatewayOnly := responses || messages
	if req.Method != "POST" || (u.String() != expected.String() && !gatewayOnly) || req.Body == nil {
		return nil, failure("api.invalid_input", nil)
	}
	defer req.Body.Close()
	if gatewayOnly && (c.api.direct || c.options.E2EE) {
		return nil, detail("api.invalid_input", "expected", "Gateway Responses or Messages with field-level E2EE disabled")
	}
	body, e := io.ReadAll(req.Body)
	if e != nil {
		return nil, e
	}
	parsed, e := decodeObject(body)
	if e != nil {
		return nil, e
	}
	model, ok := parsed["model"].(string)
	if !ok || model == "" {
		return nil, failure("api.invalid_input", nil)
	}
	s, e := c.getSession(req.Context(), model)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(c.ctx, cancel)
	r := req.Clone(ctx)
	r.Host = ""
	r.Header = c.api.headers.Clone()
	for k, v := range req.Header {
		r.Header[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	if auth := c.api.headers.Get("Authorization"); auth != "" {
		r.Header.Set("Authorization", auth)
	} else {
		r.Header.Del("Authorization")
	}
	if c.options.APIKey != "" {
		r.Header.Del("Api-Key")
	}
	removeE2EEHeaders(r.Header)
	if messages {
		r.Header.Del("X-Api-Key")
		if key := c.api.headers.Get("X-Api-Key"); key != "" {
			r.Header.Set("X-Api-Key", key)
		}
		if r.Header.Get("Anthropic-Version") == "" {
			r.Header.Set("Anthropic-Version", "2023-06-01")
		}
	}
	removeBodyHeaders(r.Header)
	r.Header.Set("Accept-Encoding", "identity")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(NoAliasingHeader, "true")
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.Trailer = nil
	var prepared *PreparedE2EEChatRequest
	if c.options.E2EE {
		if s.selected == nil {
			stop()
			cancel()
			return nil, failure("policy.model_attestation_required", nil)
		}
		prepared, e = PrepareE2EEChatRequestWithVersion(r, E2EEModelKey{c.options.SigningAlgo, s.selected.SigningPublicKey}, c.options.E2EEVersion)
		if e != nil {
			stop()
			cancel()
			return nil, e
		}
		r = prepared.Request
		body, e = io.ReadAll(r.Body)
		if e != nil {
			stop()
			cancel()
			return nil, e
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	} else if s.selected != nil && !messages {
		r.Header.Set("X-Model-Pub-Key", s.selected.SigningPublicKey)
	}
	// Prevent transport retries after a connection failure, even with an idempotency key.
	r.GetBody = nil
	response, e := s.transport.RoundTrip(r)
	if e != nil {
		stop()
		cancel()
		return nil, e
	}
	response.Body = &cancelBody{ReadCloser: response.Body, cancel: func() { stop(); cancel() }}
	if e = decodeResponse(response); e != nil {
		response.Body.Close()
		return nil, e
	}
	source := response.Body
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response, nil
	}
	mediaType := mediaTypeEssence(response.Header.Get("Content-Type"))
	streaming := mediaType == "text/event-stream"
	if prepared != nil && prepared.version == E2EEVersion4 {
		if prepared.v4OuterStream && !streaming {
			source.Close()
			return nil, failure("e2ee.decryption_failed", nil)
		}
		if !prepared.v4OuterStream && (streaming || mediaType != "application/json") {
			source.Close()
			return nil, failure("e2ee.decryption_failed", nil)
		}
	}
	if !streaming {
		defer source.Close()
		wire, e := io.ReadAll(source)
		if e != nil {
			return nil, e
		}
		visible := wire
		if prepared != nil {
			visible, e = prepared.DecryptJSON(wire)
			if e != nil {
				return nil, e
			}
		}
		obj, e := decodeObject(visible)
		if e != nil {
			return nil, e
		}
		id, ok := obj["id"].(string)
		if !ok || id == "" {
			return nil, failure("api.invalid_response", nil)
		}
		if e = c.register(id, body, wire, s, gatewayOnly, generation); e != nil {
			return nil, e
		}
		response.Body = io.NopCloser(bytes.NewReader(visible))
		removeBodyHeaders(response.Header)
		response.ContentLength = int64(len(visible))
		return response, nil
	}
	capture := &captureReader{ReadCloser: source}
	id := ""
	failed := false
	messageStarted, terminalEventSeen := false, false
	observe := func(record []byte, data, event string, hasEvent bool) error {
		if messages && (!completeSSERecord(record) || event == "error" || data == "[DONE]") {
			return failure("api.invalid_response", nil)
		}
		if data == "[DONE]" && id == "" {
			return failure("api.invalid_response", nil)
		}
		if event == "error" {
			failed = true
		}
		if data != "" && data != "[DONE]" && event != "error" {
			obj, e := decodeObject([]byte(data))
			if e != nil {
				return e
			}
			if _, ok := obj["error"]; ok {
				failed = true
			}
			if obj["type"] == "error" {
				failed = true
			}
			if messages {
				kind, _ := obj["type"].(string)
				if kind == "" || (hasEvent && event != kind) {
					return failure("api.invalid_response", nil)
				}
				if kind == "message_stop" {
					terminalEventSeen = true
				}
				if kind == "message_start" {
					if messageStarted {
						return failure("api.invalid_response", nil)
					}
					messageStarted = true
					obj, _ = obj["message"].(map[string]any)
				} else {
					obj = nil
				}
			}
			if responses {
				// Output item IDs are not response IDs. Lifecycle events carry
				// the receipt ID inside their response object.
				response, exists := obj["response"]
				if !exists {
					return nil
				}
				switch obj["type"] {
				case "response.completed", "response.incomplete", "response.failed":
					terminalEventSeen = true
				}
				obj, _ = response.(map[string]any)
			} else if _, exists := obj["id"]; !exists {
				return nil
			}
			candidate, _ := obj["id"].(string)
			if candidate == "" || (id != "" && candidate != id) {
				return failure("api.invalid_response", nil)
			}
			id = candidate
		}
		return nil
	}
	finish := func() error {
		if failed || id == "" || (messages && !terminalEventSeen) {
			return failure("api.invalid_response", nil)
		}
		return c.register(id, body, capture.body.Bytes(), s, gatewayOnly, generation)
	}
	events := &sseReader{
		source: capture, reader: bufio.NewReader(capture), observe: observe,
		terminal: func() bool { return terminalEventSeen },
		finish:   finish,
	}
	if prepared != nil {
		if prepared.version == E2EEVersion4 {
			dec, decFinish, getStreamID := prepared.newV4SSEDecryptor()
			events.observe = nil
			events.decrypt = dec
			events.strictTail = true
			events.finish = func() error {
				if err := decFinish(); err != nil {
					return err
				}
				streamID := getStreamID()
				if streamID == "" {
					return failure("api.invalid_response", nil)
				}
				return c.register(streamID, body, capture.body.Bytes(), s, gatewayOnly, generation)
			}
		} else {
			dec, _ := prepared.newSSEDecryptor()
			events.decrypt = dec
		}
	}
	response.Body = events
	removeBodyHeaders(response.Header)
	response.ContentLength = -1
	return response, nil
}

func mediaTypeEssence(contentType string) string {
	if idx := strings.IndexByte(contentType, ';'); idx >= 0 {
		contentType = contentType[:idx]
	}
	return strings.TrimSpace(strings.ToLower(contentType))
}

type cancelBody struct {
	io.ReadCloser
	cancel func()
	once   sync.Once
}

func (b *cancelBody) Close() error { e := b.ReadCloser.Close(); b.once.Do(b.cancel); return e }

func (c *InferenceClient) register(id string, request, response []byte, s *session, gatewayOnly bool, generation uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return failure("api.client_closed", nil)
	}
	if generation != c.responseGeneration {
		return nil
	}
	if c.responseTTL == 0 {
		return nil
	}
	if existing := c.responses[id]; existing != nil && time.Now().Before(existing.expires) {
		return failure("api.duplicate_completion_id", nil)
	}
	c.prune(time.Now())
	c.responses[id] = &responseRecord{
		request:     append([]byte(nil), request...),
		response:    append([]byte(nil), response...),
		session:     s,
		gatewayOnly: gatewayOnly,
		expires:     time.Now().Add(c.responseTTL),
	}
	return nil
}

func (c *InferenceClient) VerifyResponse(ctx context.Context, id string) (VerifiedCompletionResult, error) {
	c.mu.Lock()
	record := c.responses[id]
	if record == nil || !time.Now().Before(record.expires) {
		c.mu.Unlock()
		return VerifiedCompletionResult{}, failure("api.completion_not_found", nil)
	}
	p := record.verifying
	if p == nil {
		p = &pendingResponse{done: make(chan struct{})}
		record.verifying = p
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			ctx, cancel := context.WithTimeout(c.ctx, 2*time.Minute)
			defer cancel()
			value, e := c.verifyRecord(ctx, id, record)
			c.mu.Lock()
			defer c.mu.Unlock()
			p.value, p.err = value, e
			var sdk *Error
			if e != nil &&
				(errors.Is(e, context.Canceled) ||
					errors.Is(e, context.DeadlineExceeded) ||
					(errors.As(e, &sdk) && (sdk.Retryable || sdk.Code == "api.completion_signature_unavailable"))) {
				record.verifying = nil
			} else {
				// Cached outcomes no longer need the captured wire bytes.
				record.request, record.response, record.session = nil, nil, nil
			}
			close(p.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return VerifiedCompletionResult{}, ctx.Err()
	case <-c.ctx.Done():
		return VerifiedCompletionResult{}, failure("api.client_closed", nil)
	case <-p.done:
		result := p.value
		if result.Attestation != nil {
			a := cloneAttestation(*result.Attestation)
			result.Attestation = &a
		}
		result.Attestations = cloneResult(AttestationVerificationResult{Models: result.Attestations}).Models
		return result, p.err
	}
}

func (c *InferenceClient) verifyRecord(ctx context.Context, id string, r *responseRecord) (VerifiedCompletionResult, error) {
	sig, e := r.session.api.FetchCompletionSignature(ctx, id, c.options.SigningAlgo)
	if e != nil {
		return VerifiedCompletionResult{}, e
	}
	if sig.Signer.SigningAlgo != c.options.SigningAlgo {
		return VerifiedCompletionResult{}, failure("signature.signer_mismatch", nil)
	}
	if r.gatewayOnly && sig.Kind != "gateway" {
		return VerifiedCompletionResult{}, failure("signature.kind_mismatch", nil)
	}
	var a *VerifiedAttestation
	if sig.Kind == "gateway" {
		a = r.session.result.Gateway
		if a != nil {
			e = VerifyGatewayResponse(r.request, r.response, sig, *a)
		}
	} else {
		a = r.session.selected
		if a != nil {
			e = VerifyModelResponse(r.request, r.response, sig, *a)
		}
	}
	if a == nil {
		return VerifiedCompletionResult{}, failure("signature.kind_mismatch", nil)
	}
	if e != nil {
		return VerifiedCompletionResult{}, e
	}
	if c.api.direct {
		return VerifyDirectModelResponse(id, r.request, r.response, sig, r.session.result.Models)
	}
	var attestations []VerifiedAttestation
	if sig.Kind == "provider_tee" {
		// The selected-key check above still applies; a different preflight-verified
		// signer must not satisfy a request routed to the selected key.
		attestations, e = FindModelAttestationsForSignature(r.session.result.Models, sig)
		if e != nil {
			return VerifiedCompletionResult{}, e
		}
	}
	copy := *a
	return VerifiedCompletionResult{ID: id, CompletionID: id, SignatureKind: sig.Kind, Signature: sig, Attestation: &copy, Attestations: attestations}, nil
}

// CreateChatCompletion accepts ordinary or future OpenAI fields and returns JSON.
// For streaming or typed requests, use HTTPClient with the official Go OpenAI SDK.
func (c *InferenceClient) CreateChatCompletion(ctx context.Context, request any) (json.RawMessage, error) {
	return c.createJSON(ctx, "chat/completions", request)
}

// CreateResponse sends a Gateway Responses request and retains its exact wire
// bytes for VerifyResponse. Use HTTPClient with openai-go for typed SSE events.
func (c *InferenceClient) CreateResponse(ctx context.Context, request any) (json.RawMessage, error) {
	return c.createJSON(ctx, "responses", request)
}

// CreateMessage sends an Anthropic Messages request and captures a Gateway receipt.
// For streaming, send POST messages with HTTPClient and read through message_stop.
func (c *InferenceClient) CreateMessage(ctx context.Context, request any) (json.RawMessage, error) {
	return c.createJSON(ctx, "messages", request)
}

func (c *InferenceClient) createJSON(ctx context.Context, path string, request any) (json.RawMessage, error) {
	body, e := json.Marshal(request)
	if e != nil {
		return nil, e
	}
	if path == "responses" || path == "messages" {
		parsed, err := decodeObject(body)
		if err != nil {
			return nil, err
		}
		if parsed["stream"] == true {
			return nil, detail("api.invalid_input", "expected", "use HTTPClient for streaming Responses or Messages")
		}
	}
	req, e := http.NewRequestWithContext(ctx, "POST", c.api.endpoint(path, nil), bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	res, e := c.HTTPClient().Do(req)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, detail("api.http_status", "status", res.StatusCode)
	}
	return io.ReadAll(res.Body)
}
