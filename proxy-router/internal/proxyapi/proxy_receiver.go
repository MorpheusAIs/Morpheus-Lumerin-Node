package proxyapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/aiengine"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/config"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	m "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	msg "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/storages"
	"github.com/ethereum/go-ethereum/common"
)

// BackendTEEVerifier is used by ProxyReceiver for backend LLM TEE attestation.
type BackendTEEVerifier interface {
	FastVerifyBackend(ctx context.Context, modelID string) error
}

// chatOnlyChecker is implemented by a backend verifier that knows which
// backends can protect chat completions only.
type chatOnlyChecker interface {
	ChatOnlyBackend(modelID string) bool
}

// chatOnlyEndpointChecker answers the same for an apiUrl the caller has
// already read from the model's config.
type chatOnlyEndpointChecker interface {
	ChatOnlyEndpoint(apiURL string) bool
}

// ErrChatOnlyBackend refuses a request that is not a chat completion for a
// model whose backend serves nothing else.
var ErrChatOnlyBackend = errors.New("this model's backend serves chat completions only")

// ModelHealthTracker receives live health signals from real session traffic
// so the model health self-report reflects failures immediately instead of
// waiting for the next scheduled probe sweep (implemented by
// modelhealth.Checker).
type ModelHealthTracker interface {
	ReportPromptSuccess(modelID common.Hash)
	// ReportPromptFailure records a failed prompt; upstreamStatus is the HTTP
	// status returned by the model backend (0 when the failure never got an
	// HTTP response, e.g. a transport error). An all-429 failure streak flips
	// the model to degraded instead of unhealthy.
	ReportPromptFailure(modelID common.Hash, upstreamStatus int)
	ReportTeeFailure(modelID common.Hash)
}

// ModelTagsProvider fetches blockchain model tags for TEE tag detection.
type ModelTagsProvider interface {
	GetModelTags(ctx context.Context, modelID common.Hash) ([]string, error)
}

type ProxyReceiver struct {
	privateKeyHex     lib.HexString
	publicKeyHex      lib.HexString
	chainID           *big.Int
	morRpc            *m.MORRPCMessage
	sessionStorage    *storages.SessionStorage
	aiEngine          *aiengine.AiEngine
	modelConfigLoader *config.ModelConfigLoader
	service           BidGetter
	sessionRepo       *sessionrepo.SessionRepositoryCached
	backendVerifier   BackendTEEVerifier
	modelTagsProvider ModelTagsProvider
	modelHealth       ModelHealthTracker
	video             videoProviderState
}

func NewProxyReceiver(privateKeyHex, publicKeyHex lib.HexString, sessionStorage *storages.SessionStorage, aiEngine *aiengine.AiEngine, chainID *big.Int, modelConfigLoader *config.ModelConfigLoader, blockchainService BidGetter, sessionRepo *sessionrepo.SessionRepositoryCached) *ProxyReceiver {
	return &ProxyReceiver{
		privateKeyHex:     privateKeyHex,
		publicKeyHex:      publicKeyHex,
		morRpc:            m.NewMorRpc(),
		aiEngine:          aiEngine,
		chainID:           chainID,
		modelConfigLoader: modelConfigLoader,
		service:           blockchainService,
		sessionStorage:    sessionStorage,
		sessionRepo:       sessionRepo,
	}
}

func (s *ProxyReceiver) SetBackendVerifier(bv BackendTEEVerifier) {
	s.backendVerifier = bv
}

func (s *ProxyReceiver) SetModelTagsProvider(p ModelTagsProvider) {
	s.modelTagsProvider = p
}

func (s *ProxyReceiver) SetModelHealthTracker(t ModelHealthTracker) {
	s.modelHealth = t
}

// isBackendFaultStatus reports whether an upstream error status indicates a
// problem with the model backend (or its configuration/billing) rather than
// with the consumer's request. Client-fault statuses (bad payload, too large,
// unprocessable) must not count towards the consecutive failure streak,
// otherwise a misbehaving consumer could flip a healthy model to unhealthy.
func isBackendFaultStatus(status int) bool {
	switch status {
	case 400, 403, 413, 422:
		return false
	}
	return true
}

// trackPromptResult feeds the outcome of a real session prompt into the model
// health tracker. engineErrStatus is the upstream HTTP status captured from
// an AiEngineErrorResponse (0 when the backend never returned an error
// response).
func (s *ProxyReceiver) trackPromptResult(modelID common.Hash, transportErr error, engineErrStatus int, gotEngineErr bool) {
	if s.modelHealth == nil {
		return
	}
	// A chat request to a video model is the client's mistake, not the
	// backend's: it must not mark the model unhealthy for video jobs.
	if errors.Is(transportErr, aiengine.ErrVideoNotSupported) {
		return
	}
	if transportErr != nil {
		s.modelHealth.ReportPromptFailure(modelID, 0)
		return
	}
	if gotEngineErr {
		if isBackendFaultStatus(engineErrStatus) {
			s.modelHealth.ReportPromptFailure(modelID, engineErrStatus)
		}
		// client-fault errors count neither as failure nor success
		return
	}
	s.modelHealth.ReportPromptSuccess(modelID)
}

// chatOnlyBackend reports whether the model's backend may be sent chat
// completions only. Without a verifier that knows, no backend is chat-only.
func (s *ProxyReceiver) chatOnlyBackend(modelID string) bool {
	checker, ok := s.backendVerifier.(chatOnlyChecker)
	return ok && checker.ChatOnlyBackend(modelID)
}

func (s *ProxyReceiver) isTeeModel(ctx context.Context, modelID common.Hash) bool {
	if s.modelTagsProvider == nil {
		return false
	}
	tags, err := s.modelTagsProvider.GetModelTags(ctx, modelID)
	if err != nil {
		return false
	}
	for _, t := range tags {
		if strings.ToLower(t) == "tee" {
			return true
		}
	}
	return false
}

// handleSessionError is a helper function to log errors and return consistent output
func handleError(err error, message string, sourceLog lib.ILogger) (int, int, int, error) {
	wrappedErr := lib.WrapError(fmt.Errorf("%s", message), err)
	sourceLog.Error(wrappedErr)
	return 0, 0, 0, wrappedErr
}

// updateUsageInResponse adds usage_from_provider field with calculated tokens
// Does NOT modify the original "usage" field from the LLM
func updateUsageInResponse(data *genericchatstorage.ChatCompletionResponseExtra, promptTokens, completionTokens int) {
	lib.SetUsageFromProvider(data, promptTokens, completionTokens)
}

// updateUsageInStreamResponse adds usage_from_provider field with calculated tokens
// Does NOT modify the original "usage" field from the LLM
func updateUsageInStreamResponse(data *genericchatstorage.ChatCompletionStreamResponseExtra, promptTokens, completionTokens int) {
	lib.SetUsageFromProvider(data, promptTokens, completionTokens)
}

// processAudioTranscription handles audio transcription request processing
func processAudioTranscription(message []byte, sourceLog lib.ILogger) (*genericchatstorage.AudioTranscriptionRequest, error) {
	var unknownReq map[string]interface{}
	if err := json.Unmarshal(message, &unknownReq); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal request"), err)
	}

	if unknownReq["type"] != "audio_transcription" {
		return nil, nil // Not an audio transcription request
	}

	var audioRequest *genericchatstorage.AudioTranscriptionRequest
	if err := json.Unmarshal(message, &audioRequest); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal audio request"), err)
	}
	delete(audioRequest.Extra, "type")

	return audioRequest, nil
}

func processAudioSpeech(message []byte, sourceLog lib.ILogger) (*genericchatstorage.AudioSpeechRequest, error) {
	var unknownReq map[string]interface{}
	if err := json.Unmarshal(message, &unknownReq); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal request"), err)
	}

	if unknownReq["type"] != "audio_speech" {
		return nil, nil
	}

	var audioRequest *genericchatstorage.AudioSpeechRequest
	if err := json.Unmarshal(message, &audioRequest); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal audio speech request"), err)
	}
	delete(audioRequest.Extra, "type")

	return audioRequest, nil
}

func processEmbeddings(message []byte, sourceLog lib.ILogger) (*genericchatstorage.EmbeddingsRequest, error) {
	var unknownReq map[string]interface{}
	if err := json.Unmarshal(message, &unknownReq); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal request"), err)
	}

	if unknownReq["type"] != "embeddings" {
		return nil, nil // Not an embeddings request
	}

	var embedRequest *genericchatstorage.EmbeddingsRequest
	if err := json.Unmarshal(message, &embedRequest); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal embeddings request"), err)
	}
	delete(embedRequest.Extra, "type")

	return embedRequest, nil
}

func processDecisions(message []byte, sourceLog lib.ILogger) (*genericchatstorage.DecisionsRequest, error) {
	var unknownReq map[string]interface{}
	if err := json.Unmarshal(message, &unknownReq); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal request"), err)
	}

	if unknownReq["type"] != "decisions" {
		return nil, nil // Not a decisions request
	}

	var decisionsRequest *genericchatstorage.DecisionsRequest
	if err := json.Unmarshal(message, &decisionsRequest); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal decisions request"), err)
	}
	delete(decisionsRequest.Extra, "type")
	if err := decisionsRequest.Validate(); err != nil {
		return nil, err
	}

	return decisionsRequest, nil
}

// processChatRequest handles chat completion request processing
func processChatRequest(message []byte, sourceLog lib.ILogger) (*genericchatstorage.OpenAICompletionRequestExtra, error) {
	var chatRequest *genericchatstorage.OpenAICompletionRequestExtra
	if err := json.Unmarshal(message, &chatRequest); err != nil {
		return nil, lib.WrapError(fmt.Errorf("failed to unmarshal chat request"), err)
	}
	return chatRequest, nil
}

// createCompletionCallback creates a callback function for handling completion chunks
func (s *ProxyReceiver) createCompletionCallback(
	ctx context.Context,
	startTime int64,
	userPubKey string,
	requestID string,
	sourceLog lib.ILogger,
	ttftMs *int,
	inputTokens *int,
	outputTokens *int,
	promptTokens int,
	sendResponse SendResponse,
	engineErr *engineErrCapture,
) genericchatstorage.CompletionCallback {
	// Track accumulated content for streaming responses. Reasoning ("thinking")
	// tokens are accumulated separately and folded into completion_tokens so
	// they are billed the same as regular output tokens.
	var accumulatedContent strings.Builder
	var accumulatedReasoning strings.Builder

	return func(ctx context.Context, completion genericchatstorage.Chunk, aiEngineErrorResponse *genericchatstorage.AiEngineErrorResponse) error {
		if aiEngineErrorResponse != nil {
			if engineErr != nil {
				engineErr.got = true
				engineErr.status = aiEngineErrorResponse.StatusCode
			}
			marshalledResponse, err := json.Marshal(aiEngineErrorResponse)
			if err != nil {
				return err
			}
			encryptedResponse, err := lib.EncryptString(string(marshalledResponse), lib.RemoveHexPrefix(userPubKey))
			if err != nil {
				return err
			}

			r, err := s.morRpc.ResponseError(
				encryptedResponse,
				s.privateKeyHex,
				requestID,
			)
			if err != nil {
				err := lib.WrapError(fmt.Errorf("failed to create response"), err)
				sourceLog.Error(err)
				return err
			}
			return sendResponse(r)
		}

		if *ttftMs == 0 {
			*ttftMs = int(time.Now().UnixMilli() - startTime)
		}

		isChunkControl := false
		if completion.Type() == genericchatstorage.ChunkTypeControl {
			isChunkControl = true
		}

		// Handle streaming vs non-streaming responses
		if completion.IsStreaming() && !isChunkControl {
			if streamChunk, ok := completion.(*genericchatstorage.ChunkStreaming); ok {
				if data, ok := streamChunk.Data().(*genericchatstorage.ChatCompletionStreamResponseExtra); ok {
					// Accumulate delta content
					if len(data.Choices) > 0 {
						accumulatedContent.WriteString(data.Choices[0].Delta.Content)
					}
					// Accumulate reasoning ("thinking") delta, if any
					accumulatedReasoning.WriteString(streamChunk.ReasoningContent())

					// Check if this is the final chunk (has finish_reason or Usage data)
					isFinalChunk := false
					if len(data.Choices) > 0 && data.Choices[0].FinishReason != "" {
						isFinalChunk = true
					}
					if data.Usage != nil {
						isFinalChunk = true
					}

					// On final chunk, calculate and update usage. Reasoning tokens
					// are counted as completion tokens.
					if isFinalChunk {
						completionTokens := lib.CountTokens(accumulatedContent.String()) + lib.CountTokens(accumulatedReasoning.String())
						updateUsageInStreamResponse(data, promptTokens, completionTokens)
						*inputTokens = promptTokens
						*outputTokens = completionTokens
					}
				}
			}
		} else if !isChunkControl {
			// Non-streaming: handle full response
			if textChunk, ok := completion.(*genericchatstorage.ChunkText); ok {
				if data, ok := textChunk.Data().(*genericchatstorage.ChatCompletionResponseExtra); ok {
					// Calculate completion tokens from the full response content.
					// Reasoning ("thinking") tokens are counted as completion tokens.
					completionContent := ""
					if len(data.Choices) > 0 {
						completionContent = data.Choices[0].Message.Content
					}
					completionTokens := lib.CountTokens(completionContent) + lib.CountTokens(data.ReasoningContent())
					updateUsageInResponse(data, promptTokens, completionTokens)
					*inputTokens = promptTokens
					*outputTokens = completionTokens
				}
			}
		}

		marshalledResponse, err := json.Marshal(completion.Data())
		if err != nil {
			return err
		}

		encryptedResponse, err := lib.EncryptString(string(marshalledResponse), lib.RemoveHexPrefix(userPubKey))
		if err != nil {
			return err
		}

		// Send response
		r, err := s.morRpc.SessionPromptResponse(
			encryptedResponse,
			s.privateKeyHex,
			requestID,
		)
		if err != nil {
			wrappedErr := lib.WrapError(fmt.Errorf("failed to create response"), err)
			sourceLog.Error(wrappedErr)
			return wrappedErr
		}

		return sendResponse(r)
	}
}

// engineErrCapture records whether the backend returned an error response
// during a prompt and with which upstream HTTP status (0 when unknown).
type engineErrCapture struct {
	got    bool
	status int
}

// recordActivity records the session activity
func (s *ProxyReceiver) recordActivity(ctx context.Context, session *sessionrepo.SessionModel, startTime int64, sourceLog lib.ILogger) {
	activity := storages.PromptActivity{
		SessionID: session.ID().Hex(),
		StartTime: startTime,
		EndTime:   time.Now().Unix(),
	}

	if err := s.sessionStorage.AddActivity(session.ModelID().Hex(), &activity); err != nil {
		sourceLog.Warnf("failed to store activity: %s", err)
	}
}

func (s *ProxyReceiver) SessionPrompt(ctx context.Context, requestID string, userPubKey string, payload []byte, sessionID common.Hash, sendResponse SendResponse, sourceLog lib.ILogger) (int, int, int, error) {
	ctx = lib.ContextWithRequestID(ctx, requestID)

	// Get session
	session, err := s.sessionRepo.GetSession(ctx, sessionID)
	if err != nil {
		return handleError(err, "failed to get session", sourceLog)
	}

	// Process request based on type
	var audioTranscriptionReq *genericchatstorage.AudioTranscriptionRequest
	var chatReq *genericchatstorage.OpenAICompletionRequestExtra
	var audioSpeechReq *genericchatstorage.AudioSpeechRequest
	var embeddingsReq *genericchatstorage.EmbeddingsRequest
	var decisionsReq *genericchatstorage.DecisionsRequest

	// Try to process as audio transcription first
	audioTranscriptionReq, err = processAudioTranscription(payload, sourceLog)
	if err != nil {
		return handleError(err, "failed to process audio transcription", sourceLog)
	}

	// If not audio transcription, try audio speech
	if audioTranscriptionReq == nil {
		audioSpeechReq, err = processAudioSpeech(payload, sourceLog)
		if err != nil {
			return handleError(err, "failed to process audio speech", sourceLog)
		}
	}

	// If not audio nor speech, try embeddings
	if audioTranscriptionReq == nil && audioSpeechReq == nil {
		embeddingsReq, err = processEmbeddings(payload, sourceLog)
		if err != nil {
			return handleError(err, "failed to process embeddings", sourceLog)
		}
	}

	// If not audio/embeddings, try decisions (before chat fallback)
	if audioTranscriptionReq == nil && audioSpeechReq == nil && embeddingsReq == nil {
		decisionsReq, err = processDecisions(payload, sourceLog)
		if err != nil {
			return handleError(err, "failed to process decisions", sourceLog)
		}
	}

	// If not a typed modality, process as chat completion
	if audioTranscriptionReq == nil && audioSpeechReq == nil && embeddingsReq == nil && decisionsReq == nil {
		chatReq, err = processChatRequest(payload, sourceLog)
		if err != nil {
			return handleError(err, "failed to process chat request", sourceLog)
		}
	} else if audioTranscriptionReq != nil && audioTranscriptionReq.FilePath != "" {
		if !IsManagedAudioPath(audioTranscriptionReq.FilePath) {
			return handleError(fmt.Errorf("client-supplied FilePath refused"), "invalid audio file path", sourceLog)
		}
		defer func() { _ = SafeRemoveManagedAudioPath(audioTranscriptionReq.FilePath) }()
	}

	// Refused before the backend is touched, and before trackPromptResult: the
	// request type is the consumer's choice, so a refusal must not count
	// against the model's health.
	if chatReq == nil && s.chatOnlyBackend(session.ModelID().Hex()) {
		return handleError(ErrChatOnlyBackend, "request type not supported", sourceLog)
	}

	if s.backendVerifier != nil && session.IsTee() {
		if verifyErr := s.backendVerifier.FastVerifyBackend(ctx, session.ModelID().Hex()); verifyErr != nil {
			if s.modelHealth != nil {
				s.modelHealth.ReportTeeFailure(session.ModelID())
			}
			return handleError(verifyErr, "LLM TEE verification failed", sourceLog)
		}
	}

	// Start timing and get adapter
	startTime := time.Now().UnixMilli()
	ttftMs, inputTokens, outputTokens := 0, 0, 0

	adapter, err := s.aiEngine.GetAdapter(ctx, common.Hash{}, session.ModelID(), common.Hash{}, false, false)
	if err != nil {
		return handleError(err, "failed to get adapter", sourceLog)
	}

	// Calculate prompt tokens from the request
	promptTokens := 0
	if chatReq != nil {
		promptTokens = lib.CountPromptTokens(chatReq.Messages)
	}

	// Create completion callback
	engineErr := &engineErrCapture{}
	cb := s.createCompletionCallback(ctx, startTime, userPubKey, requestID, sourceLog, &ttftMs, &inputTokens, &outputTokens, promptTokens, sendResponse, engineErr)

	// Process request with appropriate adapter method
	if audioTranscriptionReq != nil {
		sourceLog.Infof("Processing audio transcription request")
		err = adapter.AudioTranscription(ctx, audioTranscriptionReq, cb)
	} else if audioSpeechReq != nil {
		sourceLog.Infof("Processing audio speech request")
		err = adapter.AudioSpeech(ctx, audioSpeechReq, cb)
	} else if embeddingsReq != nil {
		sourceLog.Infof("Processing embeddings request")
		err = adapter.Embeddings(ctx, embeddingsReq, cb)
	} else if decisionsReq != nil {
		// J2: do not log full state/questions
		sourceLog.Infof("Processing decisions request")
		err = adapter.Decisions(ctx, decisionsReq, cb)
	} else {
		sourceLog.Infof("Processing chat completion request")
		err = adapter.Prompt(ctx, chatReq, cb)
	}

	s.trackPromptResult(session.ModelID(), err, engineErr.status, engineErr.got)

	if err != nil {
		return handleError(err, "failed to prompt", sourceLog)
	}

	// Record activity
	s.recordActivity(ctx, session, startTime, sourceLog)

	return ttftMs, inputTokens, outputTokens, nil
}

func (s *ProxyReceiver) SessionRequest(ctx context.Context, msgID string, reqID string, req *m.SessionReq, log lib.ILogger) (*msg.RpcResponse, error) {
	log.Infof("Received session request from %s, timestamp: %s", req.User, req.Timestamp)

	bid, err := s.service.GetBidByID(ctx, req.BidID)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to get bid"), err)
		log.Error(err)
		return nil, err
	}

	modelID := bid.ModelAgentId.String()

	if s.backendVerifier != nil && s.isTeeModel(ctx, bid.ModelAgentId) {
		if err := s.backendVerifier.FastVerifyBackend(ctx, modelID); err != nil {
			if s.modelHealth != nil {
				s.modelHealth.ReportTeeFailure(bid.ModelAgentId)
			}
			log.Errorf("LLM TEE verification failed for model %s: %s", modelID, err)
			return nil, fmt.Errorf("LLM TEE verification failed: %w", err)
		}
	}

	modelConfig := s.modelConfigLoader.ModelConfigFromID(modelID)
	capacityManager := CreateCapacityManager(modelConfig, s.sessionStorage, log)

	hasCapacity := capacityManager.HasCapacity(modelID)
	if !hasCapacity {
		err := fmt.Errorf("no capacity")
		log.Error(err)
		return nil, err
	}

	// Send response
	response, err := s.morRpc.InitiateSessionResponse(
		s.publicKeyHex,
		req.User,
		req.BidID,
		s.privateKeyHex,
		reqID,
		s.chainID,
	)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to create response"), err)
		log.Error(err)
		return nil, err
	}

	derivedAddr, err := lib.PubKeyBytesToAddr(req.Key)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("invalid session key"), err)
		log.Error(err)
		return nil, err
	}
	if derivedAddr != req.User {
		err := fmt.Errorf("session key does not match user wallet")
		log.Error(err)
		return nil, err
	}

	user := storages.User{
		Addr:   req.User.Hex(),
		PubKey: req.Key.Hex(),
	}

	// Bound write: the store re-checks key<->wallet so the invariant does not
	// depend on this call site alone.
	err = s.sessionStorage.AddUserBound(&user)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed store user"), err)
		log.Error(err)
		return nil, err
	}

	return response, nil
}

func (s *ProxyReceiver) SessionReport(ctx context.Context, msgID string, reqID string, session *storages.Session, sourceLog lib.ILogger) (*msg.RpcResponse, error) {
	sourceLog.Infof("received session report request for %s", session.Id)

	tps := 0
	ttft := 0
	for _, tpsVal := range session.TPSScaled1000Arr {
		tps += tpsVal
	}
	for _, ttftVal := range session.TTFTMsArr {
		ttft += ttftVal
	}

	if len(session.TPSScaled1000Arr) != 0 {
		tps /= len(session.TPSScaled1000Arr)
	}
	if len(session.TTFTMsArr) != 0 {
		ttft /= len(session.TTFTMsArr)
	}

	response, err := s.morRpc.SessionReportResponse(
		uint32(tps),
		uint32(ttft),
		uint32(session.InputTokens),
		uint32(session.OutputTokens),
		common.HexToHash(session.Id),
		s.privateKeyHex,
		reqID,
		s.chainID,
	)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to create response"), err)
		sourceLog.Error(err)
		return nil, err
	}

	return response, nil
}

func (s *ProxyReceiver) CallAgentTool(ctx context.Context, msgID string, reqID string, userPubKey string, req *m.CallAgentToolReq, sourceLog lib.ILogger) (*msg.RpcResponse, error) {
	sourceLog.Infof("received call agent tool request for %s", req.SessionID)

	var input map[string]interface{}

	err := json.Unmarshal([]byte(req.Message), &input)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to unmarshal prompt"), err)
		sourceLog.Error(err)
		return nil, err
	}

	session, err := s.sessionRepo.GetSession(ctx, req.SessionID)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to get session"), err)
		sourceLog.Error(err)
		return nil, err
	}

	result, err := s.aiEngine.CallAgentTool(ctx, common.Hash{}, session.ModelID(), req.ToolName, input)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to call agent tool"), err)
		sourceLog.Error(err)
		return nil, err
	}

	marshalledResult, err := json.Marshal(result)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to marshal result"), err)
		sourceLog.Error(err)
		return nil, err
	}

	encryptedResponse, err := lib.EncryptString(string(marshalledResult), lib.RemoveHexPrefix(userPubKey))
	if err != nil {
		return nil, err
	}

	response, err := s.morRpc.CallAgentToolResponse(
		string(encryptedResponse),
		s.privateKeyHex,
		reqID,
	)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to create response"), err)
		sourceLog.Error(err)
		return nil, err
	}

	return response, nil
}

func (s *ProxyReceiver) GetAgentTools(ctx context.Context, msgID string, reqID string, userPubKey string, req *m.GetAgentToolsReq, sourceLog lib.ILogger) (*msg.RpcResponse, error) {
	sourceLog.Infof("received get agent tools request for %s", req.SessionID)

	session, err := s.sessionRepo.GetSession(ctx, req.SessionID)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to get session"), err)
		sourceLog.Error(err)
		return nil, err
	}

	tools, err := s.aiEngine.GetAgentTools(ctx, common.Hash{}, session.ModelID())
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to get agent tools"), err)
		sourceLog.Error(err)
		return nil, err
	}

	marshalledTools, err := json.Marshal(tools)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to marshal tools"), err)
		sourceLog.Error(err)
		return nil, err
	}

	encryptedResponse, err := lib.EncryptString(string(marshalledTools), lib.RemoveHexPrefix(userPubKey))
	if err != nil {
		return nil, err
	}

	response, err := s.morRpc.GetAgentToolsResponse(
		encryptedResponse,
		s.privateKeyHex,
		reqID,
	)
	if err != nil {
		err := lib.WrapError(fmt.Errorf("failed to create response"), err)
		sourceLog.Error(err)
		return nil, err
	}

	return response, nil
}
