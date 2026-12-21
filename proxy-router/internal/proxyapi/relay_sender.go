package proxyapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/aiengine"
	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	msgs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/storages"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
)

// The consumer side of a NEAR relay. The NEAR client verifies NEAR and encrypts
// to it; this file carries its bytes through the provider and decides when a
// session is served that way. Such a session has no other way out: what cannot
// be relayed is an error.

const (
	relayDescribeTimeout  = 5 * time.Second
	relayDescribeMaxBytes = 64 << 10
	// relayMemoryTTL is how long a provider's descriptor is reused, and how long
	// a provider is tried last after NEAR could not be verified through it.
	relayMemoryTTL = 10 * time.Minute
	// relayFrameMaxBytes bounds the JSON of one answer frame.
	relayFrameMaxBytes = 256 << 10

	// relayReceiptPending is the state of a reply whose receipt is being checked.
	// The outcomes are in nearrelay.
	relayReceiptPending = "pending"
)

var (
	ErrRelayDescribe  = errors.New("the provider gave no valid answer on how it serves this model")
	ErrRelayEnded     = errors.New("the provider no longer serves this model through a NEAR relay: close this session and open a new one")
	ErrRelayChatOnly  = errors.New("a session served through a NEAR relay supports chat completions only")
	ErrReceiptFailed  = errors.New("the verified model did not sign the last reply of this session, so the session is blocked: close it and open a new one")
	ErrNoRelaySupport = errors.New("this session is served through a NEAR relay, which this app does not support: use it in the desktop app that opened it")
)

// relayModel names a model of one provider.
type relayModel struct {
	provider common.Address
	model    common.Hash
}

type rememberedDescriptor struct {
	descriptor *msgs.RelayDescriptor
	at         time.Time
}

// SetNearClient lets this node use NEAR relays. Without it no relay is ever
// selected.
func (p *ProxyServiceSender) SetNearClient(client nearrelay.Client) {
	p.nearClient = client
}

// CanRelay reports whether a session for the provider's model may have to be
// opened through a NEAR relay, so that the provider's relay mark counts.
func (p *ProxyServiceSender) CanRelay(providerAddr common.Address, modelID common.Hash, isTee bool) bool {
	return p.nearClient != nil && (isTee || p.hasRelayRecord(providerAddr, modelID))
}

// PrepareRelay decides how a session for the provider's model is opened. marked
// is the unsigned hint in the provider's pong. It returns true once NEAR is
// verified through this provider, and false without an error if the provider
// does not relay the model. On an error the provider must not be used.
func (p *ProxyServiceSender) PrepareRelay(ctx context.Context, providerURL string, providerAddr common.Address, modelID common.Hash, marked bool) (relayed bool, err error) {
	if p.nearClient == nil || (!marked && !p.hasRelayRecord(providerAddr, modelID)) {
		return false, nil
	}
	descriptor, err := p.describeRelay(ctx, providerURL, providerAddr, modelID)
	if err != nil {
		return false, err
	}
	if descriptor.Scheme == "" {
		return false, nil
	}

	key := relayModel{providerAddr, modelID}
	if err := p.nearClient.Prepare(ctx, descriptor.Upstream, p.relayRoutes(ctx, providerURL, common.Hash{})); err != nil {
		p.relayFailures.Store(key, time.Now())
		return false, err
	}
	p.relayFailures.Delete(key)
	return true, nil
}

// InitiateManualSession is InitiateSession for a caller that names no flow and
// opens the session itself with the approval. It asks for an ordinary session, and
// for a relayed one if the provider signs that it relays the model. NEAR is not
// verified here: that happens before the first prompt.
func (p *ProxyServiceSender) InitiateManualSession(ctx context.Context, user common.Address, provider common.Address, spend *big.Int, bidID common.Hash, providerURL string) (*msgs.SessionRes, error) {
	relay := ""
	res, err := p.InitiateSession(ctx, user, provider, spend, bidID, providerURL, relay)
	refused := err != nil && strings.Contains(err.Error(), nearRelayOnly)
	if p.nearClient != nil && (err == nil || refused) {
		// Neither answer settles it: the refusal is not signed, and the approval may
		// be one for a relayed session that someone on the way has held back.
		if relay, err = p.relayOfBid(ctx, providerURL, bidID, refused); err != nil {
			return nil, err
		}
		if refused || relay != "" {
			res, err = p.InitiateSession(ctx, user, provider, spend, bidID, providerURL, relay)
		}
	}
	if err != nil {
		return nil, err
	}
	// The caller comes back with the approval and nothing else.
	if err := p.sessionStorage.AddApproval(res.Approval, cmp.Or(relay, sessionrepo.TeeModeNone)); err != nil {
		return nil, fmt.Errorf("failed to note the approval: %w", err)
	}
	return res, nil
}

// relayOfBid returns nearrelay.Scheme if the provider signs that it relays the
// model of a bid, and empty if it does not. Without a refusal it is asked only
// about a model that it has relayed before.
func (p *ProxyServiceSender) relayOfBid(ctx context.Context, providerURL string, bidID common.Hash, refused bool) (string, error) {
	bid, err := p.sessionService.GetBidByID(ctx, bidID)
	if err != nil {
		return "", fmt.Errorf("failed to get the bid: %w", err)
	}
	if !refused && !p.hasRelayRecord(bid.Provider, bid.ModelAgentId) {
		return "", nil
	}
	// Asked afresh: the provider may have moved the model since it last answered.
	p.relayDescriptors.Delete(relayModel{bid.Provider, bid.ModelAgentId})
	descriptor, err := p.describeRelay(ctx, providerURL, bid.Provider, bid.ModelAgentId)
	if err != nil {
		return "", err
	}
	return descriptor.Scheme, nil
}

// ApprovalTeeMode returns the TEE mode of a session that is opened with an
// approval from InitiateManualSession, and empty for any other approval.
func (p *ProxyServiceSender) ApprovalTeeMode(approval []byte) string {
	teeMode, err := p.sessionStorage.GetApproval(approval)
	if err != nil {
		p.log.Errorf("%s", err)
	}
	return teeMode
}

// RelayFailedRecently reports whether NEAR could not be verified through the
// provider a short while ago. Finding that out can take minutes.
func (p *ProxyServiceSender) RelayFailedRecently(providerAddr common.Address, modelID common.Hash) bool {
	at, ok := p.relayFailures.Load(relayModel{providerAddr, modelID})
	return ok && time.Since(at.(time.Time)) < relayMemoryTTL
}

// hasRelayRecord reports whether the provider once signed that it relays the
// model. If that cannot be read it counts as yes, which at worst refuses a
// prompt instead of sending it in the wrong way.
func (p *ProxyServiceSender) hasRelayRecord(providerAddr common.Address, modelID common.Hash) bool {
	held, err := p.sessionStorage.HasRelayRecord(providerAddr.Hex(), modelID.Hex())
	if err != nil {
		p.log.Errorf("%s", err)
		return true
	}
	return held
}

// isRelayed reports whether content of the session may leave only through a
// NEAR relay. The mode is empty when this node did not store it: the session was
// opened elsewhere, or the open failed after the transaction.
func (p *ProxyServiceSender) isRelayed(session *sessionrepo.SessionModel) bool {
	if session.TeeMode() == "" {
		return p.hasRelayRecord(session.ProviderAddr(), session.ModelID())
	}
	return session.TeeMode() == nearrelay.Scheme
}

// describeRelay returns the provider's signed answer on how it serves the model.
// Only a relay is remembered, so a signed "no" is always a fresh one. It is also
// recorded, for good: from then on only the provider's signed word takes the model
// back to the other flow, also after a restart.
func (p *ProxyServiceSender) describeRelay(ctx context.Context, providerURL string, providerAddr common.Address, modelID common.Hash) (*msgs.RelayDescriptor, error) {
	key := relayModel{providerAddr, modelID}
	if known, ok := p.relayDescriptors.Load(key); ok {
		if known := known.(rememberedDescriptor); time.Since(known.at) < relayMemoryTTL {
			return known.descriptor, nil
		}
	}

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}
	req, err := p.morRPC.RelayDescribeRequest(relayRequestID(ctx), nonce, modelID)
	if err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}
	res, _, err := p.rpcRequestWithReadTimeout(providerURL, req, relayDescribeTimeout, relayDescribeMaxBytes)
	if err != nil {
		return nil, lib.WrapError(ErrRelayDescribe, err)
	}
	if res.Error != nil {
		return nil, lib.WrapError(ErrRelayDescribe, errors.New(res.Error.Message))
	}
	if res.Result == nil {
		return nil, lib.WrapError(ErrRelayDescribe, ErrEmpty)
	}

	var signed msgs.RelayDescribeRes
	if err := json.Unmarshal(*res.Result, &signed); err != nil {
		return nil, lib.WrapError(ErrRelayDescribe, err)
	}
	signer, err := p.authorizedSigner(ctx, providerAddr)
	if err != nil {
		return nil, lib.WrapError(ErrRelayDescribe, err)
	}
	// Checked over the bytes as received, so a field that this version does not
	// know does not matter.
	if !lib.VerifySignatureAddr(signed.Describe, signed.Signature, signer) {
		return nil, lib.WrapError(ErrRelayDescribe, ErrInvalidSig)
	}

	var descriptor msgs.RelayDescriptor
	if err := json.Unmarshal(signed.Describe, &descriptor); err != nil {
		return nil, lib.WrapError(ErrRelayDescribe, err)
	}
	if !bytes.Equal(descriptor.Nonce, nonce) || descriptor.ModelID != modelID {
		return nil, lib.WrapError(ErrRelayDescribe, errors.New("it answers another request"))
	}
	if descriptor.Scheme != "" && descriptor.Scheme != nearrelay.Scheme {
		return nil, lib.WrapError(ErrRelayDescribe, errors.New("unknown relay scheme"))
	}
	if descriptor.Scheme == nearrelay.Scheme {
		if err := p.sessionStorage.AddRelayRecord(providerAddr.Hex(), modelID.Hex()); err != nil {
			return nil, fmt.Errorf("failed to note the relay: %w", err)
		}
		p.relayDescriptors.Store(key, rememberedDescriptor{&descriptor, time.Now()})
	}
	return &descriptor, nil
}

// sendRelayedPrompt sends a chat completion through the provider's NEAR relay.
// The receipt of the reply is checked after it was delivered. Until then the
// next prompt of the session waits, so that none is sent after a wrong receipt.
func (p *ProxyServiceSender) sendRelayedPrompt(ctx context.Context, sessionID common.Hash, provider *storages.User, prompt *gcs.OpenAICompletionRequestExtra, cb gcs.CompletionCallback) error {
	if p.nearClient == nil {
		return ErrNoRelaySupport
	}
	log := p.log.With("request_id", lib.RequestIDFromContext(ctx), "session_id", sessionID.Hex())

	// An HTTP prompt comes with its gin context, which does not end when the
	// caller goes away, and then serves another request. Its request's context
	// ends and is not reused.
	if request, ok := ctx.Value(gin.ContextRequestKey).(*http.Request); ok {
		ctx = request.Context()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := p.sessionSema.Acquire(ctx, sessionID); err != nil {
		return fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	settling := false
	defer func() {
		if !settling {
			p.sessionSema.Release(sessionID)
		}
	}()

	// Read again: the receipt of the last reply may have been checked meanwhile.
	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return ErrSessionNotFound
	}
	if _, receipt := session.LastReply(); receipt == nearrelay.ReceiptFailed {
		return ErrReceiptFailed
	}
	descriptor, err := p.describeRelay(ctx, provider.Url, session.ProviderAddr(), session.ModelID())
	if err != nil {
		return lib.WrapError(ErrProvider, err)
	}
	if descriptor.Scheme == "" {
		return ErrRelayEnded
	}

	var (
		promptTokens           = lib.CountPromptTokens(prompt.Messages)
		start                  = time.Now()
		arrived                = false
		ttftMs, outputTokens   int
		content, reasoningText strings.Builder
	)
	save := func() {
		if err := p.sessionRepo.SaveSession(context.Background(), session); err != nil {
			log.Errorf("failed to save a relayed session: %s", err)
		}
	}
	client, settle := p.nearClient.Chat(sessionID, descriptor.Upstream, p.relayRoutes(ctx, provider.Url, sessionID))
	engine := aiengine.NewOpenAIEngine(descriptor.Upstream, nearrelay.ChatCompletionsURL, "", nil, 0, p.log, client)
	relayed := *prompt // the adapter writes its model name into the request
	err = engine.Prompt(ctx, &relayed, func(ctx context.Context, completion gcs.Chunk, engineErr *gcs.AiEngineErrorResponse) error {
		if engineErr != nil {
			return cb(ctx, nil, engineErr)
		}
		if !arrived {
			arrived = true
			ttftMs = int(time.Since(start).Milliseconds())
			// Now, so that nobody takes the last reply's receipt for this one's.
			session.SetLastReply(descriptor.Upstream, "", relayReceiptPending)
			save()
		}
		// The same bytes that a provider sends for a chunk it has read itself.
		raw, err := json.Marshal(completion.Data())
		if err != nil {
			return lib.WrapError(ErrMarshalFailed, err)
		}
		chunk, tokens, _, err := p.processAIResponse("chat_completion", raw, nil, promptTokens, &content, &reasoningText)
		if err != nil {
			return err
		}
		if tokens > 0 { // the end marker after the last count has none
			outputTokens = tokens
		}
		return cb(ctx, chunk, nil)
	})
	if err != nil {
		err = lib.WrapError(ErrProvider, err)
	}
	if !arrived {
		return err
	}

	if err == nil {
		seconds := max(int(time.Since(start).Seconds()), 1)
		session.AddStats(outputTokens*1000/seconds, ttftMs, promptTokens, outputTokens)
		save()
	}
	settling = true
	go func() {
		defer p.sessionSema.Release(sessionID)
		// Not the prompt's context: that one ends, and is reused, with the request.
		reply := settle(context.Background())
		session.SetLastReply(descriptor.Upstream, reply.ID, reply.Receipt)
		save()
	}()
	return err
}

// SessionTee returns how the session was opened and, for one served through a
// NEAR relay, what is known about its last reply.
func (p *ProxyServiceSender) SessionTee(ctx context.Context, sessionID common.Hash) (*SessionTeeRes, error) {
	// A receipt check holds the session until its result is stored, so a receipt
	// still pending on a free session is one whose check a restart has cut off.
	free := p.sessionSema.TryAcquire(sessionID)
	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if free {
		p.sessionSema.Release(sessionID)
	}
	if err != nil {
		return nil, ErrSessionNotFound
	}
	res := &SessionTeeRes{TeeMode: session.TeeMode(), ServedModel: session.ServedModel()}
	if p.isRelayed(session) { // also one whose mode is not stored
		res.TeeMode = nearrelay.Scheme
	}
	if id, receipt := session.LastReply(); receipt != "" {
		if free && receipt == relayReceiptPending {
			receipt = nearrelay.ReceiptUnverified
		}
		res.LastReply = &SessionTeeReply{ID: id, Receipt: receipt}
	}
	return res, nil
}

// relayRoutes returns the ways to the outside that the provider gives. Without a
// session there is only the one that carries no key of the provider.
func (p *ProxyServiceSender) relayRoutes(ctx context.Context, providerURL string, sessionID common.Hash) nearrelay.Routes {
	requestID := relayRequestID(ctx)
	routes := nearrelay.Routes{
		Anonymous: &relayRoundTripper{
			providerURL: providerURL,
			wait:        relayAnonymousTimeout,
			request: func(body []byte) (*msgs.RPCMessage, error) {
				return p.morRPC.RelayRequest(requestID, body)
			},
		},
	}
	if sessionID != (common.Hash{}) {
		routes.InSession = &relayRoundTripper{
			providerURL: providerURL,
			wait:        p.cnodePnodeTimeout * time.Duration(p.cnodePnodeMaxRetries+1),
			request: func(body []byte) (*msgs.RPCMessage, error) {
				prKey, err := p.privateKey.GetPrivateKey()
				if err != nil {
					return nil, ErrMissingPrKey
				}
				return p.morRPC.SessionRelayRequest(sessionID, body, prKey, requestID)
			},
		}
	}
	return routes
}

func relayRequestID(ctx context.Context) string {
	if requestID := lib.RequestIDFromContext(ctx); requestID != "" {
		return requestID
	}
	return lib.GenerateRequestID()
}

// relayRoundTripper carries one OHTTP request per connection to the provider and
// brings back the answer as it arrives. Nothing but the body is passed on, and
// nothing is ever sent twice.
type relayRoundTripper struct {
	providerURL string
	wait        time.Duration // until the first frame of the answer; 0 is no limit
	request     func(body []byte) (*msgs.RPCMessage, error)
}

func (rt *relayRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != nearrelay.OHTTPURL {
		return nil, errors.New("a NEAR relay carries OHTTP requests only")
	}
	defer req.Body.Close()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	msg, err := rt.request(body)
	if err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}

	ctx := req.Context()
	conn, stop, err := relayDial(ctx, rt.providerURL, msg, rt.wait)
	if err != nil {
		return nil, err
	}
	answer := &relayAnswer{ctx: ctx, conn: conn, stop: stop, frames: newRelayFrames(conn)}

	first, err := answer.next()
	if err == nil && first.Status == 0 {
		err = errors.New("the answer carries no status")
	}
	if err != nil {
		_ = answer.Close()
		return nil, lib.WrapError(ErrProvider, err)
	}
	_ = conn.SetDeadline(time.Time{})

	res := &http.Response{
		Status:     fmt.Sprintf("%d %s", first.Status, http.StatusText(first.Status)),
		StatusCode: first.Status,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}
	if first.Status != http.StatusOK {
		_ = answer.Close()
		return res, nil
	}
	res.Header.Set("Content-Type", "message/ohttp-chunked-res")
	res.ContentLength = -1
	res.Body = answer
	return res, nil
}

// relayAnswer is the body of a relayed answer. It ends where the provider closes
// the connection; whether the answer is complete is for OHTTP to tell.
type relayAnswer struct {
	ctx    context.Context
	conn   net.Conn
	stop   func() bool
	frames *relayFrames
	rest   []byte
}

func (a *relayAnswer) Read(buf []byte) (int, error) {
	for len(a.rest) == 0 {
		frame, err := a.next()
		if err != nil {
			return 0, err
		}
		a.rest = frame.Chunk
	}
	n := copy(buf, a.rest)
	a.rest = a.rest[n:]
	return n, nil
}

func (a *relayAnswer) next() (msgs.RelayFrame, error) {
	var frame msgs.RelayFrame
	err := a.frames.next(&frame)
	if err != nil && a.ctx.Err() != nil {
		err = a.ctx.Err() // it closed the connection
	}
	return frame, err
}

func (a *relayAnswer) Close() error {
	a.stop()
	return a.conn.Close()
}

// relayFrames reads the results that a provider sends one after another.
type relayFrames struct {
	limit   *io.LimitedReader
	decoder *json.Decoder
}

func newRelayFrames(conn net.Conn) *relayFrames {
	limit := &io.LimitedReader{R: conn}
	return &relayFrames{limit: limit, decoder: json.NewDecoder(limit)}
}

// next reads one result. It returns io.EOF if the provider closed the connection
// after the result before.
func (f *relayFrames) next(result any) error {
	f.limit.N = relayFrameMaxBytes
	var res msgs.RpcResponse
	if err := f.decoder.Decode(&res); err != nil {
		return err
	}
	if res.Error != nil {
		return fmt.Errorf("provider error: %s", res.Error.Message)
	}
	if res.Result == nil {
		return ErrEmpty
	}
	return json.Unmarshal(*res.Result, result)
}

// relayDial connects to the provider and sends it one request. The connection has
// a deadline that wait sets for the request and the first answer, and is closed
// when ctx ends, unless stop was called before.
func relayDial(ctx context.Context, providerURL string, msg *msgs.RPCMessage, wait time.Duration) (conn net.Conn, stop func() bool, err error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, nil, lib.WrapError(ErrMarshalFailed, err)
	}
	dialer := net.Dialer{Timeout: TIMEOUT_TO_ESTABLISH_CONNECTION}
	conn, err = dialer.DialContext(ctx, "tcp", providerURL)
	if err != nil {
		return nil, nil, lib.WrapError(ErrConnectProvider, err)
	}
	stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	if wait > 0 {
		_ = conn.SetDeadline(time.Now().Add(wait))
	}
	if _, err := conn.Write(raw); err != nil {
		stop()
		_ = conn.Close()
		return nil, nil, lib.WrapError(ErrWriteProvider, err)
	}
	return conn, stop, nil
}
