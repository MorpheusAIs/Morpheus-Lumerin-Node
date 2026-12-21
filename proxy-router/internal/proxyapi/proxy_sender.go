package proxyapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/interfaces"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	msgs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/storages"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin/binding"
)

var (
	ErrMissingPrKey     = fmt.Errorf("missing private key")
	ErrCreateReq        = fmt.Errorf("failed to create request")
	ErrProvider         = fmt.Errorf("provider request failed")
	ErrTeeAttestation   = fmt.Errorf("p-node tee attestation failed")
	ErrInvalidSig       = fmt.Errorf("received invalid signature from provider")
	ErrFailedStore      = fmt.Errorf("failed store user")
	ErrInvalidResponse  = fmt.Errorf("invalid response")
	ErrResponseErr      = fmt.Errorf("response error")
	ErrDecrFailed       = fmt.Errorf("failed to decrypt ai response chunk")
	ErrMarshalFailed    = fmt.Errorf("failed to marshal response")
	ErrDecode           = fmt.Errorf("failed to decode response")
	ErrSessionNotFound  = fmt.Errorf("session not found")
	ErrSessionExpired   = fmt.Errorf("session expired")
	ErrProviderNotFound = fmt.Errorf("provider not found")
	ErrEmpty            = fmt.Errorf("empty result and no error")
	ErrConnectProvider  = fmt.Errorf("failed to connect to provider")
	ErrWriteProvider    = fmt.Errorf("failed to write to provider")
	ErrCapabilities     = fmt.Errorf("failed to query provider capabilities")
)

// capabilitiesTTL bounds how long a consumer trusts a cached provider
// capability set before asking again. Capabilities are also refreshed on every
// session open, so this only matters for long-lived sessions across a provider
// upgrade.
const capabilitiesTTL = 10 * time.Minute

const (
	TimeoutPingDefault = 5 * time.Second

	SENDER_AUDIO_STREAM_CHUNK_SIZE = 1 * 1024 * 1024 // 1mb chunks for audio streaming
)

type ProxyServiceSender struct {
	chainID                   *big.Int
	privateKey                interfaces.PrKeyProvider
	logStorage                *lib.Collection[*interfaces.LogStorage]
	sessionStorage            *storages.SessionStorage
	sessionRepo               *sessionrepo.SessionRepositoryCached
	morRPC                    *msgs.MORRPCMessage
	sessionService            SessionService
	sessionSema               *SessionSemaphore // Limits to 1 concurrent request per session
	cnodePnodeTimeout         time.Duration     // Per-attempt timeout waiting for PNode first response
	cnodePnodeMaxRetries      int               // Max retries on read timeout from PNode (chat/embeddings)
	cnodePnodeAudioMaxRetries int               // Max retries on read timeout from PNode (audio)
	attestationVerifier       *attestation.Verifier
	authResolver              ProviderAuthResolver
	nearClient                nearrelay.Client // nil in a build that cannot use NEAR relays
	relayDescriptors          sync.Map         // map[relayModel]rememberedDescriptor
	relayFailures             sync.Map         // map[relayModel]time.Time, the last failed verification
	log                       lib.ILogger
}

func NewProxySender(chainID *big.Int, privateKey interfaces.PrKeyProvider, logStorage *lib.Collection[*interfaces.LogStorage], sessionStorage *storages.SessionStorage, sessionRepo *sessionrepo.SessionRepositoryCached, cnodePnodeTimeout time.Duration, cnodePnodeMaxRetries int, cnodePnodeAudioMaxRetries int, log lib.ILogger) *ProxyServiceSender {
	return &ProxyServiceSender{
		chainID:                   chainID,
		privateKey:                privateKey,
		logStorage:                logStorage,
		sessionStorage:            sessionStorage,
		sessionRepo:               sessionRepo,
		morRPC:                    msgs.NewMorRpc(),
		sessionSema:               NewSessionSemaphore(),
		cnodePnodeTimeout:         cnodePnodeTimeout,
		cnodePnodeMaxRetries:      cnodePnodeMaxRetries,
		cnodePnodeAudioMaxRetries: cnodePnodeAudioMaxRetries,
		log:                       log,
	}
}

func (p *ProxyServiceSender) SetSessionService(service SessionService) {
	p.sessionService = service
}

func (p *ProxyServiceSender) SetAttestationVerifier(v *attestation.Verifier) {
	p.attestationVerifier = v
}

func (p *ProxyServiceSender) SetProviderAuthResolver(r ProviderAuthResolver) {
	p.authResolver = r
}

// fetchCapabilities asks a provider for its signed optional-feature list.
// A legacy provider answers "unknown method"; that is reported as an empty
// list with no error, because it is a valid answer, not a failure.
func (p *ProxyServiceSender) fetchCapabilities(ctx context.Context, providerURL string, providerAddr common.Address) ([]string, error) {
	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, ErrMissingPrKey
	}

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}
	req, err := p.morRPC.CapabilitiesRequest("0", prKey, nonce)
	if err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}

	res, code, err := p.rpcRequest(providerURL, req)
	if err != nil {
		return nil, lib.WrapError(ErrProvider, fmt.Errorf("code: %d, error: %s", code, err))
	}
	if res.Error != nil {
		// Pre-capabilities provider: the method is unknown to it. Anything it
		// says here is unsigned, so the only thing we conclude is "legacy".
		p.log.Debugf("provider %s has no network.capabilities (%s)", providerAddr.Hex(), res.Error.Message)
		return []string{}, nil
	}
	if res.Result == nil {
		return nil, lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.CapabilitiesRes
	if err := json.Unmarshal(*res.Result, &typedMsg); err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected CapabilitiesRes, got %s", res.Result))
	}
	if err := binding.Validator.ValidateStruct(typedMsg); err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, err)
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}
	signer, err := p.authorizedSigner(ctx, providerAddr)
	if err != nil {
		return nil, lib.WrapError(ErrInvalidSig, err)
	}
	if !p.morRPC.VerifySignatureAddr(typedMsg, signature, signer, p.log) {
		return nil, ErrInvalidSig
	}
	if !bytes.Equal(typedMsg.Nonce, nonce) {
		return nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("capabilities nonce mismatch"))
	}
	return typedMsg.Capabilities, nil
}

// refreshProviderCapabilities fetches and caches a provider's capabilities on
// its stored record when the cache is missing or older than capabilitiesTTL.
// The record is updated in place and persisted.
func (p *ProxyServiceSender) refreshProviderCapabilities(ctx context.Context, provider *storages.User, force bool) error {
	fresh := provider.CapabilitiesAt > 0 && time.Since(time.Unix(provider.CapabilitiesAt, 0)) < capabilitiesTTL
	if fresh && !force {
		return nil
	}
	caps, err := p.fetchCapabilities(ctx, provider.Url, common.HexToAddress(provider.Addr))
	if err != nil {
		return lib.WrapError(ErrCapabilities, err)
	}
	provider.Capabilities = caps
	provider.CapabilitiesAt = time.Now().Unix()
	if err := p.sessionStorage.AddUser(provider); err != nil {
		return lib.WrapError(ErrFailedStore, err)
	}
	return nil
}

// hasCapability reports whether a provider capability list contains cap.
func hasCapability(caps []string, cap string) bool {
	for _, c := range caps {
		if c == cap {
			return true
		}
	}
	return false
}

// decidePromptEncryption reports whether content to a provider is encrypted,
// given its capability list (or a failed lookup, capsErr != nil). Consumer ->
// provider content is ECIES-encrypted to the provider's key when the provider
// advertises CapPromptEncryptionECIES, mirroring the scheme already used for
// provider -> consumer content; otherwise it is sent as before.
func (p *ProxyServiceSender) decidePromptEncryption(providerAddr string, caps []string, capsErr error) bool {
	if capsErr != nil {
		p.log.Debugf("provider %s: %s; sending content unencrypted", providerAddr, capsErr)
		return false
	}
	if hasCapability(caps, msgs.CapPromptEncryptionECIES) {
		return true
	}
	p.log.Debugf("provider %s does not support prompt encryption; sending content unencrypted", providerAddr)
	return false
}

// promptEncryptionFor decides whether content to a known provider is
// encrypted, refreshing its cached capabilities when stale.
func (p *ProxyServiceSender) promptEncryptionFor(ctx context.Context, provider *storages.User) bool {
	err := p.refreshProviderCapabilities(ctx, provider, false)
	return p.decidePromptEncryption(provider.Addr, provider.Capabilities, err)
}

// negotiatePromptEncryption is the first-contact variant used before a
// provider record exists (session open, re-registration): it fetches the
// capabilities and returns them for the caller to persist alongside the
// provider key. capsAt is zero when the lookup failed so the next use retries.
func (p *ProxyServiceSender) negotiatePromptEncryption(ctx context.Context, providerURL string, providerAddr common.Address) (caps []string, capsAt int64, encrypt bool) {
	caps, ferr := p.fetchCapabilities(ctx, providerURL, providerAddr)
	if ferr != nil {
		ferr = lib.WrapError(ErrCapabilities, ferr)
	} else {
		capsAt = time.Now().Unix()
	}
	encrypt = p.decidePromptEncryption(providerAddr.Hex(), caps, ferr)
	return caps, capsAt, encrypt
}

// authorizedSigner returns the address whose signature authenticates morrpc
// frames from providerAddr. With no resolver configured it falls back to the
// provider address itself (the original EOA-only behavior), so callers that do
// not wire a resolver are unaffected.
func (p *ProxyServiceSender) authorizedSigner(ctx context.Context, providerAddr common.Address) (common.Address, error) {
	if p.authResolver == nil {
		return providerAddr, nil
	}
	return p.authResolver.AuthorizedSigner(ctx, providerAddr)
}

func (p *ProxyServiceSender) Ping(ctx context.Context, providerURL string, providerAddr common.Address) (time.Duration, string, []system.ModelHealthReport, error) {
	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return 0, "", nil, ErrMissingPrKey
	}

	// check if context has timeout set
	if _, ok := ctx.Deadline(); !ok {
		subCtx, cancel := context.WithTimeout(ctx, TimeoutPingDefault)
		defer cancel()
		ctx = subCtx
	}

	nonce := make([]byte, 8)
	_, err = rand.Read(nonce)
	if err != nil {
		return 0, "", nil, lib.WrapError(ErrCreateReq, err)
	}

	msg, err := p.morRPC.PingRequest("0", prKey, nonce)
	if err != nil {
		return 0, "", nil, lib.WrapError(ErrCreateReq, err)
	}

	reqStartTime := time.Now()
	res, code, err := p.rpcRequest(providerURL, msg)
	if err != nil {
		return 0, "", nil, lib.WrapError(ErrProvider, fmt.Errorf("code: %d, msg: %v, error: %s", code, res, err))
	}
	pingDuration := time.Since(reqStartTime)
	if res.Error != nil {
		return pingDuration, "", nil, lib.WrapError(ErrResponseErr, fmt.Errorf("error: %v", res.Error.Message))
	}
	if res.Result == nil {
		return pingDuration, "", nil, lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.PongRes
	err = json.Unmarshal(*res.Result, &typedMsg)
	if err != nil {
		return pingDuration, "", nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected PongRes, got %s", res.Result))
	}

	err = binding.Validator.ValidateStruct(typedMsg)
	if err != nil {
		return pingDuration, "", nil, lib.WrapError(ErrInvalidResponse, err)
	}

	signature := typedMsg.Signature
	models := typedMsg.Models
	modelsSignature := typedMsg.ModelsSignature
	typedMsg.Signature = lib.HexString{}
	typedMsg.Models = nil // not part of the signed payload (see PongRes)
	typedMsg.ModelsSignature = nil

	signer, err := p.authorizedSigner(ctx, providerAddr)
	if err != nil {
		return pingDuration, "", nil, lib.WrapError(ErrInvalidSig, err)
	}
	if !p.morRPC.VerifySignatureAddr(typedMsg, signature, signer, p.log) {
		return pingDuration, "", nil, ErrInvalidSig
	}

	// A video guide sets how long a session the consumer pays for, so it is
	// used only when the provider signed the models it came in.
	if !pongModelsSigned(*res.Result, modelsSignature, signer) {
		for i := range models {
			models[i].Video = nil
		}
	}

	return pingDuration, typedMsg.Version, models, nil
}

// pongModelsSigned checks the models signature against the models bytes as
// received, so it holds whatever version either side encodes them with.
func pongModelsSigned(result json.RawMessage, signature lib.HexString, signer common.Address) bool {
	if len(signature) == 0 {
		return false
	}
	var raw struct {
		Models json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(result, &raw); err != nil || len(raw.Models) == 0 {
		return false
	}
	return lib.VerifySignatureAddr(raw.Models, signature, signer)
}

// EnsureProviderRegistered re-discovers provider URL + public key (via ping) and stores them in session storage.
// Mobile and other consumers use in-memory Badger: after process restart the on-chain session is still valid but
// [storages.SessionStorage] has no provider row, which would cause [ErrProviderNotFound] in validateSession.
func (p *ProxyServiceSender) EnsureProviderRegistered(ctx context.Context, providerAddr common.Address, providerURL string) error {
	if providerURL == "" {
		return fmt.Errorf("empty provider endpoint")
	}
	existing, err := p.sessionStorage.GetUser(providerAddr.Hex())
	if err != nil {
		return fmt.Errorf("error reading provider cache: %w", err)
	}
	if existing != nil {
		return nil
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return ErrMissingPrKey
	}

	nonce := make([]byte, 8)
	if _, err = rand.Read(nonce); err != nil {
		return lib.WrapError(ErrCreateReq, err)
	}
	msg, err := p.morRPC.PingRequest("0", prKey, nonce)
	if err != nil {
		return lib.WrapError(ErrCreateReq, err)
	}
	res, code, err := p.rpcRequest(providerURL, msg)
	if err != nil {
		return lib.WrapError(ErrProvider, fmt.Errorf("code: %d, msg: %v, error: %s", code, res, err))
	}
	if res.Error != nil {
		return lib.WrapError(ErrResponseErr, fmt.Errorf("error: %v", res.Error.Message))
	}
	if res.Result == nil {
		return lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.PongRes
	err = json.Unmarshal(*res.Result, &typedMsg)
	if err != nil {
		return lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected PongRes, got %s", res.Result))
	}
	err = binding.Validator.ValidateStruct(typedMsg)
	if err != nil {
		return lib.WrapError(ErrInvalidResponse, err)
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}
	typedMsg.Models = nil // not part of the signed payload (see PongRes)
	typedMsg.ModelsSignature = nil
	signer, err := p.authorizedSigner(ctx, providerAddr)
	if err != nil {
		return lib.WrapError(ErrInvalidSig, err)
	}
	if !p.morRPC.VerifySignatureAddr(typedMsg, signature, signer, p.log) {
		return ErrInvalidSig
	}

	paramsBytes, err := json.Marshal(typedMsg)
	if err != nil {
		return lib.WrapError(ErrInvalidResponse, err)
	}
	// For a contract provider the recovered key is the owner's; that IS the
	// provider node's ECIES key, so store it (validated against the resolved
	// signer, not the contract address).
	pubHex, err := lib.ProviderPubKeyHexFromAddrSignedJSON(paramsBytes, signature, signer)
	if err != nil {
		return lib.WrapError(ErrInvalidResponse, fmt.Errorf("recover provider pubkey: %w", err))
	}

	// A failed capabilities lookup leaves capsAt zero so the prompt path
	// re-asks.
	caps, capsAt, _ := p.negotiatePromptEncryption(ctx, providerURL, providerAddr)

	return p.sessionStorage.AddUser(&storages.User{
		Addr:           providerAddr.Hex(),
		PubKey:         pubHex,
		Url:            providerURL,
		Capabilities:   caps,
		CapabilitiesAt: capsAt,
	})
}

// InitiateSession asks the provider for a session. relay is nearrelay.Scheme for
// a session served through the provider's NEAR relay, and empty otherwise.
func (p *ProxyServiceSender) InitiateSession(ctx context.Context, user common.Address, provider common.Address, spend *big.Int, bidID common.Hash, providerURL string, relay string) (*msgs.SessionRes, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, ErrMissingPrKey
	}

	// Learn what the provider supports before asking it for a session.
	caps, capsAt, encryptPrompts := p.negotiatePromptEncryption(ctx, providerURL, provider)

	// A relayed session sends the provider no content to decrypt.
	initiateSessionRequest, err := p.morRPC.InitiateSessionRequest(user, provider, spend, bidID, prKey, requestID, encryptPrompts && relay == "", relay)
	if err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}

	msg, code, err := p.rpcRequest(providerURL, initiateSessionRequest)
	if err != nil {
		return nil, lib.WrapError(ErrProvider, fmt.Errorf("code: %d, msg: %v, error: %s", code, msg, err))
	}

	if msg.Error != nil {
		// TODO: verify signature
		return nil, lib.WrapError(ErrResponseErr, fmt.Errorf("error: %v, result: %v", msg.Error.Message, msg.Error.Data))
	}
	if msg.Result == nil {
		return nil, lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.SessionRes
	err = json.Unmarshal(*msg.Result, &typedMsg)
	if err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected InitiateSessionResponse, got %s", msg.Result))
	}

	err = binding.Validator.ValidateStruct(typedMsg)
	if err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, err)
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}

	providerPubKey := typedMsg.PubKey
	if !p.validateMsgSignature(typedMsg, signature, typedMsg.PubKey) {
		return nil, ErrInvalidSig
	}
	// abi.encode(bidId, chainId, user, timestamp). The contract's openSession does not
	// look at the user, so someone on the way could pass on an approval of his own.
	if a := typedMsg.Approval; len(a) != 128 || common.BytesToHash(a[:32]) != bidID || common.BytesToAddress(a[64:96]) != user {
		return nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("the approval is for another user or bid"))
	}

	err = p.sessionStorage.AddUser(&storages.User{
		Addr:           provider.Hex(),
		PubKey:         providerPubKey.String(),
		Url:            providerURL,
		Capabilities:   caps,
		CapabilitiesAt: capsAt,
	})
	if err != nil {
		return nil, lib.WrapError(ErrFailedStore, err)
	}

	return typedMsg, nil
}

func (p *ProxyServiceSender) GetSessionReportFromProvider(ctx context.Context, sessionID common.Hash) (*msgs.SessionReportRes, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, ErrMissingPrKey
	}

	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return nil, ErrSessionNotFound
	}
	provider, err := p.sessionStorage.GetUser(session.ProviderAddr().Hex())
	if err != nil {
		return nil, fmt.Errorf("error reading provider: %w", err)
	}
	if provider == nil {
		return nil, ErrProviderNotFound
	}

	getSessionReportRequest, err := p.morRPC.SessionReportRequest(sessionID, prKey, requestID)
	if err != nil {
		return nil, lib.WrapError(ErrCreateReq, err)
	}

	msg, code, err := p.rpcRequest(provider.Url, getSessionReportRequest)
	if err != nil {
		return nil, lib.WrapError(ErrProvider, fmt.Errorf("code: %d, msg: %v, error: %s", code, msg, err))
	}

	if msg.Error != nil {
		// TODO: verify signature
		return nil, lib.WrapError(ErrResponseErr, fmt.Errorf("error: %v, result: %v", msg.Error.Message, msg.Error.Data))
	}
	if msg.Result == nil {
		return nil, lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.SessionReportRes
	err = json.Unmarshal(*msg.Result, &typedMsg)
	if err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected SessionReportRespose, got %s", msg.Result))
	}

	err = binding.Validator.ValidateStruct(typedMsg)
	if err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, err)
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}

	hexPubKey, err := lib.StringToHexString(provider.PubKey)
	if err != nil {
		return nil, lib.WrapError(ErrInvalidResponse, err)
	}

	if !p.validateMsgSignature(typedMsg, signature, hexPubKey) {
		return nil, ErrInvalidSig
	}

	return typedMsg, nil
}

func (p *ProxyServiceSender) GetSessionReportFromUser(ctx context.Context, sessionID common.Hash) (lib.HexString, lib.HexString, error) {
	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return nil, nil, ErrSessionNotFound
	}

	TPSScaled1000Arr, TTFTMsArr := session.GetStats()

	tps := 0
	ttft := 0
	for _, tpsVal := range TPSScaled1000Arr {
		tps += tpsVal
	}
	for _, ttftVal := range TTFTMsArr {
		ttft += ttftVal
	}

	if len(TPSScaled1000Arr) != 0 {
		tps /= len(TPSScaled1000Arr)
	}
	if len(TTFTMsArr) != 0 {
		ttft /= len(TTFTMsArr)
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, nil, ErrMissingPrKey
	}

	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}

	response, err := p.morRPC.SessionReportResponse(
		uint32(tps),
		uint32(ttft),
		uint32(session.InputTokens()),
		uint32(session.OutputTokens()),
		sessionID,
		prKey,
		requestID,
		p.chainID,
	)

	if err != nil {
		return nil, nil, lib.WrapError(ErrGenerateReport, err)
	}

	var typedMsg *msgs.SessionReportRes
	err = json.Unmarshal(*response.Result, &typedMsg)
	if err != nil {
		return nil, nil, lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected SessionReportRespose, got %s", response.Result))
	}

	return typedMsg.Message, typedMsg.SignedReport, nil
}

func (p *ProxyServiceSender) CallAgentTool(ctx context.Context, sessionID common.Hash, toolName string, input map[string]interface{}) (string, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}

	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return "", ErrSessionNotFound
	}

	isExpired := session.EndsAt().Int64()-time.Now().Unix() < 0
	if isExpired {
		return "", ErrSessionExpired
	}
	if p.isRelayed(session) {
		return "", ErrRelayChatOnly
	}

	provider, err := p.sessionStorage.GetUser(session.ProviderAddr().Hex())
	if err != nil {
		return "", fmt.Errorf("error reading provider: %w", err)
	}
	if provider == nil {
		return "", ErrProviderNotFound
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return "", ErrMissingPrKey
	}

	providerPubKey, err := lib.StringToHexString(provider.PubKey)
	if err != nil {
		return "", lib.WrapError(ErrCreateReq, err)
	}
	encrypt := p.promptEncryptionFor(ctx, provider)

	callAgentToolRequest, err := p.morRPC.CallAgentToolRequest(sessionID, toolName, input, providerPubKey, prKey, requestID, encrypt)
	if err != nil {
		return "", lib.WrapError(ErrCreateReq, err)
	}

	msg, code, err := p.rpcRequest(provider.Url, callAgentToolRequest)
	if err != nil {
		return "", lib.WrapError(ErrProvider, fmt.Errorf("code: %d, msg: %v, error: %s", code, msg, err))
	}

	if msg.Error != nil {
		return "", lib.WrapError(ErrResponseErr, fmt.Errorf("error: %v, result: %v", msg.Error.Message, msg.Error.Data))
	}
	if msg.Result == nil {
		return "", lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.CallAgentToolRes
	err = json.Unmarshal(*msg.Result, &typedMsg)
	if err != nil {
		return "", lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected CallAgentToolRespose, got %s", msg.Result))
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}

	hexPubKey, err := lib.StringToHexString(provider.PubKey)
	if !p.validateMsgSignature(typedMsg, signature, hexPubKey) {
		return "", ErrInvalidSig
	}

	decryptedMessage, err := lib.DecryptString(typedMsg.Message, prKey.Hex())
	if err != nil {
		return "", lib.WrapError(ErrDecrFailed, err)
	}

	return string(decryptedMessage), nil
}

func (p *ProxyServiceSender) GetAgentTools(ctx context.Context, sessionID common.Hash) (string, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return "", ErrMissingPrKey
	}

	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return "", ErrSessionNotFound
	}

	isExpired := session.EndsAt().Int64()-time.Now().Unix() < 0
	if isExpired {
		return "", ErrSessionExpired
	}
	if p.isRelayed(session) {
		return "", ErrRelayChatOnly
	}

	provider, err := p.sessionStorage.GetUser(session.ProviderAddr().Hex())
	if err != nil {
		return "", fmt.Errorf("error reading provider: %w", err)
	}
	if provider == nil {
		return "", ErrProviderNotFound
	}

	getAgentToolsRequest, err := p.morRPC.CallGetAgentToolsRequest(sessionID, prKey, requestID)
	if err != nil {
		return "", lib.WrapError(ErrCreateReq, err)
	}

	msg, code, err := p.rpcRequest(provider.Url, getAgentToolsRequest)
	if err != nil {
		return "", lib.WrapError(ErrProvider, fmt.Errorf("code: %d, msg: %v, error: %s", code, msg, err))
	}

	if msg.Error != nil {
		return "", lib.WrapError(ErrResponseErr, fmt.Errorf("error: %v, result: %v", msg.Error.Message, msg.Error.Data))
	}
	if msg.Result == nil {
		return "", lib.WrapError(ErrInvalidResponse, ErrEmpty)
	}

	var typedMsg *msgs.GetAgentToolsRes
	err = json.Unmarshal(*msg.Result, &typedMsg)
	if err != nil {
		return "", lib.WrapError(ErrInvalidResponse, fmt.Errorf("expected GetAgentToolsRespose, got %s", msg.Result))
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}

	hexPubKey, err := lib.StringToHexString(provider.PubKey)
	if !p.validateMsgSignature(typedMsg, signature, hexPubKey) {
		return "", ErrInvalidSig
	}

	decryptedResponse, err := lib.DecryptString(typedMsg.Message, prKey.Hex())
	if err != nil {
		return "", lib.WrapError(ErrDecrFailed, err)
	}

	return string(decryptedResponse), nil
}

const (
	// Time allowed to establish the TCP connection to a provider.
	TIMEOUT_TO_ESTABLISH_CONNECTION = time.Second * 3
	// Time allowed to write the request once connected.
	TIMEOUT_TO_WRITE_REQUEST = time.Second * 5
	// Time allowed for the provider to return a complete response.
	//
	// Previously there was NO read deadline at all: only the dial was bounded.
	// A provider that accepted the TCP connection and then went silent (half
	// open connection, wedged process, blackholing firewall) left Decode()
	// blocked forever. The consumer-side spinner span indefinitely with no
	// error and no way to recover short of restarting the router — a very
	// common "the app just hangs" report.
	TIMEOUT_TO_READ_RESPONSE = time.Second * 30
)

func (p *ProxyServiceSender) rpcRequest(url string, rpcMessage *msgs.RPCMessage) (*msgs.RpcResponse, int, error) {
	return p.rpcRequestWithReadTimeout(url, rpcMessage, TIMEOUT_TO_READ_RESPONSE, 0)
}

// rpcRequestWithReadTimeout is rpcRequest with its own read deadline and, when
// maxBytes > 0, a cap on the size of the response.
func (p *ProxyServiceSender) rpcRequestWithReadTimeout(url string, rpcMessage *msgs.RPCMessage, readTimeout time.Duration, maxBytes int64) (*msgs.RpcResponse, int, error) {
	// TODO: enable request-response matching by using requestID
	// TODO: add context cancellation

	dialer := net.Dialer{Timeout: TIMEOUT_TO_ESTABLISH_CONNECTION}

	conn, err := dialer.Dial("tcp", url)
	if err != nil {
		err = lib.WrapError(ErrConnectProvider, err)
		p.log.Warnf(err.Error())
		return nil, http.StatusInternalServerError, err
	}
	defer conn.Close()

	msgJSON, err := json.Marshal(rpcMessage)
	if err != nil {
		err = lib.WrapError(ErrMarshalFailed, err)
		p.log.Errorf("%s", err)
		return nil, http.StatusInternalServerError, err
	}

	if err := conn.SetWriteDeadline(time.Now().Add(TIMEOUT_TO_WRITE_REQUEST)); err != nil {
		p.log.Warnf("failed to set write deadline: %s", err)
	}
	_, err = conn.Write(msgJSON)
	if err != nil {
		err = lib.WrapError(ErrWriteProvider, err)
		p.log.Errorf("%s", err)
		return nil, http.StatusInternalServerError, err
	}

	// read response
	if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
		p.log.Warnf("failed to set read deadline: %s", err)
	}

	var src io.Reader = conn
	if maxBytes > 0 {
		src = io.LimitReader(conn, maxBytes)
	}
	reader := bufio.NewReader(src)
	d := json.NewDecoder(reader)

	var msg *msgs.RpcResponse
	err = d.Decode(&msg)
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			err = lib.WrapError(ErrConnectProvider,
				fmt.Errorf("provider did not respond within %s", readTimeout))
			p.log.Warnf("%s", err)
			return nil, http.StatusGatewayTimeout, err
		}
		err = lib.WrapError(ErrDecode, err)
		p.log.Errorf("%s", err)
		return nil, http.StatusBadRequest, err
	}
	if msg == nil {
		// The literal null decodes without error into a nil response.
		err = lib.WrapError(ErrDecode, ErrEmpty)
		p.log.Errorf("%s", err)
		return nil, http.StatusBadRequest, err
	}
	return msg, 0, nil
}

func (p *ProxyServiceSender) validateMsgSignature(result any, signature lib.HexString, providerPubicKey lib.HexString) bool {
	return p.morRPC.VerifySignature(result, signature, providerPubicKey, p.log)
}

func (p *ProxyServiceSender) GetModelIdSession(ctx context.Context, sessionID common.Hash) (common.Hash, error) {
	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return common.Hash{}, ErrSessionNotFound
	}
	return session.ModelID(), nil
}

func (p *ProxyServiceSender) validateMsgSignatureAddr(result any, signature lib.HexString, providerAddr common.Address) bool {
	return p.morRPC.VerifySignatureAddr(result, signature, providerAddr, p.log)
}

// validateSession is loadSession for a request whose content goes to the
// provider. A session served through a NEAR relay must not send any.
func (p *ProxyServiceSender) validateSession(ctx context.Context, sessionID common.Hash) (*sessionrepo.SessionModel, *storages.User, error) {
	session, provider, err := p.loadSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if p.isRelayed(session) {
		return nil, nil, ErrRelayChatOnly
	}
	return session, provider, nil
}

// loadSession checks if a session is valid and returns session and provider information
func (p *ProxyServiceSender) loadSession(ctx context.Context, sessionID common.Hash) (*sessionrepo.SessionModel, *storages.User, error) {
	log := p.log.With("request_id", lib.RequestIDFromContext(ctx), "session_id", sessionID.Hex())

	// Get session and verify it exists
	session, err := p.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return nil, nil, ErrSessionNotFound
	}

	SESSION_EXPIRY_THRESHOLD := time.Second * 5
	// Check if session is expired
	if session.EndsAt().Int64()+int64(SESSION_EXPIRY_THRESHOLD) < time.Now().Unix() {
		log.Infof("Expired session object endsAt: %v", session.EndsAt().Int64())
		log.Infof("Now: %v", time.Now().Unix())
		return nil, nil, ErrSessionExpired
	}

	// Get provider information
	provider, err := p.sessionStorage.GetUser(session.ProviderAddr().Hex())
	if err != nil {
		return nil, nil, fmt.Errorf("error reading provider: %w", err)
	}
	if provider == nil {
		return nil, nil, ErrProviderNotFound
	}

	return session, provider, nil
}

func (p *ProxyServiceSender) verifyTEEAttestation(ctx context.Context, providerURL string, providerAddr string, isTee bool) error {
	if p.attestationVerifier == nil {
		return nil
	}
	return p.attestationVerifier.VerifyProviderQuick(ctx, providerURL, providerAddr, isTee)
}

// prepareRequest builds a session.prompt for any modality payload, encrypting
// it to the provider key according to the node's prompt-encryption policy.
// It returns the provider public key as well, which the caller needs to verify
// the response signatures.
func (p *ProxyServiceSender) prepareRequest(ctx context.Context, sessionID common.Hash, payload interface{}, provider *storages.User) (*msgs.RPCMessage, lib.HexString, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, nil, ErrMissingPrKey
	}

	pubKey, err := lib.StringToHexString(provider.PubKey)
	if err != nil {
		return nil, nil, lib.WrapError(ErrCreateReq, err)
	}

	encrypt := p.promptEncryptionFor(ctx, provider)

	promptRequest, err := p.morRPC.SessionPromptRequest(sessionID, payload, pubKey, prKey, requestID, encrypt)
	if err != nil {
		return nil, nil, lib.WrapError(ErrCreateReq, err)
	}

	return promptRequest, pubKey, nil
}

// handleFailover manages the failover process when a request fails
func (p *ProxyServiceSender) handleFailover(ctx context.Context, session sessionrepo.SessionModel, cb gcs.CompletionCallback) (common.Hash, error) {
	// Close current session. A pool session is reopened from the pool; the
	// session cache does not keep the funding source, so the close reports
	// which close the chain accepted. Only a failed close stops the failover,
	// so a diamond without the Stage 1 cut fails over as before.
	_, fromPool, err := p.sessionService.CloseSessionReportingPool(ctx, session.ID())
	if err != nil {
		return common.Hash{}, err
	}

	if err = cb(ctx, gcs.NewChunkControl("provider failed, failover enabled"), nil); err != nil {
		return common.Hash{}, err
	}

	// Calculate remaining session duration
	duration := session.EndsAt().Int64() - time.Now().Unix()

	// Open new session with same parameters
	newSessionID, err := p.sessionService.OpenSessionByModelId(
		ctx,
		session.ModelID(),
		big.NewInt(duration),
		session.DirectPayment(),
		fromPool,
		session.FailoverEnabled(),
		session.ProviderAddr(),
		session.AgentUsername(),
	)
	if err != nil {
		return common.Hash{}, err
	}

	// Notify about new session
	msg := fmt.Sprintf("new session opened: %s", newSessionID.Hex())
	if err = cb(ctx, gcs.NewChunkControl(msg), nil); err != nil {
		return common.Hash{}, err
	}

	return newSessionID, nil
}

// updateSessionStats updates session statistics after request completion
func (p *ProxyServiceSender) updateSessionStats(ctx context.Context, session sessionrepo.SessionModel, startTime int64, ttftMs, inputTokens, outputTokens int) error {
	requestDuration := int(time.Now().Unix() - startTime)
	if requestDuration == 0 {
		requestDuration = 1
	}

	session.AddStats(outputTokens*1000/requestDuration, ttftMs, inputTokens, outputTokens)

	err := p.sessionRepo.SaveSession(ctx, &session)
	if err != nil {
		log := p.log.With("request_id", lib.RequestIDFromContext(ctx))
		log.Error(`failed to update session report stats`, err)
		return err
	}

	return nil
}

func (p *ProxyServiceSender) SendPromptV2(ctx context.Context, sessionID common.Hash, prompt *gcs.OpenAICompletionRequestExtra, cb gcs.CompletionCallback) (interface{}, error) {
	requestID := lib.RequestIDFromContext(ctx)
	log := p.log.With("request_id", requestID, "session_id", sessionID.Hex())

	// Validate session and get provider
	session, provider, err := p.loadSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if p.isRelayed(session) {
		return nil, p.sendRelayedPrompt(ctx, sessionID, provider, prompt, cb)
	}

	if err := p.verifyTEEAttestation(ctx, provider.Url, provider.Addr, session.IsTee()); err != nil {
		log.Warnf("TEE attestation check failed: %s", err)
		return nil, lib.WrapError(ErrTeeAttestation, err)
	}

	// Acquire session semaphore to ensure only 1 concurrent request per session
	log.Infof("acquiring session semaphore for session %s", sessionID.Hex())
	if err := p.sessionSema.Acquire(ctx, sessionID); err != nil {
		return nil, fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer p.sessionSema.Release(sessionID)
	log.Infof("acquired session semaphore for session %s", sessionID.Hex())

	// Prepare request
	promptRequest, pubKey, err := p.prepareRequest(ctx, sessionID, prompt, provider)
	if err != nil {
		return nil, err
	}

	// Calculate prompt tokens from the request
	promptTokens := lib.CountPromptTokens(prompt.Messages)

	// Send request and process response
	startTime := time.Now().Unix()
	result, ttftMs, inputTokens, outputTokens, err := p.rpcRequestStreamV2(ctx, cb, provider.Url, promptRequest, pubKey, "chat_completion", promptTokens)

	// Handle errors with failover if enabled
	if err != nil {
		if !session.FailoverEnabled() {
			return nil, lib.WrapError(ErrProvider, err)
		}

		// Handle failover
		newSessionID, failoverErr := p.handleFailover(ctx, *session, cb)
		if failoverErr != nil {
			return nil, failoverErr
		}

		// Retry with new session
		return p.SendPromptV2(ctx, newSessionID, prompt, cb)
	}

	// Update session statistics
	if updateErr := p.updateSessionStats(ctx, *session, startTime, ttftMs, inputTokens, outputTokens); updateErr != nil {
		log.Error("Failed to update session stats", updateErr)
	}

	return result, nil
}

func (p *ProxyServiceSender) rpcRequestStreamV2(
	ctx context.Context,
	cb gcs.CompletionCallback,
	url string,
	rpcMessage *msgs.RPCMessage,
	providerPublicKey lib.HexString,
	requestType string,
	promptTokens int,
) (interface{}, int, int, int, error) {
	log := p.log.With("request_id", lib.RequestIDFromContext(ctx))

	// Uses the package-level TIMEOUT_TO_ESTABLISH_CONNECTION; the local const
	// that used to shadow it here has been removed so both call sites stay in
	// step if the dial budget is ever retuned.

	timeoutPerAttempt := p.cnodePnodeTimeout
	maxRetries := p.cnodePnodeMaxRetries
	if requestType == "audio_transcription" || requestType == "audio_speech" {
		maxRetries = p.cnodePnodeAudioMaxRetries
	}

	dialer := net.Dialer{Timeout: TIMEOUT_TO_ESTABLISH_CONNECTION}

	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, 0, 0, 0, ErrMissingPrKey
	}

	conn, err := dialer.Dial("tcp", url)
	if err != nil {
		err = lib.WrapError(ErrConnectProvider, err)
		log.Warnf(err.Error())
		return nil, 0, 0, 0, err
	}
	defer conn.Close()

	// Enable TCP keepalive to prevent NAT/firewall from closing idle connections
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		err := tcpConn.SetKeepAlive(true)
		if err != nil {
			log.Errorf("Error setting keepalive: %s", err)
		}
		err = tcpConn.SetKeepAlivePeriod(10 * time.Second)
		if err != nil {
			log.Errorf("Error setting keepalive period: %s", err)
		}
	}

	// Set the initial read deadline, unless there is no per-attempt budget.
	// `time.Now().Add(0)` is a deadline that has already passed, so a zero
	// timeout has to be spelled as the zero `time.Time`, which is Go's way of
	// saying no deadline at all. Getting this wrong would turn "no limit" into
	// "fail immediately".
	if timeoutPerAttempt > 0 {
		_ = conn.SetReadDeadline(time.Now().Add(timeoutPerAttempt))
	} else {
		_ = conn.SetReadDeadline(time.Time{})
	}

	msgJSON, err := json.Marshal(rpcMessage)
	if err != nil {
		return nil, 0, 0, 0, lib.WrapError(ErrMarshalFailed, err)
	}

	ttftMs := 0
	inputTokens := promptTokens
	outputTokens := 0
	now := time.Now().UnixMilli()

	_, err = conn.Write(msgJSON)
	if err != nil {
		return nil, ttftMs, inputTokens, outputTokens, err
	}

	reader := bufio.NewReader(conn)
	// We need to recreate the decoder if it becomes invalid
	var d *json.Decoder

	responses := make([]interface{}, 0)
	callbackCalled := false

	retryCount := 0

	// Track accumulated content for streaming token calculation. Reasoning
	// ("thinking") tokens are accumulated separately and folded into
	// completion_tokens so they are billed like regular output tokens.
	var accumulatedContent strings.Builder
	var accumulatedReasoning strings.Builder

	for {
		if ctx.Err() != nil {
			return nil, ttftMs, inputTokens, outputTokens, ctx.Err()
		}

		// Initialize or reset the decoder
		if d == nil {
			d = json.NewDecoder(reader)
		}

		var msg *msgs.RpcResponse
		err = d.Decode(&msg)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				log.Warnf("Read operation timed out: %v", err)
				log.Infof("Retry count: %d, max retries: %d", retryCount, maxRetries)
				if retryCount < maxRetries {
					alive, availErr := checkProviderAvailability(url)
					if availErr != nil {
						log.Warnf("Provider availability check failed: %v", availErr)
						return nil, ttftMs, inputTokens, outputTokens, fmt.Errorf("provider availability check failed: %w", availErr)
					}
					if alive {
						retryCount++
						log.Infof("Provider is alive, retrying (%d/%d)...", retryCount, maxRetries)
						// Reset the read deadline, on the same terms as the
						// initial one: zero means no deadline, not a deadline
						// in the past.
						if timeoutPerAttempt > 0 {
							_ = conn.SetReadDeadline(time.Now().Add(timeoutPerAttempt))
						} else {
							_ = conn.SetReadDeadline(time.Time{})
						}
						// Clear the error state by reading any remaining data
						reader.Discard(reader.Buffered())
						// Reset the decoder
						d = nil
						continue
					} else {
						return nil, ttftMs, inputTokens, outputTokens, fmt.Errorf("provider is not available")
					}
				} else {
					return nil, ttftMs, inputTokens, outputTokens, fmt.Errorf("read timed out after %d retries: %w", retryCount, err)
				}
			} else if err == io.EOF {
				log.Infof("Connection closed by provider")
				if !callbackCalled {
					return nil, ttftMs, inputTokens, outputTokens, fmt.Errorf("provider closed connection without sending any data")
				}
				break
			} else {
				log.Warnf("Failed to decode response: %v", err)
				return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrInvalidResponse, err)
			}
		}

		if msg == nil {
			log.Warnf("provider sent an empty (null) response")
			return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrDecode, ErrEmpty)
		}
		if msg.Error != nil {
			sig := msg.Error.Data.Signature

			// Check if this is an unencrypted infrastructure error
			// Empty signature marshals as "0x00" (hex prefix with no data)
			sigStr := sig.String()
			if sig == nil || len(sig) == 0 || sigStr == "0x00" {
				// Unencrypted error - return as plain error without callback
				log.Warnf("Received unencrypted provider error: %s (code: %d)", msg.Error.Message, msg.Error.Code)
				return nil, ttftMs, inputTokens, outputTokens, fmt.Errorf("provider error: %s", msg.Error.Message)
			}

			// Encrypted error - validate signature and decrypt
			msg.Error.Data.Signature = []byte{}

			if !p.validateMsgSignature(msg.Error, sig, providerPublicKey) {
				return nil, ttftMs, inputTokens, outputTokens, ErrInvalidSig
			}

			errorMessage, err := lib.DecryptString(msg.Error.Message, prKey.Hex())
			if err != nil {
				return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrDecrFailed, err)
			}

			var aiEngineErrorResponse gcs.AiEngineErrorResponse
			err = json.Unmarshal([]byte(errorMessage), &aiEngineErrorResponse)
			if err != nil {
				return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrInvalidResponse, err)
			}

			cb(ctx, nil, &aiEngineErrorResponse)
			return nil, ttftMs, inputTokens, outputTokens, nil
		}

		if msg.Result == nil {
			return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrInvalidResponse, ErrEmpty)
		}

		if ttftMs == 0 {
			ttftMs = int(time.Now().UnixMilli() - now)
			_ = conn.SetReadDeadline(time.Time{}) // Clear read deadline
		}

		var inferenceRes InferenceRes
		err = json.Unmarshal(*msg.Result, &inferenceRes)
		if err != nil {
			return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrInvalidResponse, err)
		}
		sig := inferenceRes.Signature
		inferenceRes.Signature = []byte{}

		if !p.validateMsgSignature(inferenceRes, sig, providerPublicKey) {
			return nil, ttftMs, inputTokens, outputTokens, ErrInvalidSig
		}

		var message lib.HexString
		err = json.Unmarshal(inferenceRes.Message, &message)
		if err != nil {
			return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrInvalidResponse, err)
		}

		aiResponse, err := lib.DecryptBytes(message, prKey)
		if err != nil {
			return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrDecrFailed, err)
		}

		// Process the AI response based on the request type
		result, tokens, shouldStop, err := p.processAIResponse(requestType, aiResponse, responses, promptTokens, &accumulatedContent, &accumulatedReasoning)
		if err != nil {
			return nil, ttftMs, inputTokens, outputTokens, err
		}

		outputTokens = tokens

		if ctx.Err() != nil {
			return nil, ttftMs, inputTokens, outputTokens, ctx.Err()
		}
		err = cb(ctx, result, nil)
		callbackCalled = true
		if err != nil {
			return nil, ttftMs, inputTokens, outputTokens, lib.WrapError(ErrResponseErr, err)
		}

		if shouldStop {
			break
		}
	}

	return responses, ttftMs, inputTokens, outputTokens, nil
}

// processAIResponse handles different response types and returns the appropriate chunk
func (p *ProxyServiceSender) processAIResponse(requestType string, aiResponse []byte, responses []interface{}, promptTokens int, accumulatedContent *strings.Builder, accumulatedReasoning *strings.Builder) (gcs.Chunk, int, bool, error) {
	switch requestType {
	case "audio_transcription":
		return p.handleAudioTranscription(aiResponse, responses)
	case "audio_speech":
		return p.handleAudioSpeech(aiResponse, responses)
	case "chat_completion":
		return p.handleChatCompletion(aiResponse, responses, promptTokens, accumulatedContent, accumulatedReasoning)
	case "embeddings":
		return p.handleEmbeddings(aiResponse, responses)
	case "decisions":
		return p.handleDecisions(aiResponse, responses)
	default:
		return p.handleMediaGeneration(aiResponse, responses)
	}
}

// handleAudioTranscription processes audio transcription responses
func (p *ProxyServiceSender) handleAudioTranscription(aiResponse []byte, responses []interface{}) (gcs.Chunk, int, bool, error) {
	if aiResponse == nil || len(aiResponse) == 0 {
		return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("empty audio response"))
	}

	// Check if this is a streaming delta response
	var deltaResponse gcs.AudioTranscriptionDelta
	err := json.Unmarshal(aiResponse, &deltaResponse)
	if err == nil && deltaResponse.Type != "" {
		chunk := gcs.NewChunkAudioTranscriptionDelta(deltaResponse)
		responses = append(responses, deltaResponse)
		return chunk, 0, false, nil // Don't stop for delta responses
	}

	// Try to parse as JSON response first
	var jsonResponse gcs.AudioResponseExtra
	err = json.Unmarshal(aiResponse, &jsonResponse)
	if err == nil {
		chunk := gcs.NewChunkAudioTranscriptionJson(jsonResponse)
		responses = append(responses, jsonResponse)
		return chunk, chunk.Tokens(), true, nil
	}

	// Fall back to string response
	var responseString string
	err = json.Unmarshal(aiResponse, &responseString)
	if err != nil {
		return nil, 0, false, lib.WrapError(ErrInvalidResponse, err)
	}

	chunk := gcs.NewChunkAudioTranscriptionText(responseString)
	responses = append(responses, responseString)
	return chunk, chunk.Tokens(), true, nil
}

// handleAudioSpeech processes audio speech responses
func (p *ProxyServiceSender) handleAudioSpeech(aiResponse []byte, responses []interface{}) (gcs.Chunk, int, bool, error) {
	if aiResponse == nil || len(aiResponse) == 0 {
		return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("empty audio speech response"))
	}

	var data []byte
	err := json.Unmarshal(aiResponse, &data)
	if err != nil {
		return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("failed to parse audio speech response: %w", err))
	}

	if len(data) == 0 {
		// Indicate end of speech response
		chunk := gcs.NewChunkAudioSpeech([]byte{})
		return chunk, 0, true, nil
	}

	// Audio speech responses are typically binary audio data
	chunk := gcs.NewChunkAudioSpeech(data)
	responses = append(responses, data)
	return chunk, len(data), false, nil
}

// handleChatCompletion processes chat completion responses
func (p *ProxyServiceSender) handleChatCompletion(aiResponse []byte, responses []interface{}, promptTokens int, accumulatedContent *strings.Builder, accumulatedReasoning *strings.Builder) (gcs.Chunk, int, bool, error) {
	var controlMsg string
	if err := json.Unmarshal(aiResponse, &controlMsg); err == nil && controlMsg == "[DONE]" {
		chunk := gcs.NewChunkControl(controlMsg)
		return chunk, 0, true, nil
	}

	// Try to parse as streaming response
	var streamResponse gcs.ChatCompletionStreamResponseExtra
	err := json.Unmarshal(aiResponse, &streamResponse)

	// Streaming chunk detection:
	// - Object field is "chat.completion.chunk" (most reliable)
	// - OR has choices with delta content (streaming format)
	// - OR has usage only (final usage chunk from some providers)
	// Streaming chunks can now have BOTH choices AND usage (final chunk with finish_reason)
	isStreamingObject := streamResponse.Object == "chat.completion.chunk"
	hasChoices := len(streamResponse.Choices) > 0
	hasUsageOnly := streamResponse.Usage != nil && !hasChoices
	isStreamingChunk := isStreamingObject || hasUsageOnly

	if err == nil && isStreamingChunk {
		// Accumulate delta content for token calculation
		if hasChoices {
			accumulatedContent.WriteString(streamResponse.Choices[0].Delta.Content)
		}
		// Accumulate reasoning ("thinking") delta, if any
		accumulatedReasoning.WriteString(streamResponse.ReasoningContent())

		// Check if this is the final chunk (has finish_reason or Usage data)
		isFinalChunk := false
		if hasChoices && streamResponse.Choices[0].FinishReason != "" {
			isFinalChunk = true
		}
		if streamResponse.Usage != nil {
			isFinalChunk = true
		}

		// On final chunk, calculate and add usage_from_consumer. Reasoning
		// tokens are counted as completion tokens.
		usageTokens := 0
		if isFinalChunk {
			completionTokens := lib.CountTokens(accumulatedContent.String()) + lib.CountTokens(accumulatedReasoning.String())
			lib.SetUsageFromConsumer(&streamResponse, promptTokens, completionTokens)
			usageTokens = completionTokens
		}

		chunk := gcs.NewChunkStreaming(&streamResponse)
		responses = append(responses, streamResponse)
		return chunk, usageTokens, false, nil
	}

	// Try to parse as full completion response (non-streaming)
	// Non-streaming has object "chat.completion" and message content (not delta)
	var chatResponse gcs.ChatCompletionResponseExtra
	err = json.Unmarshal(aiResponse, &chatResponse)
	if err == nil && len(chatResponse.Choices) > 0 && chatResponse.Object == "chat.completion" {
		// Calculate completion tokens from the full response content.
		// Reasoning ("thinking") tokens are counted as completion tokens.
		completionContent := ""
		if len(chatResponse.Choices) > 0 {
			completionContent = chatResponse.Choices[0].Message.Content
		}
		completionTokens := lib.CountTokens(completionContent) + lib.CountTokens(chatResponse.ReasoningContent())
		lib.SetUsageFromConsumer(&chatResponse, promptTokens, completionTokens)

		chunk := gcs.NewChunkText(&chatResponse)
		responses = append(responses, chatResponse)
		return chunk, completionTokens, true, nil
	}

	// If not a chat completion, try media generation handlers
	return p.handleMediaGeneration(aiResponse, responses)
}

// handleMediaGeneration processes image and video generation responses
func (p *ProxyServiceSender) handleMediaGeneration(aiResponse []byte, responses []interface{}) (gcs.Chunk, int, bool, error) {
	// Try image URL response
	var imageResult gcs.ImageGenerationResult
	err := json.Unmarshal(aiResponse, &imageResult)
	if err == nil && imageResult.ImageUrl != "" {
		chunk := gcs.NewChunkImage(&imageResult)
		responses = append(responses, imageResult)
		return chunk, 1, true, nil
	}

	// Try video response
	var videoResult gcs.VideoGenerationResult
	err = json.Unmarshal(aiResponse, &videoResult)
	if err == nil && videoResult.VideoRawContent != "" {
		chunk := gcs.NewChunkVideo(&videoResult)
		responses = append(responses, videoResult)
		return chunk, 1, true, nil
	}

	// Try raw image content response
	var rawImageResult gcs.ImageRawContentResult
	err = json.Unmarshal(aiResponse, &rawImageResult)
	if err == nil && rawImageResult.ImageRawContent != "" {
		chunk := gcs.NewChunkImageRawContent(&rawImageResult)
		responses = append(responses, rawImageResult)
		return chunk, 1, true, nil
	}

	// If we got here, we couldn't parse the response
	return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("unknown response format"))
}

// handleEmbeddings processes embeddings generation responses
func (p *ProxyServiceSender) handleEmbeddings(aiResponse []byte, responses []interface{}) (gcs.Chunk, int, bool, error) {
	if aiResponse == nil || len(aiResponse) == 0 {
		return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("empty embeddings response"))
	}

	var embeddingResp gcs.EmbeddingsResponse
	if err := json.Unmarshal(aiResponse, &embeddingResp); err == nil && len(embeddingResp.Data) > 0 {
		chunk := gcs.NewChunkEmbedding(embeddingResp)
		responses = append(responses, embeddingResp)
		return chunk, 0, true, nil
	}

	return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("unknown embeddings response format"))
}

// handleDecisions processes Decisions modality responses
func (p *ProxyServiceSender) handleDecisions(aiResponse []byte, responses []interface{}) (gcs.Chunk, int, bool, error) {
	if aiResponse == nil || len(aiResponse) == 0 {
		return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("empty decisions response"))
	}

	var decisionsResp gcs.DecisionsResponse
	if err := json.Unmarshal(aiResponse, &decisionsResp); err == nil && decisionsResp.Answers != nil {
		chunk := gcs.NewChunkDecisions(decisionsResp)
		responses = append(responses, decisionsResp)
		tokens := decisionsResp.Usage.InputTokens + decisionsResp.Usage.OutputTokens
		return chunk, tokens, true, nil
	}

	return nil, 0, false, lib.WrapError(ErrInvalidResponse, fmt.Errorf("unknown decisions response format"))
}

// checkProviderAvailability preserves the current behavior while the external
// availability probe is disabled: a connected provider is treated as alive.
func checkProviderAvailability(url string) (bool, error) {
	return true, nil
}

// SendAudioTranscriptionStreamV2 sends audio transcription using streaming chunks to avoid memory issues with large files
func (p *ProxyServiceSender) SendAudioTranscriptionV2(ctx context.Context, sessionID common.Hash, audioRequest *gcs.AudioTranscriptionRequest, cb gcs.CompletionCallback) (interface{}, error) {
	requestID := lib.RequestIDFromContext(ctx)
	log := p.log.With("request_id", requestID, "session_id", sessionID.Hex())

	// Validate session and get provider
	session, provider, err := p.validateSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	if err := p.verifyTEEAttestation(ctx, provider.Url, provider.Addr, session.IsTee()); err != nil {
		log.Warnf("TEE attestation check failed: %s", err)
		return nil, lib.WrapError(ErrProvider, err)
	}

	// Acquire session semaphore to ensure only 1 concurrent request per session
	log.Infof("acquiring session semaphore for session %s (audio transcription)", sessionID.Hex())
	if err := p.sessionSema.Acquire(ctx, sessionID); err != nil {
		return nil, fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer p.sessionSema.Release(sessionID)
	log.Infof("acquired session semaphore for session %s (audio transcription)", sessionID.Hex())

	// Get private key for signing
	prKey, err := p.privateKey.GetPrivateKey()
	if err != nil {
		return nil, ErrMissingPrKey
	}

	// Common tracking
	var (
		result       interface{}
		ttftMs       int
		inputTokens  int
		outputTokens int
		startTime    = time.Now().Unix()
	)

	audioFilePath := audioRequest.FilePath
	if audioFilePath != "" {
		file, err := os.Open(audioFilePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open audio file: %w", err)
		}
		defer file.Close()

		// Get file info
		fileInfo, err := file.Stat()
		if err != nil {
			return nil, fmt.Errorf("failed to get file info: %w", err)
		}

		fileSize := uint64(fileInfo.Size())
		totalChunks := uint32((fileSize + SENDER_AUDIO_STREAM_CHUNK_SIZE - 1) / SENDER_AUDIO_STREAM_CHUNK_SIZE) // Ceiling division

		// Generate unique stream ID
		streamIDBytes := make([]byte, 16)
		_, err = rand.Read(streamIDBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to generate stream ID: %w", err)
		}
		streamID := fmt.Sprintf("%x", streamIDBytes)

		// Detect content type
		contentType := detectAudioContentType(audioFilePath)

		log.Infof("Starting audio streaming for file %s, size: %d bytes, chunks: %d", audioFilePath, fileSize, totalChunks)

		// Record start time for session stats
		startTime = time.Now().Unix()

		// Decide once for the whole stream so every chunk and the end
		// message use the same encoding.
		encrypt := p.promptEncryptionFor(ctx, provider)

		// Step 1: Start streaming session. Continue with whatever stream ID the
		// provider acknowledged (today providers echo ours; this keeps us
		// compatible if a provider ever issues its own).
		streamID, err = p.sendStreamStart(ctx, provider, sessionID, streamID, totalChunks, fileSize, contentType, prKey)
		if err != nil {
			return nil, fmt.Errorf("failed to start streaming session: %w", err)
		}

		// Step 2: Send chunks
		err = p.sendStreamChunks(ctx, provider, sessionID, streamID, file, totalChunks, prKey, encrypt)
		if err != nil {
			return nil, fmt.Errorf("failed to send streaming chunks: %w", err)
		}

		// Step 3: End streaming and get results
		result, ttftMs, inputTokens, outputTokens, err = p.sendStreamEnd(ctx, provider, sessionID, streamID, audioRequest, prKey, encrypt, cb)
		if err != nil {
			return nil, fmt.Errorf("failed to end streaming session: %w", err)
		}
	} else {
		audioRequest.Extra["type"] = json.RawMessage(`"audio_transcription"`)
		message, pubKey, err := p.prepareRequest(ctx, sessionID, audioRequest, provider)
		if err != nil {
			return nil, fmt.Errorf("failed to create audio transcription request: %w", err)
		}

		// Record start time for session stats
		startTime = time.Now().Unix()

		// Send request and handle response
		result, ttftMs, inputTokens, outputTokens, err = p.rpcRequestStreamV2(ctx, cb, provider.Url, message, pubKey, "audio_transcription", 0)
		if err != nil {
			return nil, fmt.Errorf("failed to send audio transcription request: %w", err)
		}
	}

	// Update session statistics
	if updateErr := p.updateSessionStats(ctx, *session, startTime, ttftMs, inputTokens, outputTokens); updateErr != nil {
		log.Error("Failed to update session stats", updateErr)
	}

	return result, nil
}

// sendStreamStart initiates the streaming session and returns the stream ID
// acknowledged by the provider, which must be used for subsequent chunk/end
// messages.
func (p *ProxyServiceSender) sendStreamStart(ctx context.Context, provider *storages.User, sessionID common.Hash, streamID string, totalChunks uint32, fileSize uint64, contentType string, prKey lib.HexString) (string, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}
	message, err := p.morRPC.SessionPromptStreamStartRequest(sessionID, streamID, totalChunks, contentType, fileSize, prKey, requestID)
	if err != nil {
		return "", fmt.Errorf("failed to create stream start request: %w", err)
	}

	response, _, err := p.rpcRequest(provider.Url, message)
	if err != nil {
		return "", fmt.Errorf("failed to send stream start request: %w", err)
	}

	if response.Error != nil {
		return "", fmt.Errorf("stream start failed: %s", response.Error.Message)
	}
	if response.Result == nil {
		return "", fmt.Errorf("stream start failed: empty result")
	}

	var typedMsg msgs.SessionPromptStreamStartRes
	err = json.Unmarshal(*response.Result, &typedMsg)
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal stream start response: %w", err)
	}

	signature := typedMsg.Signature
	typedMsg.Signature = lib.HexString{}

	hexPubKey, err := lib.StringToHexString(provider.PubKey)
	if err != nil {
		return "", lib.WrapError(ErrCreateReq, err)
	}
	if !p.validateMsgSignature(typedMsg, signature, hexPubKey) {
		return "", fmt.Errorf("invalid signature for stream start response")
	}

	ackedStreamID := typedMsg.StreamID
	if ackedStreamID == "" {
		ackedStreamID = streamID
	}

	p.log.With("request_id", requestID).Infof("Stream start successful for stream ID: %s", ackedStreamID)
	return ackedStreamID, nil
}

// sendStreamChunks sends the audio file in chunks
func (p *ProxyServiceSender) sendStreamChunks(ctx context.Context, provider *storages.User, sessionID common.Hash, streamID string, file *os.File, totalChunks uint32, prKey lib.HexString, encrypt bool) error {
	providerPubKey, err := lib.StringToHexString(provider.PubKey)
	if err != nil {
		return lib.WrapError(ErrCreateReq, err)
	}

	buffer := make([]byte, SENDER_AUDIO_STREAM_CHUNK_SIZE)
	var chunkIndex uint32 = 0

	for chunkIndex < totalChunks {
		// Check context cancellation
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Read chunk
		n, err := file.Read(buffer)
		if err != nil && err != io.EOF {
			return fmt.Errorf("failed to read chunk %d: %w", chunkIndex, err)
		}

		if n == 0 {
			break
		}

		chunkData := buffer[:n]
		chunkRequestID := lib.RequestIDFromContext(ctx)
		if chunkRequestID == "" {
			chunkRequestID = lib.GenerateRequestID()
		}

		message, err := p.morRPC.SessionPromptStreamChunkRequest(sessionID, streamID, chunkIndex, chunkData, providerPubKey, prKey, chunkRequestID, encrypt)
		if err != nil {
			return fmt.Errorf("failed to create chunk request for chunk %d: %w", chunkIndex, err)
		}

		response, _, err := p.rpcRequest(provider.Url, message)
		if err != nil {
			return fmt.Errorf("failed to send chunk %d: %w", chunkIndex, err)
		}

		if response.Error != nil {
			return fmt.Errorf("chunk %d failed: %s", chunkIndex, response.Error.Message)
		}
		if response.Result == nil {
			return fmt.Errorf("failed to send chunk %d: %w", chunkIndex, lib.WrapError(ErrInvalidResponse, ErrEmpty))
		}
		var typedMsg *msgs.SessionPromptStreamChunkRes
		err = json.Unmarshal(*response.Result, &typedMsg)
		if err != nil {
			return fmt.Errorf("failed to unmarshal stream chunk response: %w", err)
		}

		signature := typedMsg.Signature
		typedMsg.Signature = lib.HexString{}

		hexPubKey, err := lib.StringToHexString(provider.PubKey)
		if err != nil {
			return fmt.Errorf("invalid provider pubkey: %w", err)
		}
		if !p.validateMsgSignature(typedMsg, signature, hexPubKey) {
			return fmt.Errorf("invalid signature for stream chunk response")
		}

		p.log.With("request_id", lib.RequestIDFromContext(ctx)).Infof("Successfully sent chunk %d/%d for stream %s", chunkIndex+1, totalChunks, streamID)

		// time.Sleep(2000 * time.Millisecond)
		chunkIndex++
	}

	return nil
}

// sendStreamEnd finalizes the streaming session and gets the transcription result with session statistics
func (p *ProxyServiceSender) sendStreamEnd(ctx context.Context, provider *storages.User, sessionID common.Hash, streamID string, audioRequest *gcs.AudioTranscriptionRequest, prKey lib.HexString, encrypt bool, cb gcs.CompletionCallback) (interface{}, int, int, int, error) {
	// Marshal audio parameters
	audioRequest.Extra["type"] = json.RawMessage(`"audio_transcription"`)
	audioParamsJSON, err := json.Marshal(audioRequest)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("failed to marshal audio parameters: %w", err)
	}

	pubKey, err := lib.StringToHexString(provider.PubKey)
	if err != nil {
		return nil, 0, 0, 0, lib.WrapError(ErrCreateReq, err)
	}

	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}
	message, err := p.morRPC.SessionPromptStreamEndRequest(sessionID, streamID, string(audioParamsJSON), pubKey, prKey, requestID, encrypt)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("failed to create stream end request: %w", err)
	}

	// Send request and handle streaming response
	result, ttftMs, inputTokens, outputTokens, err := p.rpcRequestStreamV2(ctx, cb, provider.Url, message, pubKey, "audio_transcription", 0)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("failed to process stream end request: %w", err)
	}

	p.log.With("request_id", requestID).Infof("Successfully completed streaming session %s with TTFT: %dms, inputTokens: %d, outputTokens: %d", streamID, ttftMs, inputTokens, outputTokens)
	return result, ttftMs, inputTokens, outputTokens, nil
}

// detectAudioContentType detects the content type of an audio file based on its extension
func detectAudioContentType(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))

	if contentType, exists := audioExtensionContentTypes[ext]; exists {
		return contentType
	}
	return "audio/mpeg" // default
}

// SendAudioSpeech sends audio speech generation request
func (p *ProxyServiceSender) SendAudioSpeech(ctx context.Context, sessionID common.Hash, audioRequest *gcs.AudioSpeechRequest, cb gcs.CompletionCallback) (interface{}, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}
	log := p.log.With("request_id", requestID, "session_id", sessionID.Hex())

	// Validate session and get provider
	session, provider, err := p.validateSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	if err := p.verifyTEEAttestation(ctx, provider.Url, provider.Addr, session.IsTee()); err != nil {
		log.Warnf("TEE attestation check failed: %s", err)
		return nil, lib.WrapError(ErrProvider, err)
	}

	// Acquire session semaphore to ensure only 1 concurrent request per session
	log.Infof("acquiring session semaphore for session %s (audio speech)", sessionID.Hex())
	if err := p.sessionSema.Acquire(ctx, sessionID); err != nil {
		return nil, fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer p.sessionSema.Release(sessionID)
	log.Infof("acquired session semaphore for session %s (audio speech)", sessionID.Hex())

	audioRequest.Extra["type"] = json.RawMessage(`"audio_speech"`)
	message, pubKey, err := p.prepareRequest(ctx, sessionID, audioRequest, provider)
	if err != nil {
		return nil, fmt.Errorf("failed to create audio speech request: %w", err)
	}

	// Record start time for session stats
	startTime := time.Now().Unix()

	// Send request and handle response
	result, ttftMs, inputTokens, outputTokens, err := p.rpcRequestStreamV2(ctx, cb, provider.Url, message, pubKey, "audio_speech", 0)

	// Handle errors with failover if enabled
	if err != nil {
		if !session.FailoverEnabled() {
			return nil, lib.WrapError(ErrProvider, err)
		}

		// Handle failover
		newSessionID, failoverErr := p.handleFailover(ctx, *session, cb)
		if failoverErr != nil {
			return nil, failoverErr
		}

		// Retry with new session
		return p.SendAudioSpeech(ctx, newSessionID, audioRequest, cb)
	}

	// Update session statistics
	if updateErr := p.updateSessionStats(ctx, *session, startTime, ttftMs, inputTokens, outputTokens); updateErr != nil {
		log.Error("Failed to update session stats", updateErr)
	}

	log.Infof("Successfully completed audio speech generation for session %s with TTFT: %dms, inputTokens: %d, outputTokens: %d", sessionID.Hex(), ttftMs, inputTokens, outputTokens)
	return result, nil
}

// SendEmbeddings sends an embeddings generation request
func (p *ProxyServiceSender) SendEmbeddings(ctx context.Context, sessionID common.Hash, embedRequest *gcs.EmbeddingsRequest, cb gcs.CompletionCallback) (interface{}, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}
	log := p.log.With("request_id", requestID, "session_id", sessionID.Hex())

	// Validate session and get provider
	session, provider, err := p.validateSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	if err := p.verifyTEEAttestation(ctx, provider.Url, provider.Addr, session.IsTee()); err != nil {
		log.Warnf("TEE attestation check failed: %s", err)
		return nil, lib.WrapError(ErrProvider, err)
	}

	// Acquire session semaphore to ensure only 1 concurrent request per session
	log.Infof("acquiring session semaphore for session %s (embeddings)", sessionID.Hex())
	if err := p.sessionSema.Acquire(ctx, sessionID); err != nil {
		return nil, fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer p.sessionSema.Release(sessionID)
	log.Infof("acquired session semaphore for session %s (embeddings)", sessionID.Hex())

	// Mark request type for provider side parsing
	if embedRequest.Extra == nil {
		embedRequest.Extra = make(map[string]json.RawMessage)
	}
	embedRequest.Extra["type"] = json.RawMessage(`"embeddings"`)

	message, pubKey, err := p.prepareRequest(ctx, sessionID, embedRequest, provider)
	if err != nil {
		return nil, fmt.Errorf("failed to create embeddings request: %w", err)
	}

	startTime := time.Now().Unix()

	result, ttftMs, inputTokens, outputTokens, err := p.rpcRequestStreamV2(ctx, cb, provider.Url, message, pubKey, "embeddings", 0)

	// Handle errors with failover if enabled
	if err != nil {
		if !session.FailoverEnabled() {
			return nil, lib.WrapError(ErrProvider, err)
		}

		// Handle failover
		newSessionID, failoverErr := p.handleFailover(ctx, *session, cb)
		if failoverErr != nil {
			return nil, failoverErr
		}

		// Retry with new session
		return p.SendEmbeddings(ctx, newSessionID, embedRequest, cb)
	}

	if updateErr := p.updateSessionStats(ctx, *session, startTime, ttftMs, inputTokens, outputTokens); updateErr != nil {
		log.Error("Failed to update session stats", updateErr)
	}

	log.Infof("Successfully completed embeddings generation for session %s with TTFT: %dms, inputTokens: %d, outputTokens: %d", sessionID.Hex(), ttftMs, inputTokens, outputTokens)
	return result, nil
}

// SendDecisions sends a Decisions modality request (embeddings-parity plumbing).
// J7: Extra["type"] is stamped server-side as "decisions" (overwrite, never trust client).
// J4: uses CNodePNodeMaxRetries via requestType "decisions" (non-audio).
// J5: TEE attestation same as embeddings.
func (p *ProxyServiceSender) SendDecisions(ctx context.Context, sessionID common.Hash, decisionsRequest *gcs.DecisionsRequest, cb gcs.CompletionCallback) (interface{}, error) {
	requestID := lib.RequestIDFromContext(ctx)
	if requestID == "" {
		requestID = lib.GenerateRequestID()
	}
	log := p.log.With("request_id", requestID, "session_id", sessionID.Hex())

	session, provider, err := p.validateSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	if err := p.verifyTEEAttestation(ctx, provider.Url, provider.Addr, session.IsTee()); err != nil {
		log.Warnf("TEE attestation check failed: %s", err)
		return nil, lib.WrapError(ErrProvider, err)
	}

	// J2: never log full state/questions at info
	log.Infof("acquiring session semaphore for session %s (decisions)", sessionID.Hex())
	if err := p.sessionSema.Acquire(ctx, sessionID); err != nil {
		return nil, fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer p.sessionSema.Release(sessionID)
	log.Infof("acquired session semaphore for session %s (decisions)", sessionID.Hex())

	// J7: server-side overwrite of modality discriminant
	if decisionsRequest.Extra == nil {
		decisionsRequest.Extra = make(map[string]json.RawMessage)
	}
	decisionsRequest.Extra["type"] = json.RawMessage(`"decisions"`)

	message, pubKey, err := p.prepareRequest(ctx, sessionID, decisionsRequest, provider)
	if err != nil {
		return nil, fmt.Errorf("failed to create decisions request: %w", err)
	}

	startTime := time.Now().Unix()

	result, ttftMs, inputTokens, outputTokens, err := p.rpcRequestStreamV2(ctx, cb, provider.Url, message, pubKey, "decisions", 0)

	if err != nil {
		if !session.FailoverEnabled() {
			return nil, lib.WrapError(ErrProvider, err)
		}

		newSessionID, failoverErr := p.handleFailover(ctx, *session, cb)
		if failoverErr != nil {
			return nil, failoverErr
		}

		return p.SendDecisions(ctx, newSessionID, decisionsRequest, cb)
	}

	if updateErr := p.updateSessionStats(ctx, *session, startTime, ttftMs, inputTokens, outputTokens); updateErr != nil {
		log.Error("Failed to update session stats", updateErr)
	}

	log.Infof("Successfully completed decisions request for session %s with TTFT: %dms, inputTokens: %d, outputTokens: %d", sessionID.Hex(), ttftMs, inputTokens, outputTokens)
	return result, nil
}
