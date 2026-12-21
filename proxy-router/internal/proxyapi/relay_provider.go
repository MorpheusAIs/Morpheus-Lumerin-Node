package proxyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/aiengine"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/config"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	m "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"
	"github.com/ethereum/go-ethereum/common"
)

// The provider side of a NEAR relay. The consumer verifies NEAR and encrypts to
// it, and this node forwards bytes it cannot read. It neither verifies NEAR nor
// sees an error that NEAR answers inside OHTTP.
//
// Only a NEAR model whose model has the tee tag on chain is served this way. A
// NEAR model without the tag is an ordinary model: the node reads its content
// and sends it to NEAR with the NEAR key, without NEAR's encryption.

const (
	// relayFrameSize is the largest piece of an answer sent in one frame.
	relayFrameSize = 32 * 1024
	// relayAnonymousTimeout bounds one network.relay, relaySessionTimeout one
	// session.relay.
	relayAnonymousTimeout = time.Minute
	relaySessionTimeout   = 30 * time.Minute

	// teeTagTTL is how long a reading of a model's tags is used. A session
	// request reads them again in any case. After a read that failed, the next
	// one waits teeTagRetry. teeTagReadTimeout bounds one read.
	teeTagTTL         = 10 * time.Minute
	teeTagRetry       = 30 * time.Second
	teeTagReadTimeout = 3 * time.Second

	// nearRelayOnly is how a consumer tells ErrNearRelayOnly from other refusals,
	// so released versions depend on these words.
	nearRelayOnly = "served only through a NEAR relay"
)

var (
	// ErrNearRelayOnly refuses everything a model served only through a NEAR
	// relay must not be used for: its content would arrive in the clear.
	ErrNearRelayOnly  = errors.New("this model is " + nearRelayOnly + ": open a new session with a MorpheusUI or proxy-router release that supports NEAR")
	ErrNotNearRelay   = errors.New("this model is not served through a NEAR relay")
	ErrNoNearRelay    = errors.New("this provider serves no NEAR relay model")
	ErrModelNotServed = errors.New("this provider has no such model in its models-config")
)

// newRelayClient returns the client for every request to NEAR. It follows no
// redirect: the key and the relayed bytes go to the compiled URL or nowhere.
func newRelayClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// relayOnlyModels returns the models of the live models config that this node
// serves only through a NEAR relay. It answers at once from the tags it has
// read, and a model whose tags it has not read yet counts as relay-only. The
// pong uses it, so it never waits for the chain.
func (s *ProxyReceiver) relayOnlyModels(ctx context.Context) map[common.Hash]config.ModelConfig {
	if s.modelConfigLoader == nil {
		return nil
	}
	models := make(map[common.Hash]config.ModelConfig)
	ids, cfgs := s.modelConfigLoader.GetAll()
	for i, cfg := range cfgs {
		if cfg.ApiType == aiengine.API_TYPE_NEAR_RELAY && s.teeTagged(ctx, ids[i], teeTagTTL, false) {
			models[ids[i]] = cfg
		}
	}
	return models
}

// relayOnly returns the models-config entry of a model that this node serves
// only through a NEAR relay. That is a NEAR model whose model has the tee tag on
// chain, or whose tags cannot be read. It waits for a due read of the tags until
// ctx ends. With fresh the tags are read again even if a reading is in use, so
// that a tee tag added on chain counts at once.
func (s *ProxyReceiver) relayOnly(ctx context.Context, modelID common.Hash, fresh bool) (config.ModelConfig, bool) {
	cfg, ok := s.configuredModel(modelID)
	if !ok || cfg.ApiType != aiengine.API_TYPE_NEAR_RELAY {
		return config.ModelConfig{}, false
	}
	maxAge := teeTagTTL
	if fresh {
		maxAge = 0
	}
	return cfg, s.teeTagged(ctx, modelID, maxAge, true)
}

// isNearModel reports whether models-config serves the model from NEAR, with
// or without the relay. Such a model has no SecretVM backend.
func (s *ProxyReceiver) isNearModel(modelID common.Hash) bool {
	cfg, ok := s.configuredModel(modelID)
	return ok && cfg.ApiType == aiengine.API_TYPE_NEAR_RELAY
}

// teeTagged reports whether the model has the tee tag on chain. A model whose
// tags were never read counts as tagged.
func (s *ProxyReceiver) teeTagged(ctx context.Context, modelID common.Hash, maxAge time.Duration, wait bool) bool {
	tee, known := s.teeTags.read(ctx, s.modelTagsProvider, modelID, maxAge, wait)
	return tee || !known
}

// teeTagCache remembers for every model whether its tags carry the tee tag. It
// is safe for concurrent use, and its zero value is empty.
type teeTagCache struct {
	mu       sync.Mutex
	readings map[common.Hash]teeTagReading
}

type teeTagReading struct {
	tee     bool
	known   bool          // tee comes from a read
	at      time.Time     // of that read
	failed  time.Time     // of the last read that failed
	pending chan struct{} // closed when the read under way ends; nil without one
}

// read returns whether the model's tags carry the tee tag, and whether that is
// known. A reading is used for maxAge, and an earlier one counts when a new
// read fails. One read of a model runs at a time, apart from the request that
// starts it: a request that ends early, for example because the peer closed
// the connection, cannot cut it short. With wait, read waits for a read when
// its reading is older than maxAge, until ctx ends. Otherwise it answers at once
// from the last reading.
func (c *teeTagCache) read(ctx context.Context, provider ModelTagsProvider, modelID common.Hash, maxAge time.Duration, wait bool) (tee, known bool) {
	if provider == nil {
		return false, false
	}
	c.mu.Lock()
	r := c.readings[modelID]
	now := time.Now()
	fresh := r.known && now.Sub(r.at) < maxAge
	if r.pending == nil && !fresh && now.Sub(r.failed) >= teeTagRetry {
		if c.readings == nil {
			c.readings = make(map[common.Hash]teeTagReading)
		}
		r.pending = make(chan struct{})
		c.readings[modelID] = r
		go c.update(context.WithoutCancel(ctx), provider, modelID, now, r.pending)
	}
	c.mu.Unlock()

	if !wait || fresh || r.pending == nil {
		return r.tee, r.known
	}
	select {
	case <-r.pending:
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r = c.readings[modelID]
	return r.tee, r.known
}

// update reads the tags of a model and records the reading. A read that fails
// keeps the earlier reading.
func (c *teeTagCache) update(ctx context.Context, provider ModelTagsProvider, modelID common.Hash, start time.Time, pending chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, teeTagReadTimeout)
	defer cancel()
	tags, err := provider.GetModelTags(ctx, modelID)

	c.mu.Lock()
	r := c.readings[modelID]
	r.failed, r.pending = start, nil
	if err == nil {
		r = teeTagReading{tee: hasTeeTag(tags), known: true, at: start}
	}
	c.readings[modelID] = r
	c.mu.Unlock()
	close(pending)
}

// configuredModel returns the models-config entry of a model.
func (s *ProxyReceiver) configuredModel(modelID common.Hash) (config.ModelConfig, bool) {
	if s.modelConfigLoader == nil {
		return config.ModelConfig{}, false
	}
	ids, cfgs := s.modelConfigLoader.GetAll()
	if i := slices.Index(ids, modelID); i >= 0 {
		return cfgs[i], true
	}
	return config.ModelConfig{}, false
}

// withRelayMarks marks in the pong every model that this node serves only
// through a NEAR relay: RelayStatus repeats its status, which stays the real
// one. A consumer that can use the relay opens the session through it. A
// consumer that knows nothing of relays asks for an ordinary session, which
// this node refuses.
func (s *ProxyReceiver) withRelayMarks(ctx context.Context, reports []system.ModelHealthReport) []system.ModelHealthReport {
	unreported := s.relayOnlyModels(ctx)
	out := make([]system.ModelHealthReport, 0, len(reports)+len(unreported))
	for _, report := range reports {
		id := common.HexToHash(report.ModelID)
		if _, ok := unreported[id]; ok {
			report.RelayStatus = report.Status
			delete(unreported, id)
		}
		out = append(out, report)
	}
	// Health checks are off, or have not reached the model yet. The row tells
	// consumers of the relay; the model was never checked.
	for id := range unreported {
		out = append(out, system.ModelHealthReport{
			ModelID:     id.Hex(),
			Status:      system.ModelHealthStatusSkipped,
			RelayStatus: system.ModelHealthStatusSkipped,
		})
	}
	return out
}

// networkRelayDescribe answers, signed, whether this provider relays a model to
// NEAR and under which NEAR model id.
func (s *MORRPCController) networkRelayDescribe(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.RelayDescribeReq
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}
	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	// A signed "no" sends the consumer on in the ordinary way, so it is given only
	// for a model that this node serves. A node can lose the entry of its NEAR model,
	// for example when models-config cannot be read.
	if _, ok := s.service.configuredModel(req.ModelID); !ok {
		return ErrModelNotServed
	}
	descriptor := m.RelayDescriptor{Nonce: req.Nonce, ModelID: req.ModelID}
	if cfg, ok := s.service.relayOnly(ctx, req.ModelID, false); ok {
		descriptor.Scheme = nearrelay.Scheme
		descriptor.Upstream = cfg.ModelName
	}

	res, err := s.morRpc.RelayDescribeResponse(msg.ID, s.prKey, descriptor)
	if err != nil {
		sourceLog.Error(err)
		return err
	}
	return sendResponse(res)
}

// networkRelay forwards an OHTTP request without the provider's key. The
// consumer verifies NEAR with it, mostly before a session exists.
func (s *MORRPCController) networkRelay(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	if len(s.service.relayOnlyModels(ctx)) == 0 {
		return ErrNoNearRelay
	}
	var req m.RelayReq
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}
	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	ctx, cancel := context.WithTimeout(ctx, relayAnonymousTimeout)
	defer cancel()
	_, err := s.relayToNear(ctx, msg, req.Body, "", sendResponse, sourceLog)
	return err
}

// sessionRelay forwards an OHTTP request with the key of the session's model: a
// chat, or the fetch of its receipt. They look the same from here.
func (s *MORRPCController) sessionRelay(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionRelayReq
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}
	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}
	sourceLog = sourceLog.With("session_id", req.SessionID.Hex())

	session, err := s.activeSession(ctx, req.SessionID)
	if err != nil {
		return err
	}
	_, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}
	sig := req.Signature
	req.Signature = lib.HexString{}
	if !s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog) {
		return errors.New("invalid signature")
	}
	cfg, ok := s.service.relayOnly(ctx, session.ModelID(), false)
	if !ok {
		return ErrNotNearRelay
	}

	if err := s.sessionSema.Acquire(ctx, req.SessionID); err != nil {
		return fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer s.sessionSema.Release(req.SessionID)

	ctx, cancel := context.WithTimeout(ctx, relaySessionTimeout)
	defer cancel()
	start := time.Now()
	meter, err := s.relayToNear(ctx, msg, req.Body, cfg.ApiKey, sendResponse, sourceLog)
	if err != nil {
		return err
	}

	// The answer is delivered: what fails from here on is only logged.
	s.service.recordActivity(ctx, session, start.Unix(), sourceLog)
	if tpsScaled1000, ttftMs, ok := meter.sample(time.Now()); ok {
		session.AddStats(tpsScaled1000, ttftMs, 0, 0)
		if err := s.sessionRepo.SaveSession(ctx, session); err != nil {
			sourceLog.Warnf("failed to save session stats: %s", err)
		}
	}
	return nil
}

// relayToNear posts an OHTTP request to NEAR and passes the answer on as it
// arrives: the status first, then every piece that is read. An answer other
// than 200 is the status alone. apiKey is empty for an anonymous request.
func (s *MORRPCController) relayToNear(ctx context.Context, msg m.RPCMessage, body []byte, apiKey string, sendResponse SendResponse, sourceLog lib.ILogger) (*relayMeter, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, nearrelay.OHTTPURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Keeps the transport from sending a chat again that NEAR may have begun.
	req.GetBody = nil
	req.Header.Set("Content-Type", "message/ohttp-chunked-req")
	req.Header.Set("Incremental", "?1")
	req.Header.Set("Accept-Encoding", "identity")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	start := time.Now()
	meter := newRelayMeter(start)
	res, err := s.relayClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("NEAR did not answer: %w", err)
	}
	defer res.Body.Close()

	received := 0
	defer func() {
		sourceLog.Infof("%s: NEAR answered %d, %d bytes sent, %d received in %s", msg.Method, res.StatusCode, len(body), received, time.Since(start).Round(time.Millisecond))
	}()

	send := func(frame m.RelayFrame) error {
		response, err := s.morRpc.RelayFrameResponse(msg.ID, frame)
		if err != nil {
			return err
		}
		return sendResponse(response)
	}
	if err := send(m.RelayFrame{Status: res.StatusCode}); err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return meter, nil
	}
	piece := make([]byte, relayFrameSize)
	for {
		n, readErr := res.Body.Read(piece)
		if n > 0 {
			received += n
			meter.add(piece[:n], time.Now())
			if err := send(m.RelayFrame{Chunk: piece[:n]}); err != nil {
				return nil, err
			}
		}
		if readErr == io.EOF {
			return meter, nil
		}
		if readErr != nil {
			return nil, fmt.Errorf("NEAR's answer broke off: %w", readErr)
		}
	}
}

const (
	// ohttpNonceSize is the length of the nonce that an OHTTP answer begins with.
	ohttpNonceSize = 16
	// relayMinDataChunk is below every encrypted stream event and above header
	// fields and the end marker of a stream.
	relayMinDataChunk = 128
	// relayMinCompletion is above a receipt and an error, and below the
	// encrypted completion of one word.
	relayMinCompletion = 1 << 10
	// An encrypted stream event takes about 1.2 KiB. The chunks of an answer in
	// one piece take up to 16 KiB, and there are two of them, one for the header
	// fields, if it is short.
	relayMaxEventSize   = 4 << 10
	relayMinEventChunks = 3
	// An answer in one piece has about 1300 bytes around its text, and 8 bytes
	// for a token of 4 letters.
	relayPieceOverhead = 1300
	relayBytesPerToken = 8
)

// relayMeter estimates the speed of an answer that this node cannot read. After
// the nonce an OHTTP answer is a row of chunks, each behind its length as a QUIC
// varint, and NEAR sends one per stream event. So the chunks that are long
// enough to hold an event stand for tokens. An answer that was not streamed has
// no events, and its length stands for them.
type relayMeter struct {
	start time.Time

	skip        uint64 // bytes until the next length
	length      uint64 // the length as far as it is read
	lengthBytes int    // bytes of it still to come
	ended       bool

	chunks      int
	bytes       int // in these chunks
	first, last time.Time
}

func newRelayMeter(start time.Time) *relayMeter {
	return &relayMeter{start: start, skip: ohttpNonceSize}
}

func (r *relayMeter) add(piece []byte, now time.Time) {
	for len(piece) > 0 && !r.ended {
		if r.skip > 0 {
			n := min(r.skip, uint64(len(piece)))
			r.skip -= n
			piece = piece[n:]
			continue
		}

		if r.lengthBytes == 0 {
			// The two high bits say how many bytes the length takes.
			r.lengthBytes = 1 << (piece[0] >> 6)
			r.length = uint64(piece[0] & 0x3f)
		} else {
			r.length = r.length<<8 | uint64(piece[0])
		}
		piece = piece[1:]
		r.lengthBytes--
		if r.lengthBytes > 0 {
			continue
		}

		r.skip = r.length
		r.ended = r.length == 0 // the final chunk, which runs to the end
		if r.length > relayMinDataChunk {
			r.chunks++
			r.bytes += int(r.length)
			r.last = now
			if r.chunks == 1 {
				r.first = now
			}
		}
	}
}

// sample returns the statistics of a completion. Every completion gives them,
// because a session without any is reported to the chain with a speed of 0. A
// receipt and an error give none.
func (r *relayMeter) sample(end time.Time) (tpsScaled1000, ttftMs int, ok bool) {
	if r.bytes < relayMinCompletion {
		return 0, 0, false
	}
	tokens := r.chunks
	atOnce := r.last.Sub(r.first) < time.Second
	if atOnce && (r.chunks < relayMinEventChunks || r.bytes/r.chunks >= relayMaxEventSize) {
		tokens = max((r.bytes-relayPieceOverhead)/relayBytesPerToken, 1)
	}
	seconds := max(int(end.Unix()-r.start.Unix()), 1)
	return tokens * 1000 / seconds, int(r.first.Sub(r.start).Milliseconds()), true
}
