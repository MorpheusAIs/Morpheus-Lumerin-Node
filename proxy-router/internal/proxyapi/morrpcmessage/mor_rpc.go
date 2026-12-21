package morrpcmesssage

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type MORRPCMessage struct{}

func NewMorRpc() *MORRPCMessage {
	return &MORRPCMessage{}
}

// RESPONSES

func (m *MORRPCMessage) PongResponce(requestId string, providerPrKey lib.HexString, nonce lib.HexString, version string, models []system.ModelHealthReport) (*RpcResponse, error) {
	params := PongRes{
		Nonce:   nonce,
		Version: version,
	}
	signature, err := m.generateSignature(params, providerPrKey)
	if err != nil {
		return &RpcResponse{}, err
	}

	// set after signing so the signed payload stays compatible with older
	// consumers that don't know the models field (see PongRes)
	params.Models = models
	params.Signature = signature
	// Older consumers reject a pong with this signature when they restore a
	// session. A NEAR relay mark does not need it, so marks alone do not add it.
	if slices.ContainsFunc(models, func(r system.ModelHealthReport) bool { return r.RelayStatus == "" }) {
		// json.Marshal is deterministic: these are the bytes the models field
		// carries inside the response below.
		modelsJSON, err := json.Marshal(models)
		if err != nil {
			return &RpcResponse{}, err
		}
		modelsSig, err := m.signBytes(modelsJSON, providerPrKey)
		if err != nil {
			return &RpcResponse{}, err
		}
		params.ModelsSignature = modelsSig
	}

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

// CapabilitiesResponse answers network.capabilities. Unlike PongRes.Models the
// capability list is inside the signed payload: a consumer must be able to
// trust that nothing was stripped in transit before it decides how to encode.
func (m *MORRPCMessage) CapabilitiesResponse(requestId string, providerPrKey lib.HexString, nonce lib.HexString, capabilities []string) (*RpcResponse, error) {
	if capabilities == nil {
		capabilities = []string{}
	}
	params := CapabilitiesRes{
		Nonce:        nonce,
		Capabilities: capabilities,
		Timestamp:    m.generateTimestamp(),
	}
	signature, err := m.generateSignature(params, providerPrKey)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}
	paramsJSON := json.RawMessage(paramsBytes)
	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

// RelayDescribeResponse answers network.relay.describe.
func (m *MORRPCMessage) RelayDescribeResponse(requestId string, providerPrKey lib.HexString, descriptor RelayDescriptor) (*RpcResponse, error) {
	// json.Marshal is deterministic: these are the bytes the describe field
	// carries inside the response below.
	describe, err := json.Marshal(descriptor)
	if err != nil {
		return &RpcResponse{}, err
	}
	signature, err := m.signBytes(describe, providerPrKey)
	if err != nil {
		return &RpcResponse{}, err
	}
	return m.unsignedResponse(requestId, RelayDescribeRes{Describe: describe, Signature: signature})
}

// RelayFrameResponse is one frame of the answer to network.relay and session.relay.
func (m *MORRPCMessage) RelayFrameResponse(requestId string, frame RelayFrame) (*RpcResponse, error) {
	return m.unsignedResponse(requestId, frame)
}

// unsignedResponse wraps a result that carries no signature of its own.
func (m *MORRPCMessage) unsignedResponse(requestId string, result any) (*RpcResponse, error) {
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return &RpcResponse{}, err
	}
	resultJSON := json.RawMessage(resultBytes)
	return &RpcResponse{
		ID:     requestId,
		Result: &resultJSON,
	}, nil
}

func (m *MORRPCMessage) InitiateSessionResponse(providerPubKey lib.HexString, userAddr common.Address, bidID common.Hash, providerPrivateKeyHex lib.HexString, requestID string, chainID *big.Int) (*RpcResponse, error) {
	timestamp := m.generateTimestamp()

	approval, err := lib.EncodeAbiParameters(approvalAbi, []interface{}{bidID, chainID, userAddr, big.NewInt(int64(timestamp))})
	if err != nil {
		return &RpcResponse{}, err
	}
	approvalSig, err := lib.SignEthMessageV2(approval, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}

	params := SessionRes{
		PubKey:      providerPubKey,
		Approval:    approval,
		ApprovalSig: approvalSig,
		User:        userAddr,
		Timestamp:   timestamp,
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}

	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestID,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) SessionReportResponse(tps uint32, ttfp uint32, inputTokens uint32, outputTokens uint32, sessionID common.Hash, providerPrivateKeyHex lib.HexString, requestID string, chainID *big.Int) (*RpcResponse, error) {
	timestamp := m.generateTimestamp()

	report, err := lib.EncodeAbiParameters(sessionReportAbi, []interface{}{sessionID, chainID, big.NewInt(int64(timestamp)), tps, ttfp, inputTokens, outputTokens})
	if err != nil {
		return &RpcResponse{}, err
	}

	signedReport, err := lib.SignEthMessageV2(report, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}

	params := SessionReportRes{
		Timestamp:    timestamp,
		Message:      report,
		SignedReport: signedReport,
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}

	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestID,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) SessionPromptResponse(message string, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := SessionPromptRes{
		Message:   message,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) SessionReport(sessionID string, start uint, end uint, prompts uint, tokens uint, reqs []ReqObject, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := ReportRes{
		Message: &SessionReport{
			SessionID: sessionID,
			Start:     start,
			End:       end,
			Prompts:   prompts,
			Tokens:    tokens,
			Reqs:      reqs,
		},
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) CallAgentToolResponse(message string, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := CallAgentToolRes{
		Message:   message,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) GetAgentToolsResponse(message string, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := GetAgentToolsRes{
		Message:   message,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

// Audio streaming response methods
func (m *MORRPCMessage) SessionPromptStreamStartResponse(streamID string, status string, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := SessionPromptStreamStartRes{
		StreamID:  streamID,
		Status:    status,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) SessionPromptStreamChunkResponse(streamID string, chunkIndex uint32, status string, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := SessionPromptStreamChunkRes{
		StreamID:   streamID,
		ChunkIndex: chunkIndex,
		Status:     status,
		Timestamp:  m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

func (m *MORRPCMessage) SessionPromptStreamEndResponse(streamID string, message string, providerPrivateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params := SessionPromptStreamEndRes{
		StreamID:  streamID,
		Message:   message,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, providerPrivateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params.Signature = signature

	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return &RpcResponse{}, err
	}

	paramsJSON := json.RawMessage(paramsBytes)

	return &RpcResponse{
		ID:     requestId,
		Result: &paramsJSON,
	}, nil
}

// ERRORS

func (m *MORRPCMessage) ResponseError(message string, privateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	params2 := RpcError{
		Message: message,
		Code:    400,
		Data: RPCErrorData{
			Timestamp: m.generateTimestamp(),
		},
	}

	signature, err := m.generateSignature(params2, privateKeyHex)
	if err != nil {
		return &RpcResponse{}, err
	}
	params2.Data.Signature = signature

	return &RpcResponse{
		ID:    requestId,
		Error: &params2,
	}, nil
}

func (m *MORRPCMessage) AuthError(privateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	return m.ResponseError("Failed to authenticate signature", privateKeyHex, requestId)
}

func (m *MORRPCMessage) OutOfCapacityError(privateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	return m.ResponseError("Provider at capacity", privateKeyHex, requestId)
}

func (m *MORRPCMessage) SessionClosedError(privateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	return m.ResponseError("Session is closed", privateKeyHex, requestId)
}

func (m *MORRPCMessage) SpendLimitError(privateKeyHex lib.HexString, requestId string) (*RpcResponse, error) {
	return m.ResponseError("Over spend limit", privateKeyHex, requestId)
}

// REQUESTS

func (m *MORRPCMessage) PingRequest(requestId string, userPrivateKeyHex lib.HexString, nonce lib.HexString) (*RPCMessage, error) {
	params := PingReq{
		Nonce: nonce,
	}
	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: "network.ping",
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) CapabilitiesRequest(requestId string, userPrivateKeyHex lib.HexString, nonce lib.HexString) (*RPCMessage, error) {
	params := CapabilitiesReq{
		Nonce: nonce,
	}
	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: "network.capabilities",
		Params: serializedParams,
	}, nil
}

// RelayDescribeRequest asks whether the provider relays the model to NEAR.
func (m *MORRPCMessage) RelayDescribeRequest(requestId string, nonce lib.HexString, modelID common.Hash) (*RPCMessage, error) {
	return m.unsignedRequest(requestId, "network.relay.describe", RelayDescribeReq{Nonce: nonce, ModelID: modelID})
}

// RelayRequest carries an OHTTP request outside any session.
func (m *MORRPCMessage) RelayRequest(requestId string, body []byte) (*RPCMessage, error) {
	return m.unsignedRequest(requestId, "network.relay", RelayReq{Body: body})
}

// unsignedRequest wraps the params of a method that anyone may call.
func (m *MORRPCMessage) unsignedRequest(requestId string, method string, params any) (*RPCMessage, error) {
	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}
	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

// SessionRelayRequest carries an OHTTP request of a session, signed by its user.
func (m *MORRPCMessage) SessionRelayRequest(sessionID common.Hash, body []byte, userPrivateKeyHex lib.HexString, requestId string) (*RPCMessage, error) {
	params := SessionRelayReq{
		SessionID: sessionID,
		Body:      body,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: "session.relay",
		Params: serializedParams,
	}, nil
}

// encodeContent prepares a consumer -> provider content field. With encrypt
// set it returns hex(ECIES(plain)) under providerPubKey and the EncECIES
// marker, exactly mirroring how the provider encrypts responses to the
// consumer key (lib.EncryptString). Otherwise it returns the legacy plaintext
// and an empty marker.
func encodeContent(plain []byte, providerPubKey lib.HexString, encrypt bool) (string, string, error) {
	if !encrypt {
		return string(plain), "", nil
	}
	if len(providerPubKey) == 0 {
		return "", "", fmt.Errorf("provider public key required to encrypt content")
	}
	ciphertext, err := lib.EncryptString(string(plain), hex.EncodeToString(providerPubKey))
	if err != nil {
		return "", "", fmt.Errorf("encrypt content for provider: %w", err)
	}
	return ciphertext, EncECIES, nil
}

func (m *MORRPCMessage) CallAgentToolRequest(sessionID common.Hash, toolName string, input map[string]interface{}, providerPubKey lib.HexString, userPrivateKeyHex lib.HexString, requestId string, encrypt bool) (*RPCMessage, error) {
	method := "agent.call_tool"

	message, err := json.Marshal(input)
	if err != nil {
		return &RPCMessage{}, err
	}
	content, enc, err := encodeContent(message, providerPubKey, encrypt)
	if err != nil {
		return &RPCMessage{}, err
	}

	params := CallAgentToolReq{
		SessionID: sessionID,
		Message:   content,
		Enc:       enc,
		ToolName:  toolName,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

// SessionVideoCreateRequest builds session.video.create. The job JSON is
// encoded like a session.prompt body: ECIES-encrypted to providerPubKey when
// encrypt is set, then signed.
func (m *MORRPCMessage) SessionVideoCreateRequest(sessionID common.Hash, jobID string, job interface{}, providerPubKey lib.HexString, userPrivateKeyHex lib.HexString, requestId string, encrypt bool) (*RPCMessage, error) {
	message, err := json.Marshal(job)
	if err != nil {
		return &RPCMessage{}, err
	}
	content, enc, err := encodeContent(message, providerPubKey, encrypt)
	if err != nil {
		return &RPCMessage{}, err
	}

	params := SessionVideoCreateReq{
		SessionID: sessionID,
		JobID:     jobID,
		Message:   content,
		Enc:       enc,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: "session.video.create",
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) SessionVideoStatusRequest(sessionID common.Hash, jobID string, userPrivateKeyHex lib.HexString, requestId string) (*RPCMessage, error) {
	params := SessionVideoStatusReq{
		SessionID: sessionID,
		JobID:     jobID,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: "session.video.status",
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) CallGetAgentToolsRequest(sessionID common.Hash, userPrivateKeyHex lib.HexString, requestId string) (*RPCMessage, error) {
	method := "agent.get_tools"

	params := GetAgentToolsReq{
		SessionID: sessionID,
		Timestamp: m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

// InitiateSessionRequest builds session.request. encryptPrompts declares that
// this consumer will send EncECIES content for the session; only set it for a
// provider that advertised CapPromptEncryptionECIES, because the field is in
// the signed payload and a legacy provider would fail signature verification.
// relay is nearrelay.Scheme for a session served through session.relay, which
// needs no encryptPrompts, and empty otherwise.
func (m *MORRPCMessage) InitiateSessionRequest(user common.Address, provider common.Address, spend *big.Int, bidID common.Hash, userPrivateKeyHex lib.HexString, requestId string, encryptPrompts bool, relay string) (*RPCMessage, error) {
	method := "session.request"
	pbKey, err := lib.PubKeyFromPrivate(userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}

	params2 := SessionReq{
		Timestamp: uint64(time.Now().UnixMilli()),
		User:      user,
		Key:       pbKey,
		Spend:     lib.BigInt{Int: *spend},
		BidID:     bidID,
		Relay:     relay,
	}
	if encryptPrompts {
		params2.Enc = EncECIES
	}

	signature, err := m.generateSignature(params2, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params2.Signature = signature
	serializedParams, err := json.Marshal(params2)
	if err != nil {
		return &RPCMessage{}, err
	}
	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

// SessionPromptRequest builds session.prompt. With encrypt set the prompt JSON
// is ECIES-encrypted to providerPubKey before signing (encrypt-then-sign), so
// the provider verifies the consumer signature first and only then decrypts.
func (m *MORRPCMessage) SessionPromptRequest(sessionID common.Hash, prompt interface{}, providerPubKey lib.HexString, userPrivateKeyHex lib.HexString, requestId string, encrypt bool) (*RPCMessage, error) {
	method := "session.prompt"
	promptStr, err := json.Marshal(prompt)
	if err != nil {
		return &RPCMessage{}, err
	}
	content, enc, err := encodeContent(promptStr, providerPubKey, encrypt)
	if err != nil {
		return &RPCMessage{}, err
	}
	params2 := SessionPromptReq{
		Message:   content,
		Enc:       enc,
		SessionID: sessionID,
		Timestamp: uint64(time.Now().UnixMilli()),
	}
	signature, err := m.generateSignature(params2, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params2.Signature = signature

	serializedParams, err := json.Marshal(params2)
	if err != nil {
		return &RPCMessage{}, err
	}
	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) SessionReportRequest(sessionID common.Hash, userPrivateKeyHex lib.HexString, requestId string) (*RPCMessage, error) {
	method := "session.report"

	params := SessionReportReq{
		Timestamp: m.generateTimestamp(),
		Message:   sessionID.Hex(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature
	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}
	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) SessionPromptStreamStartRequest(sessionID common.Hash, streamID string, totalChunks uint32, contentType string, fileSize uint64, userPrivateKeyHex lib.HexString, requestId string) (*RPCMessage, error) {
	method := "session.prompt.stream.start"

	params := SessionPromptStreamStartReq{
		SessionID:   sessionID,
		StreamID:    streamID,
		TotalChunks: totalChunks,
		FileSize:    fileSize,
		ContentType: contentType,
		Timestamp:   m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) SessionPromptStreamChunkRequest(sessionID common.Hash, streamID string, chunkIndex uint32, data []byte, providerPubKey lib.HexString, userPrivateKeyHex lib.HexString, requestId string, encrypt bool) (*RPCMessage, error) {
	method := "session.prompt.stream.chunk"

	// Legacy: base64(raw). Encrypted: hex(ECIES(raw)) — the raw bytes go
	// straight into the cipher; no base64 layer inside.
	var chunkData, enc string
	if encrypt {
		var err error
		chunkData, enc, err = encodeContent(data, providerPubKey, true)
		if err != nil {
			return &RPCMessage{}, err
		}
	} else {
		chunkData = base64.StdEncoding.EncodeToString(data)
	}

	params := SessionPromptStreamChunkReq{
		SessionID:  sessionID,
		StreamID:   streamID,
		ChunkIndex: chunkIndex,
		ChunkData:  chunkData,
		Enc:        enc,
		Timestamp:  m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

func (m *MORRPCMessage) SessionPromptStreamEndRequest(sessionID common.Hash, streamID string, audioRequestParam string, providerPubKey lib.HexString, userPrivateKeyHex lib.HexString, requestId string, encrypt bool) (*RPCMessage, error) {
	method := "session.prompt.stream.end"

	content, enc, err := encodeContent([]byte(audioRequestParam), providerPubKey, encrypt)
	if err != nil {
		return &RPCMessage{}, err
	}

	params := SessionPromptStreamEndReq{
		SessionID:         sessionID,
		StreamID:          streamID,
		AudioRequestParam: content,
		Enc:               enc,
		Timestamp:         m.generateTimestamp(),
	}

	signature, err := m.generateSignature(params, userPrivateKeyHex)
	if err != nil {
		return &RPCMessage{}, err
	}
	params.Signature = signature

	serializedParams, err := json.Marshal(params)
	if err != nil {
		return &RPCMessage{}, err
	}

	return &RPCMessage{
		ID:     requestId,
		Method: method,
		Params: serializedParams,
	}, nil
}

// UTILS

func (m *MORRPCMessage) VerifySignature(params any, signature lib.HexString, publicKey lib.HexString, sourceLog lib.ILogger) bool {
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		sourceLog.Error("Error marshalling params", err)
		return false
	}

	return lib.VerifySignature(paramsBytes, signature, publicKey)
}

func (m *MORRPCMessage) VerifySignatureAddr(params any, signature lib.HexString, addr common.Address, sourceLog lib.ILogger) bool {
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		sourceLog.Error("Error marshalling params", err)
		return false
	}

	return lib.VerifySignatureAddr(paramsBytes, signature, addr)
}

func (m *MORRPCMessage) generateTimestamp() uint64 {
	now := time.Now()
	return uint64(now.UnixMilli())
}

// https://goethereumbook.org/signature-generate/
func (m *MORRPCMessage) generateSignature(params any, privateKeyHex lib.HexString) (lib.HexString, error) {
	result, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return m.signBytes(result, privateKeyHex)
}

func (m *MORRPCMessage) signBytes(result []byte, privateKeyHex lib.HexString) (lib.HexString, error) {
	privateKey, err := crypto.ToECDSA(privateKeyHex)
	if err != nil {
		return nil, err
	}
	hash := crypto.Keccak256Hash(result)
	signature, err := crypto.Sign(hash.Bytes(), privateKey)
	if err != nil {
		return nil, err
	}

	return signature, nil
}
