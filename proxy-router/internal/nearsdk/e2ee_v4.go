package nearai

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"math/bits"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	e2eeV4RequestDomain      = "nearai-e2ee-request-v4"
	e2eeV4ResponseKeyDomain  = "nearai-e2ee-response-key-v4"
	e2eeV4ResponseDomain     = "nearai-e2ee-response-v4"
	e2eeV4RequestMinPadBlock = 256
	e2eeV4RespMinPadBlock    = 64
	e2eeV4RequestHeaderLen   = 1 + 8 + 16 + 4
	e2eeV4ResponseHeaderLen  = 4
	e2eeV4ResponseSaltLen    = 16
	e2eeV4AuthTagLen         = 16
	e2eeV4FrameVersion       = 4

	e2eeV4FrameKindResponse    byte = 1
	e2eeV4FrameKindStreamEvent byte = 2
	e2eeV4FrameKindStreamEnd   byte = 3
	e2eeV4FrameKindStreamAbort byte = 4
)

var e2eeV4SupportedEndpoints = []string{
	"/v1/chat/completions",
	"/v1/completions",
	"/v1/embeddings",
	"/v1/rerank",
	"/v1/score",
	"/v1/images/generations",
}

var e2eeV4AllowedOuterMetadataKeys = map[string]struct{}{
	"id":           {},
	"object":       {},
	"created":      {},
	"model":        {},
	"service_tier": {},
	"usage":        {},
}

func validateV4OuterEnvelope(body map[string]any, allowedCiphertextKeys ...string) error {
	for k, v := range body {
		allowedCt := false
		for _, ck := range allowedCiphertextKeys {
			if k == ck {
				allowedCt = true
				break
			}
		}
		if allowedCt {
			continue
		}
		if _, ok := e2eeV4AllowedOuterMetadataKeys[k]; !ok {
			return failure("e2ee.decryption_failed", nil)
		}
		if v == nil {
			continue
		}
		switch k {
		case "id":
			s, ok := v.(string)
			if !ok || s == "" {
				return failure("e2ee.decryption_failed", nil)
			}
		case "object", "model", "service_tier":
			if _, ok := v.(string); !ok {
				return failure("e2ee.decryption_failed", nil)
			}
		case "created":
			if _, ok := parseExactInt64(v); !ok {
				return failure("e2ee.decryption_failed", nil)
			}
		case "usage":
			if _, ok := v.(map[string]any); !ok {
				return failure("e2ee.decryption_failed", nil)
			}
		}
	}
	return nil
}

func e2eeV4SupportsStream(endpointPath string) bool {
	return endpointPath == "/v1/chat/completions" || endpointPath == "/v1/completions"
}

func padmeLen(length int) int {
	if length <= 1 {
		return length
	}
	e := bits.Len(uint(length)) - 1
	s := bits.Len(uint(e))
	z := e - s
	if z <= 0 {
		return length
	}
	mask := (1 << z) - 1
	return (length + mask) &^ mask
}

func paddedFrameLen(unpaddedLen, minBlock int) int {
	p := padmeLen(unpaddedLen)
	if p < minBlock {
		p = minBlock
	}
	rem := p % minBlock
	if rem == 0 {
		return p
	}
	return p + (minBlock - rem)
}

func buildV4RequestAAD(algo SigningAlgo, replyPublic, endpointPath, outerModel string, outerStream bool) ([]byte, error) {
	suite, canonical, err := canonicalReplyKey(algo, replyPublic)
	if err != nil {
		return nil, err
	}
	streamByte := byte(0)
	if outerStream {
		streamByte = 1
	}
	out := make([]byte, 0, len(e2eeV4RequestDomain)+1+len(canonical)+1+len(endpointPath)+1+len(outerModel)+2)
	out = append(out, e2eeV4RequestDomain...)
	out = append(out, suite)
	out = append(out, canonical...)
	out = append(out, 0)
	out = append(out, endpointPath...)
	out = append(out, 0)
	out = append(out, outerModel...)
	out = append(out, 0, streamByte)
	return out, nil
}

func deriveV4ResponseKey(sharedSecret, responseSalt []byte, algo SigningAlgo, replyPublic string, requestNonce [16]byte) ([]byte, error) {
	if len(sharedSecret) != 32 || len(responseSalt) != e2eeV4ResponseSaltLen {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	suite, canonical, err := canonicalReplyKey(algo, replyPublic)
	if err != nil {
		return nil, err
	}
	info := make([]byte, 0, len(e2eeV4ResponseKeyDomain)+1+len(canonical)+1+16)
	info = append(info, e2eeV4ResponseKeyDomain...)
	info = append(info, suite)
	info = append(info, canonical...)
	info = append(info, 0)
	info = append(info, requestNonce[:]...)
	return deriveHKDFSHA256(sharedSecret, responseSalt, info)
}

func buildV4ResponseAAD(
	algo SigningAlgo,
	replyPublic string,
	requestNonce [16]byte,
	responseSalt []byte,
	endpointPath string,
	outerStream bool,
	frameKind byte,
	chunkSeq uint64,
	isFinal bool,
) ([]byte, error) {
	if len(responseSalt) != e2eeV4ResponseSaltLen {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	suite, canonical, err := canonicalReplyKey(algo, replyPublic)
	if err != nil {
		return nil, err
	}
	streamByte := byte(0)
	if outerStream {
		streamByte = 1
	}
	finalByte := byte(0)
	if isFinal {
		finalByte = 1
	}
	out := make([]byte, 0, len(e2eeV4ResponseDomain)+1+len(canonical)+1+16+1+16+1+len(endpointPath)+5+8+1)
	out = append(out, e2eeV4ResponseDomain...)
	out = append(out, suite)
	out = append(out, canonical...)
	out = append(out, 0)
	out = append(out, requestNonce[:]...)
	out = append(out, 0)
	out = append(out, responseSalt...)
	out = append(out, 0)
	out = append(out, endpointPath...)
	out = append(out, 0, streamByte, 0, frameKind, 0)
	out = binary.BigEndian.AppendUint64(out, chunkSeq)
	out = append(out, finalByte)
	return out, nil
}

func encodeV4RequestFrame(clientUnixSecs uint64, requestNonce [16]byte, innerJSON []byte) ([]byte, error) {
	if uint64(len(innerJSON)) > math.MaxUint32 {
		return nil, failure("api.invalid_input", nil)
	}
	unpadded := e2eeV4RequestHeaderLen + len(innerJSON)
	target := paddedFrameLen(unpadded, e2eeV4RequestMinPadBlock)
	out := make([]byte, target)
	out[0] = e2eeV4FrameVersion
	binary.BigEndian.PutUint64(out[1:9], clientUnixSecs)
	copy(out[9:25], requestNonce[:])
	binary.BigEndian.PutUint32(out[25:29], uint32(len(innerJSON)))
	copy(out[e2eeV4RequestHeaderLen:], innerJSON)
	return out, nil
}

func decodeV4RequestFrame(frame []byte) (uint64, [16]byte, []byte, error) {
	var nonce [16]byte
	if len(frame) < e2eeV4RequestHeaderLen || frame[0] != e2eeV4FrameVersion {
		return 0, nonce, nil, failure("e2ee.decryption_failed", nil)
	}
	unixSecs := binary.BigEndian.Uint64(frame[1:9])
	copy(nonce[:], frame[9:25])
	innerLenU32 := binary.BigEndian.Uint32(frame[25:29])
	if innerLenU32 == 0 || uint64(e2eeV4RequestHeaderLen)+uint64(innerLenU32) > uint64(len(frame)) {
		return 0, nonce, nil, failure("e2ee.decryption_failed", nil)
	}
	payloadEnd := e2eeV4RequestHeaderLen + int(innerLenU32)
	if len(frame) != paddedFrameLen(payloadEnd, e2eeV4RequestMinPadBlock) {
		return 0, nonce, nil, failure("e2ee.decryption_failed", nil)
	}
	var padNonZero byte
	for _, b := range frame[payloadEnd:] {
		padNonZero |= b
	}
	if padNonZero != 0 {
		return 0, nonce, nil, failure("e2ee.decryption_failed", nil)
	}
	return unixSecs, nonce, frame[e2eeV4RequestHeaderLen:payloadEnd], nil
}

func encodeV4ResponseFrame(innerJSON []byte) ([]byte, error) {
	if uint64(len(innerJSON)) > math.MaxUint32 {
		return nil, failure("api.invalid_input", nil)
	}
	unpadded := e2eeV4ResponseHeaderLen + len(innerJSON)
	target := paddedFrameLen(unpadded, e2eeV4RespMinPadBlock)
	out := make([]byte, target)
	binary.BigEndian.PutUint32(out[0:4], uint32(len(innerJSON)))
	copy(out[e2eeV4ResponseHeaderLen:], innerJSON)
	return out, nil
}

func decodeV4ResponseFrame(frame []byte) ([]byte, error) {
	if len(frame) < e2eeV4ResponseHeaderLen {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	innerLenU32 := binary.BigEndian.Uint32(frame[0:4])
	if innerLenU32 == 0 || uint64(e2eeV4ResponseHeaderLen)+uint64(innerLenU32) > uint64(len(frame)) {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	payloadEnd := e2eeV4ResponseHeaderLen + int(innerLenU32)
	if len(frame) != paddedFrameLen(payloadEnd, e2eeV4RespMinPadBlock) {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	var padNonZero byte
	for _, b := range frame[payloadEnd:] {
		padNonZero |= b
	}
	if padNonZero != 0 {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	return frame[e2eeV4ResponseHeaderLen:payloadEnd], nil
}

func resolveV4EndpointPath(path string) (string, error) {
	for _, supported := range e2eeV4SupportedEndpoints {
		if path == supported || strings.HasSuffix(path, supported) {
			return supported, nil
		}
	}
	return "", failure("api.invalid_input", nil)
}

// PrepareE2EEChatRequestWithVersion prepares a Chat Completions request using
// the selected E2EE protocol version (E2EEVersion3 or E2EEVersion4).
func PrepareE2EEChatRequestWithVersion(req *http.Request, key E2EEModelKey, version E2EEVersion) (*PreparedE2EEChatRequest, error) {
	if version == E2EEVersion3 {
		return prepareE2EEV3ChatRequest(req, key)
	}
	if version == 0 || version == E2EEVersion4 {
		return PrepareE2EEV4Request(req, key, "/v1/chat/completions")
	}
	return nil, failure("api.invalid_input", nil)
}

// PrepareE2EEV4Request wraps and encrypts any supported E2EE v4 JSON request.
// When endpointPath is empty, it is inferred from req.URL.Path.
func PrepareE2EEV4Request(req *http.Request, key E2EEModelKey, endpointPath string) (*PreparedE2EEChatRequest, error) {
	if req.Method != "POST" || req.Body == nil {
		return nil, failure("api.invalid_input", nil)
	}
	var err error
	if endpointPath == "" {
		endpointPath, err = resolveV4EndpointPath(req.URL.Path)
	} else {
		endpointPath, err = resolveV4EndpointPath(endpointPath)
	}
	if err != nil {
		return nil, err
	}
	b, e := io.ReadAll(req.Body)
	if e != nil {
		return nil, e
	}
	body, e := decodeObject(b)
	if e != nil {
		return nil, e
	}
	outerModel, ok := body["model"].(string)
	if !ok || strings.TrimSpace(outerModel) == "" {
		return nil, failure("api.invalid_input", nil)
	}
	supportsStream := e2eeV4SupportsStream(endpointPath)
	outerStream := false
	if supportsStream {
		if rawStream, exists := body["stream"]; exists && rawStream != nil {
			sb, ok := rawStream.(bool)
			if !ok {
				return nil, failure("api.invalid_input", nil)
			}
			outerStream = sb
		}
	}
	clientKey, e := newE2EEKey(key.SigningAlgo)
	if e != nil {
		return nil, e
	}
	var nonce [16]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return nil, e
	}
	aad, e := buildV4RequestAAD(key.SigningAlgo, clientKey.public, endpointPath, outerModel, outerStream)
	if e != nil {
		return nil, e
	}
	frame, e := encodeV4RequestFrame(uint64(time.Now().Unix()), nonce, b)
	if e != nil {
		return nil, e
	}
	ct, sharedSecret, e := encryptBytesWithAADAndSharedSecret(frame, key, aad)
	if e != nil {
		return nil, e
	}
	outer := map[string]any{
		"model":             outerModel,
		"encrypted_request": ct,
	}
	if supportsStream {
		outer["stream"] = outerStream
	}
	encoded, e := json.Marshal(outer)
	if e != nil {
		return nil, e
	}
	r := req.Clone(req.Context())
	r.Header = make(http.Header)
	for k, v := range req.Header {
		r.Header[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	r.Body = io.NopCloser(bytes.NewReader(encoded))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
	r.ContentLength = int64(len(encoded))
	r.TransferEncoding = nil
	r.Trailer = nil
	removeBodyHeaders(r.Header)
	removeE2EEHeaders(r.Header)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Signing-Algo", string(key.SigningAlgo))
	r.Header.Set("X-Client-Pub-Key", clientKey.public)
	r.Header.Set("X-Model-Pub-Key", key.PublicKey)
	r.Header.Set(NoAliasingHeader, "true")
	r.Header.Set("X-Encryption-Version", "4")
	return &PreparedE2EEChatRequest{
		Request:       r,
		key:           clientKey,
		version:       E2EEVersion4,
		v4Nonce:       nonce,
		v4Shared:      sharedSecret,
		v4Endpoint:    endpointPath,
		v4OuterStream: outerStream,
	}, nil
}

func encryptV4Blob(
	payload map[string]any,
	algo SigningAlgo,
	replyPublic string,
	sharedSecret []byte,
	requestNonce [16]byte,
	responseSalt [16]byte,
	endpointPath string,
	outerStream bool,
	frameKind byte,
	chunkSeq uint64,
	isFinal bool,
) (string, error) {
	respKey, err := deriveV4ResponseKey(sharedSecret, responseSalt[:], algo, replyPublic, requestNonce)
	if err != nil {
		return "", err
	}
	aad, err := buildV4ResponseAAD(algo, replyPublic, requestNonce, responseSalt[:], endpointPath, outerStream, frameKind, chunkSeq, isFinal)
	if err != nil {
		return "", err
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	frame, err := encodeV4ResponseFrame(rawJSON)
	if err != nil {
		return "", err
	}
	aead, err := symmetricAEAD(algo, respKey)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := make([]byte, 0, e2eeV4ResponseSaltLen+len(nonce)+len(frame)+e2eeV4AuthTagLen)
	out = append(out, responseSalt[:]...)
	out = append(out, nonce...)
	out = aead.Seal(out, nonce, frame, aad)
	return hex.EncodeToString(out), nil
}

func decryptV4Payload(
	ciphertext string,
	algo SigningAlgo,
	replyPublic string,
	sharedSecret []byte,
	requestNonce [16]byte,
	endpointPath string,
	outerStream bool,
	frameKind byte,
	chunkSeq uint64,
	isFinal bool,
	expectedSalt *[16]byte,
) (map[string]any, [16]byte, error) {
	var salt [16]byte
	if ciphertext == "" {
		return nil, salt, failure("e2ee.decryption_failed", nil)
	}
	blob, err := unhex(ciphertext)
	if err != nil {
		return nil, salt, failure("e2ee.decryption_failed", err)
	}
	nonceLen := 24
	if algo == ECDSA {
		nonceLen = 12
	}
	headerLen := e2eeV4ResponseSaltLen + nonceLen
	if len(blob) < headerLen+e2eeV4AuthTagLen {
		return nil, salt, failure("e2ee.decryption_failed", nil)
	}
	copy(salt[:], blob[:e2eeV4ResponseSaltLen])
	if expectedSalt != nil && subtle.ConstantTimeCompare(salt[:], expectedSalt[:]) != 1 {
		return nil, salt, failure("e2ee.decryption_failed", nil)
	}
	respKey, err := deriveV4ResponseKey(sharedSecret, salt[:], algo, replyPublic, requestNonce)
	if err != nil {
		return nil, salt, failure("e2ee.decryption_failed", err)
	}
	aad, err := buildV4ResponseAAD(algo, replyPublic, requestNonce, salt[:], endpointPath, outerStream, frameKind, chunkSeq, isFinal)
	if err != nil {
		return nil, salt, failure("e2ee.decryption_failed", err)
	}
	aead, err := symmetricAEAD(algo, respKey)
	if err != nil {
		return nil, salt, failure("e2ee.decryption_failed", err)
	}
	frame, err := aead.Open(nil, blob[e2eeV4ResponseSaltLen:headerLen], blob[headerLen:], aad)
	if err != nil {
		return nil, salt, failure("e2ee.decryption_failed", err)
	}
	innerBytes, err := decodeV4ResponseFrame(frame)
	if err != nil {
		return nil, salt, err
	}
	if !utf8.Valid(innerBytes) {
		return nil, salt, failure("e2ee.decryption_failed", nil)
	}
	obj, err := decodeObject(innerBytes)
	if err != nil {
		return nil, salt, failure("e2ee.decryption_failed", err)
	}
	return obj, salt, nil
}

func decryptV4Response(
	body map[string]any,
	algo SigningAlgo,
	replyPublic string,
	sharedSecret []byte,
	requestNonce [16]byte,
	endpointPath string,
) (map[string]any, error) {
	if err := validateV4OuterEnvelope(body, "encrypted_response"); err != nil {
		return nil, err
	}
	encResp, ok := body["encrypted_response"].(string)
	if !ok || encResp == "" {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	payload, _, err := decryptV4Payload(
		encResp,
		algo,
		replyPublic,
		sharedSecret,
		requestNonce,
		endpointPath,
		false,
		e2eeV4FrameKindResponse,
		0,
		true,
		nil,
	)
	if err != nil {
		return nil, err
	}
	if outerID, hasOuter := body["id"]; hasOuter && outerID != nil {
		outerStr, ok := outerID.(string)
		innerStr, innerOk := payload["id"].(string)
		if !ok || !innerOk || innerStr != outerStr {
			return nil, failure("e2ee.decryption_failed", nil)
		}
	}
	return payload, nil
}

func parseExactInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		s := n.String()
		if s == "" || strings.ContainsAny(s, ".eE+") {
			return 0, false
		}
		i, err := strconv.ParseInt(s, 10, 64)
		return i, err == nil
	case int:
		return int64(n), true
	case int64:
		return n, true
	case uint64:
		if n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

func parseExactUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case json.Number:
		s := n.String()
		if s == "" || strings.ContainsAny(s, ".eE+-") {
			return 0, false
		}
		u, err := strconv.ParseUint(s, 10, 64)
		return u, err == nil
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		return n, true
	default:
		return 0, false
	}
}

func (p *PreparedE2EEChatRequest) newSSEDecryptor() (func([]byte) ([]byte, error), func() error) {
	if p.version != E2EEVersion4 {
		return p.transformSSE, nil
	}
	dec, fin, _ := p.newV4SSEDecryptor()
	return dec, fin
}

func (p *PreparedE2EEChatRequest) newV4SSEDecryptor() (func([]byte) ([]byte, error), func() error, func() string) {
	var chunkSeq uint64
	var pinnedSalt *[16]byte
	streamID := ""
	endSeen := false
	doneSeen := false

	decrypt := func(record []byte) ([]byte, error) {
		if !p.v4OuterStream {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		if doneSeen {
			if len(bytes.TrimSpace(record)) == 0 {
				return nil, nil
			}
			return nil, failure("e2ee.decryption_failed", nil)
		}
		data, event := sseData(record)
		if event == "error" {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		if !sseHasDataLine(record) {
			// Drop unauthenticated keep-alive comments without forwarding them.
			return nil, nil
		}
		if data == "" {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		if data == "[DONE]" {
			if !endSeen {
				return nil, failure("e2ee.decryption_failed", nil)
			}
			doneSeen = true
			return []byte("data: [DONE]\n\n"), nil
		}
		body, err := decodeObject([]byte(data))
		if err != nil {
			return nil, failure("e2ee.decryption_failed", err)
		}
		if err := validateV4OuterEnvelope(body, "encrypted_event", "encrypted_end", "encrypted_abort"); err != nil {
			return nil, err
		}
		_, hasEvent := body["encrypted_event"]
		_, hasEnd := body["encrypted_end"]
		_, hasAbort := body["encrypted_abort"]
		count := 0
		if hasEvent {
			count++
		}
		if hasEnd {
			count++
		}
		if hasAbort {
			count++
		}
		if count != 1 || endSeen {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		outerID, _ := body["id"].(string)

		if hasEvent {
			ct, ok := body["encrypted_event"].(string)
			if !ok || ct == "" {
				return nil, failure("e2ee.decryption_failed", nil)
			}
			payload, salt, err := decryptV4Payload(
				ct,
				p.key.algo,
				p.key.public,
				p.v4Shared,
				p.v4Nonce,
				p.v4Endpoint,
				true,
				e2eeV4FrameKindStreamEvent,
				chunkSeq,
				false,
				pinnedSalt,
			)
			if err != nil {
				return nil, err
			}
			if pinnedSalt == nil {
				s := salt
				pinnedSalt = &s
			}
			innerID := ""
			if rawID, hasID := payload["id"]; hasID && rawID != nil {
				idStr, ok := rawID.(string)
				if !ok || idStr == "" {
					return nil, failure("e2ee.decryption_failed", nil)
				}
				if streamID != "" && streamID != idStr {
					return nil, failure("e2ee.decryption_failed", nil)
				}
				streamID = idStr
				innerID = idStr
			}
			if outerID != "" && innerID != outerID {
				return nil, failure("e2ee.decryption_failed", nil)
			}
			chunkSeq++
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			out := make([]byte, 0, 6+len(encoded)+2)
			out = append(out, "data: "...)
			out = append(out, encoded...)
			out = append(out, "\n\n"...)
			return out, nil
		}

		if hasEnd {
			ct, ok := body["encrypted_end"].(string)
			if !ok || ct == "" {
				return nil, failure("e2ee.decryption_failed", nil)
			}
			payload, salt, err := decryptV4Payload(
				ct,
				p.key.algo,
				p.key.public,
				p.v4Shared,
				p.v4Nonce,
				p.v4Endpoint,
				true,
				e2eeV4FrameKindStreamEnd,
				chunkSeq,
				true,
				pinnedSalt,
			)
			if err != nil {
				return nil, err
			}
			if pinnedSalt == nil {
				s := salt
				pinnedSalt = &s
			}
			gotCount, ok := parseExactUint64(payload["chunk_count"])
			if len(payload) != 1 || !ok || gotCount != chunkSeq {
				return nil, failure("e2ee.decryption_failed", nil)
			}
			if outerID != "" && streamID != "" && outerID != streamID {
				return nil, failure("e2ee.decryption_failed", nil)
			}
			endSeen = true
			return nil, nil
		}

		ct, ok := body["encrypted_abort"].(string)
		if !ok || ct == "" {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		payload, salt, err := decryptV4Payload(
			ct,
			p.key.algo,
			p.key.public,
			p.v4Shared,
			p.v4Nonce,
			p.v4Endpoint,
			true,
			e2eeV4FrameKindStreamAbort,
			chunkSeq,
			true,
			pinnedSalt,
		)
		if err != nil {
			return nil, err
		}
		if pinnedSalt == nil {
			s := salt
			pinnedSalt = &s
		}
		gotCount, ok := parseExactUint64(payload["chunk_count"])
		errObj, errOk := payload["error"].(map[string]any)
		if len(payload) != 2 || !ok || gotCount != chunkSeq || !errOk {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		if outerID != "" && streamID != "" && outerID != streamID {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		providerMsg, msgOk := errObj["message"].(string)
		providerType, typeOk := errObj["type"].(string)
		codeVal, hasCode := errObj["code"]
		if !msgOk || providerMsg == "" || !typeOk || providerType == "" || !hasCode {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		providerCode := ""
		if codeVal != nil {
			switch c := codeVal.(type) {
			case string:
				providerCode = c
			default:
				i, intOk := parseExactInt64(c)
				if !intOk {
					return nil, failure("e2ee.decryption_failed", nil)
				}
				providerCode = strconv.FormatInt(i, 10)
			}
		}
		return nil, &Error{
			Code: "api.stream_aborted",
			Details: map[string]any{
				"providerErrorType": providerType,
				"providerErrorCode": providerCode,
				"providerMessage":   providerMsg,
			},
		}
	}

	finish := func() error {
		if !p.v4OuterStream || !endSeen || !doneSeen {
			return failure("e2ee.decryption_failed", nil)
		}
		return nil
	}
	getStreamID := func() string { return streamID }
	return decrypt, finish, getStreamID
}
