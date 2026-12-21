package proxyapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/config"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	m "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	msg "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/storages"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-playground/validator/v10"
)

type MORRPCController struct {
	service        *ProxyReceiver
	sessionRepo    *sessionrepo.SessionRepositoryCached
	validator      *validator.Validate
	sessionStorage *storages.SessionStorage
	morRpc         *m.MORRPCMessage
	prKey          lib.HexString
	providerAddr   common.Address       // address of this node's signing key; derived from prKey
	authResolver   ProviderAuthResolver // maps an on-chain provider to the key that signs for it
	streamManager  *StreamingSessionManager
	sessionSema    *SessionSemaphore // Limits to 1 concurrent request per session
	modelHealth    system.ModelHealthReporter
	relayClient    *http.Client // every request of the NEAR relay
}

type SendResponse func(*msg.RpcResponse) error

var (
	ErrUnknownMethod = fmt.Errorf("unknown method")
)

func NewMORRPCController(service *ProxyReceiver, validator *validator.Validate, sessionRepo *sessionrepo.SessionRepositoryCached, sessionStorage *storages.SessionStorage, prKey lib.HexString, modelHealth system.ModelHealthReporter) *MORRPCController {
	// Best effort: an unparseable key leaves providerAddr zero, which no
	// on-chain session can match, so the provider-binding check fails closed.
	providerAddr, _ := lib.PrivKeyBytesToAddr(prKey)

	c := &MORRPCController{
		service:        service,
		validator:      validator,
		sessionStorage: sessionStorage,
		sessionRepo:    sessionRepo,
		morRpc:         m.NewMorRpc(),
		prKey:          prKey,
		providerAddr:   providerAddr,
		streamManager:  NewStreamingSessionManager(),
		sessionSema:    NewSessionSemaphore(),
		modelHealth:    modelHealth,
		relayClient:    newRelayClient(),
	}

	return c
}

// SetProviderAuthResolver enables serving sessions whose on-chain provider is a
// contract (e.g. a custody contract) that authorizes this node's key via owner().
// Without a resolver only sessions opened directly against this node's address
// are accepted.
func (s *MORRPCController) SetProviderAuthResolver(r ProviderAuthResolver) {
	s.authResolver = r
}

// capabilities is what this provider advertises on network.capabilities.
func (s *MORRPCController) capabilities() []string {
	return []string{m.CapPromptEncryptionECIES}
}

// openContent recovers the plaintext of a content field of an authenticated
// request. Call it only after VerifySignature: the Enc marker is part of the
// signed payload, so by then it is known to be the consumer's own declaration.
func (s *MORRPCController) openContent(method, enc, content string, sourceLog lib.ILogger) ([]byte, error) {
	plain, encrypted, err := openContent(enc, content, s.prKey)
	if err != nil {
		sourceLog.Warnf("%s content rejected: %s", method, err)
		return nil, err
	}
	if !encrypted {
		sourceLog.Debugf("%s content received unencrypted", method)
	}
	return plain, nil
}

// openContent recovers the plaintext of a consumer -> provider content field
// (session.prompt, session.prompt.stream.chunk/end, agent.call_tool) according
// to its Enc marker. EncECIES content is ECIES-encrypted to this node's key,
// mirroring lib.DecryptString on the consumer side for provider responses;
// an empty marker is unencrypted content from a consumer that does not
// encrypt. The second result reports whether the content arrived encrypted.
func openContent(enc, content string, nodePrKey lib.HexString) ([]byte, bool, error) {
	switch enc {
	case m.EncECIES:
		plain, err := lib.DecryptString(content, nodePrKey.Hex())
		if err != nil {
			return nil, false, lib.WrapError(ErrContentDecrypt, err)
		}
		return []byte(plain), true, nil
	case "":
		return []byte(content), false, nil
	default:
		return nil, false, lib.WrapError(ErrUnsupportedContentEncoding, fmt.Errorf("enc=%q", enc))
	}
}

// servesProvider reports whether this node is the legitimate server for sessions
// opened against providerAddr: either the address is this node's key, or the
// provider is a contract whose authorized signer is this node's key. Fails
// closed on a zero/unknown node address or a resolver error.
func (s *MORRPCController) servesProvider(ctx context.Context, providerAddr common.Address) bool {
	if s.providerAddr == (common.Address{}) {
		return false
	}
	if providerAddr == s.providerAddr {
		return true
	}
	if s.authResolver == nil {
		return false
	}
	signer, err := s.authResolver.AuthorizedSigner(ctx, providerAddr)
	if err != nil {
		return false
	}
	return signer == s.providerAddr
}

// sessionUserPubKey loads the stored public key for the session owner and
// requires that it actually derives to that wallet address. The stored record
// is treated as a cache, not as a trust anchor: a stale or mismatched entry
// cannot authenticate requests for a session it does not own.
func (s *MORRPCController) sessionUserPubKey(userAddr common.Address) (*storages.User, lib.HexString, error) {
	user, err := s.sessionStorage.GetUser(userAddr.Hex())
	if err != nil {
		return nil, nil, fmt.Errorf("error reading user: %w", err)
	}
	if user == nil {
		return nil, nil, fmt.Errorf("user not found")
	}

	pubKeyHex, err := lib.StringToHexString(user.PubKey)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid pubkey %s", err)
	}

	derived, err := lib.PubKeyBytesToAddr(pubKeyHex)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid pubkey %s", err)
	}
	if derived != userAddr {
		return nil, nil, fmt.Errorf("stored key does not match session user")
	}

	return user, pubKeyHex, nil
}

func (s *MORRPCController) Handle(ctx context.Context, msg m.RPCMessage, sourceLog lib.ILogger, sendResponse SendResponse) error {
	sourceLog.Debugf("received TCP message with method %s", msg.Method)
	switch msg.Method {
	case "network.ping":
		return s.networkPing(ctx, msg, sendResponse, sourceLog)
	case "network.capabilities":
		return s.networkCapabilities(ctx, msg, sendResponse, sourceLog)
	case "network.relay.describe":
		return s.networkRelayDescribe(ctx, msg, sendResponse, sourceLog)
	case "network.relay":
		return s.networkRelay(ctx, msg, sendResponse, sourceLog)
	case "session.request":
		return s.sessionRequest(ctx, msg, sendResponse, sourceLog)
	case "session.prompt":
		return s.sessionPrompt(ctx, msg, sendResponse, sourceLog)
	case "session.report":
		return s.sessionReport(ctx, msg, sendResponse, sourceLog)
	case "session.relay":
		return s.sessionRelay(ctx, msg, sendResponse, sourceLog)
	case "agent.call_tool":
		return s.callAgentTool(ctx, msg, sendResponse, sourceLog)
	case "agent.get_tools":
		return s.getAgentTools(ctx, msg, sendResponse, sourceLog)
	case "session.prompt.stream.start":
		return s.sessionPromptStreamStart(ctx, msg, sendResponse, sourceLog)
	case "session.prompt.stream.chunk":
		return s.sessionPromptStreamChunk(ctx, msg, sendResponse, sourceLog)
	case "session.prompt.stream.end":
		return s.sessionPromptStreamEnd(ctx, msg, sendResponse, sourceLog)
	case "session.video.create":
		return s.sessionVideoCreate(ctx, msg, sendResponse, sourceLog)
	case "session.video.status":
		return s.sessionVideoStatus(ctx, msg, sendResponse, sourceLog)
	default:
		return lib.WrapError(ErrUnknownMethod, fmt.Errorf("unknown method: %s", msg.Method))
	}
}

var (
	ErrValidation                 = fmt.Errorf("request validation failed")
	ErrUnmarshal                  = fmt.Errorf("failed to unmarshal request")
	ErrGenerateReport             = fmt.Errorf("failed to generate report")
	ErrContentDecrypt             = fmt.Errorf("failed to decrypt content")
	ErrUnsupportedContentEncoding = fmt.Errorf("unsupported content encoding")
)

func (s *MORRPCController) networkPing(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.PingReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	var models []system.ModelHealthReport
	if s.modelHealth != nil {
		models = s.modelHealth.GetReports()
	}
	if s.service != nil {
		models = s.service.withVideoGuides(models, sourceLog)
		models = s.service.withRelayMarks(ctx, models)
	}

	res, err := s.morRpc.PongResponce(msg.ID, s.prKey, req.Nonce, config.BuildVersion, models)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

// networkCapabilities answers with the signed list of optional features this
// provider supports. It needs no session and no stored user: it is the first
// thing a consumer asks before deciding how to talk to us.
func (s *MORRPCController) networkCapabilities(_ context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.CapabilitiesReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	res, err := s.morRpc.CapabilitiesResponse(msg.ID, s.prKey, req.Nonce, s.capabilities())
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

func (s *MORRPCController) sessionRequest(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}
	sig := req.Signature
	req.Signature = lib.HexString{}
	isValid := s.morRpc.VerifySignature(req, sig, req.Key, sourceLog)
	if !isValid {
		err := ErrInvalidSig
		sourceLog.Error(err)
		return err
	}

	res, err := s.service.SessionRequest(ctx, msg.ID, msg.ID, &req, sourceLog)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

func (s *MORRPCController) sessionPrompt(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionPromptReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	sourceLog = sourceLog.With("session_id", req.SessionID.Hex())
	sourceLog.Debugf("received prompt from session %s, timestamp: %d", req.SessionID, req.Timestamp)

	// Validate session exists and is not expired
	session, err := s.isSessionValid(ctx, req.SessionID, req.Timestamp)
	if err != nil {
		return err
	}

	user, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	// Acquire session semaphore to ensure only 1 concurrent request per session
	// This will block if another request is already being processed for this session
	sourceLog.Debugf("acquiring session semaphore for session %s", req.SessionID.Hex())
	if err := s.sessionSema.Acquire(ctx, req.SessionID); err != nil {
		return fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer s.sessionSema.Release(req.SessionID)
	sourceLog.Debugf("acquired session semaphore for session %s", req.SessionID.Hex())

	payload, err := s.openContent(msg.Method, req.Enc, req.Message, sourceLog)
	if err != nil {
		return err
	}

	now := time.Now().Unix()
	ttftMs, inputTokens, outputTokens, err := s.service.SessionPrompt(ctx, msg.ID, user.PubKey, payload, req.SessionID, sendResponse, sourceLog)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	requestDuration := int(time.Now().Unix() - now)
	if requestDuration == 0 {
		requestDuration = 1
	}

	tpsScaled1000 := outputTokens * 1000 / requestDuration
	session.AddStats(tpsScaled1000, ttftMs, inputTokens, outputTokens)

	err = s.sessionRepo.SaveSession(ctx, session)
	if err != nil {
		return fmt.Errorf("failed to save session %s", err)
	}
	return nil
}

func (s *MORRPCController) sessionReport(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionReportReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		err := lib.WrapError(ErrUnmarshal, err)
		sourceLog.Error(err)
		return err
	}

	if err := s.validator.Struct(req); err != nil {
		err := lib.WrapError(ErrValidation, err)
		sourceLog.Error(err)
		return err
	}

	sessionID := req.Message
	sourceLog.Debugf("Requested report from session %s, timestamp: %s", sessionID, req.Timestamp)
	session, err := s.sessionStorage.GetSession(sessionID)
	if err != nil {
		sourceLog.Errorf("error reading session: %s", err)
		return fmt.Errorf("error reading session: %w", err)
	}
	if session == nil {
		err := fmt.Errorf("session not found")
		sourceLog.Error(err)
		return err
	}
	// Deliberately no expiry gate here. The consumer's auto-closer only runs
	// after EndsAt, and CloseSession asks for this report first; refusing it
	// forces a user-signed receipt, which the contract records as a dispute
	// against the provider. Stale receipts are already rejected on-chain
	// (SIGNATURE_TTL) and the session cannot be closed twice. Provider and
	// signer binding below still fully gate who can obtain a report.
	//
	// Same provider binding as prompt/stream (isSessionValid); fail closed on
	// a missing or foreign provider address.
	if !s.servesProvider(ctx, common.HexToAddress(session.ProviderAddr)) {
		err := fmt.Errorf("session not bound to this provider")
		sourceLog.Error(err)
		return err
	}

	_, pubKeyHex, err := s.sessionUserPubKey(common.HexToAddress(session.UserAddr))
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	res, err := s.service.SessionReport(ctx, msg.ID, msg.ID, session, sourceLog)
	if err != nil {
		sourceLog.Error(err)
		return ErrGenerateReport
	}

	return sendResponse(res)
}

func (s *MORRPCController) callAgentTool(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.CallAgentToolReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	// Validate session exists and is not expired
	session, err := s.isSessionValid(ctx, req.SessionID, req.Timestamp)
	if err != nil {
		return err
	}

	user, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	input, err := s.openContent(msg.Method, req.Enc, req.Message, sourceLog)
	if err != nil {
		return err
	}
	req.Message = string(input)
	req.Enc = ""

	res, err := s.service.CallAgentTool(ctx, msg.ID, msg.ID, user.PubKey, &req, sourceLog)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

func (s *MORRPCController) getAgentTools(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.GetAgentToolsReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	// Validate session exists and is not expired
	session, err := s.isSessionValid(ctx, req.SessionID, req.Timestamp)
	if err != nil {
		return err
	}

	user, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	res, err := s.service.GetAgentTools(ctx, msg.ID, msg.ID, user.PubKey, &req, sourceLog)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

func (s *MORRPCController) sessionPromptStreamStart(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionPromptStreamStartReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	// Validate session exists and is not expired
	session, err := s.isSessionValid(ctx, req.SessionID, req.Timestamp)
	if err != nil {
		return err
	}

	// Verify user signature
	_, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	// Clean up expired sessions
	s.streamManager.CleanupExpiredSessions()

	// The client streamID is validated and used only as an in-memory key scoped
	// to this session; the temp file path is server-generated.
	streamSession, err := s.streamManager.CreateSession(req.StreamID, req.SessionID.Hex(), req.TotalChunks, req.FileSize, req.ContentType)
	if err != nil {
		return fmt.Errorf("failed to create streaming session: %s", err)
	}

	sourceLog.Debugf("started audio streaming session %s for session %s, total chunks: %d, file size: %d",
		streamSession.StreamID, req.SessionID.Hex(), req.TotalChunks, req.FileSize)

	// Echo the stream ID so existing consumers keep working unchanged
	res, err := s.morRpc.SessionPromptStreamStartResponse(streamSession.StreamID, "started", s.prKey, msg.ID)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

func (s *MORRPCController) sessionPromptStreamChunk(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionPromptStreamChunkReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	// Validate session exists and is not expired
	session, err := s.isSessionValid(ctx, req.SessionID, req.Timestamp)
	if err != nil {
		return err
	}

	// Verify user signature
	_, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	// Recover the raw chunk: ECIES ciphertext carries the bytes directly;
	// legacy plaintext carries them base64-encoded.
	chunkData, err := s.openContent(msg.Method, req.Enc, req.ChunkData, sourceLog)
	if err != nil {
		return err
	}
	if req.Enc == "" {
		chunkData, err = base64.StdEncoding.DecodeString(string(chunkData))
		if err != nil {
			return fmt.Errorf("failed to decode chunk data: %s", err)
		}
	}

	// Lookup is scoped to the calling session; ordering and size bounds are
	// enforced inside the manager under its lock.
	streamSession, err := s.streamManager.AppendChunk(req.StreamID, req.SessionID.Hex(), req.ChunkIndex, chunkData)
	if err != nil {
		return err
	}

	sourceLog.Debugf("received chunk %d/%d for stream %s, size: %d bytes",
		req.ChunkIndex+1, streamSession.TotalChunks, req.StreamID, len(chunkData))

	// Send success response
	res, err := s.morRpc.SessionPromptStreamChunkResponse(req.StreamID, req.ChunkIndex, "received", s.prKey, msg.ID)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	return sendResponse(res)
}

func (s *MORRPCController) sessionPromptStreamEnd(ctx context.Context, msg m.RPCMessage, sendResponse SendResponse, sourceLog lib.ILogger) error {
	var req m.SessionPromptStreamEndReq
	err := json.Unmarshal(msg.Params, &req)
	if err != nil {
		return lib.WrapError(ErrUnmarshal, err)
	}

	if err := s.validator.Struct(req); err != nil {
		return lib.WrapError(ErrValidation, err)
	}

	// Validate session exists and is not expired
	session, err := s.isSessionValid(ctx, req.SessionID, req.Timestamp)
	if err != nil {
		return err
	}

	// Verify user signature
	user, pubKeyHex, err := s.sessionUserPubKey(session.UserAddr())
	if err != nil {
		return err
	}

	sig := req.Signature
	req.Signature = lib.HexString{}

	isValid := s.morRpc.VerifySignature(req, sig, pubKeyHex, sourceLog)
	if !isValid {
		err := fmt.Errorf("invalid signature")
		sourceLog.Error(err)
		return err
	}

	audioRequestParam, err := s.openContent(msg.Method, req.Enc, req.AudioRequestParam, sourceLog)
	if err != nil {
		return err
	}

	// Get streaming session (lookup is scoped to the calling session)
	streamSession, exists := s.streamManager.GetSession(req.StreamID, req.SessionID.Hex())
	if !exists {
		return fmt.Errorf("streaming session %s not found", req.StreamID)
	}

	// Validate all chunks and all declared bytes received
	if streamSession.ChunkCount != streamSession.TotalChunks {
		return fmt.Errorf("incomplete stream: received %d chunks, expected %d", streamSession.ChunkCount, streamSession.TotalChunks)
	}
	if streamSession.BytesWritten != streamSession.FileSize {
		return fmt.Errorf("incomplete stream: received %d bytes, expected %d", streamSession.BytesWritten, streamSession.FileSize)
	}

	sourceLog.Debugf("completed audio streaming session %s, temp file: %s", req.StreamID, streamSession.TempFilePath)

	// Acquire session semaphore to ensure only 1 concurrent request per session
	sourceLog.Debugf("acquiring session semaphore for session %s (stream end)", req.SessionID.Hex())
	if err := s.sessionSema.Acquire(ctx, req.SessionID); err != nil {
		return fmt.Errorf("request cancelled while waiting in queue: %w", err)
	}
	defer s.sessionSema.Release(req.SessionID)
	sourceLog.Debugf("acquired session semaphore for session %s (stream end)", req.SessionID.Hex())

	// Process the complete audio file
	err = s.processStreamedAudioFile(ctx, session, streamSession.TempFilePath, string(audioRequestParam), msg.ID, user.PubKey, req.SessionID, sendResponse, sourceLog)
	if err != nil {
		// Clean up streaming session on error
		s.streamManager.RemoveSession(req.StreamID, req.SessionID.Hex())
		sourceLog.Errorf("failed to process streamed audio file: %s", err)
		return err
	}

	// Clean up streaming session after successful processing
	s.streamManager.RemoveSession(req.StreamID, req.SessionID.Hex())

	sourceLog.Debugf("processed streamed audio file for session %s", req.SessionID.Hex())

	// The response is sent by the streaming callback, so we don't send one here
	return nil
}

func (s *MORRPCController) processStreamedAudioFile(ctx context.Context, session *sessionrepo.SessionModel, tempFilePath string, audioRequestParam string, requestID string, userPubKey string, sessionID common.Hash, sendResponse SendResponse, sourceLog lib.ILogger) error {
	// Parse the audio request parameters
	var audioParams map[string]interface{}
	err := json.Unmarshal([]byte(audioRequestParam), &audioParams)
	if err != nil {
		return fmt.Errorf("failed to parse audio request parameters: %s", err)
	}

	// Add the file path to the parameters
	audioParams["FilePath"] = tempFilePath

	payload, err := json.Marshal(audioParams)
	if err != nil {
		return fmt.Errorf("failed to serialize audio request parameters: %s", err)
	}

	now := time.Now().Unix()
	ttftMs, inputTokens, outputTokens, err := s.service.SessionPrompt(ctx, requestID, userPubKey, payload, sessionID, sendResponse, sourceLog)
	if err != nil {
		sourceLog.Error(err)
		return err
	}

	requestDuration := int(time.Now().Unix() - now)
	if requestDuration == 0 {
		requestDuration = 1
	}

	tpsScaled1000 := outputTokens * 1000 / requestDuration
	session.AddStats(tpsScaled1000, ttftMs, inputTokens, outputTokens)

	err = s.sessionRepo.SaveSession(ctx, session)
	if err != nil {
		return fmt.Errorf("failed to save session %s", err)
	}
	return nil
}

// isSessionValid is the check of every method that carries content this node
// reads. A model served only through a NEAR relay must not get any: its content
// is for NEAR alone.
func (s *MORRPCController) isSessionValid(ctx context.Context, sessionID common.Hash, reqTimestamp uint64) (*sessionrepo.SessionModel, error) {
	session, err := s.activeSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if _, ok := s.service.relayOnly(ctx, session.ModelID(), false); ok {
		return nil, ErrNearRelayOnly
	}
	return session, nil
}

// activeSession validates that the session exists and is not expired
func (s *MORRPCController) activeSession(ctx context.Context, sessionID common.Hash) (*sessionrepo.SessionModel, error) {
	session, err := s.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("session cannot be loaded %s", err)
	}

	isSessionExpired := sessionExpiredByServerTime(session.EndsAt().Uint64(), uint64(time.Now().UnixMilli()))
	if isSessionExpired {
		return nil, fmt.Errorf("session expired")
	}

	// A session is only usable on the provider it was opened with (directly,
	// or via a contract provider that authorizes this node's key)
	if !s.servesProvider(ctx, session.ProviderAddr()) {
		return nil, fmt.Errorf("session not bound to this provider")
	}
	return session, nil
}
