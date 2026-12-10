package nearai

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"

	"filippo.io/edwards25519"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

type E2EEModelKey struct {
	SigningAlgo SigningAlgo
	PublicKey   string
}
type e2eeKey struct {
	algo   SigningAlgo
	public string
	secret []byte
}

// PreparedE2EEChatRequest encrypts for a caller-authenticated key. This helper
// does not verify that key or completion signatures. Retain original wire bytes.
type PreparedE2EEChatRequest struct {
	Request       *http.Request
	key           e2eeKey
	version       E2EEVersion
	v4Nonce       [16]byte
	v4Shared      []byte
	v4Endpoint    string
	v4OuterStream bool
}

func newE2EEKey(algo SigningAlgo) (e2eeKey, error) {
	if algo == ECDSA {
		key, e := secp.GeneratePrivateKey()
		if e != nil {
			return e2eeKey{}, e
		}
		return e2eeKey{algo, hex.EncodeToString(key.PubKey().SerializeUncompressed()[1:]), key.Serialize()}, nil
	}
	if algo != Ed25519 {
		return e2eeKey{}, failure("input.invalid", nil)
	}
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		return e2eeKey{}, e
	}
	h := sha512.Sum512(priv.Seed())
	secret := append([]byte(nil), h[:32]...)
	secret[0] &= 248
	secret[31] &= 127
	secret[31] |= 64
	return e2eeKey{algo, hex.EncodeToString(pub), secret}, nil
}

func deriveKey(shared []byte, algo SigningAlgo) ([]byte, error) {
	return deriveHKDFSHA256(shared, nil, []byte(string(algo)+"_encryption"))
}

func deriveHKDFSHA256(ikm, salt, info []byte) ([]byte, error) {
	key := make([]byte, 32)
	_, e := io.ReadFull(hkdf.New(sha256.New, ikm, salt, info), key)
	return key, e
}

func isAllZero32(b []byte) bool {
	var zero [32]byte
	return len(b) == 32 && subtle.ConstantTimeCompare(b, zero[:]) == 1
}

func symmetricAEAD(algo SigningAlgo, key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	switch algo {
	case Ed25519:
		return chacha20poly1305.NewX(key)
	case ECDSA:
		block, e := aes.NewCipher(key)
		if e != nil {
			return nil, e
		}
		return cipher.NewGCM(block)
	default:
		return nil, failure("e2ee.decryption_failed", nil)
	}
}

func canonicalReplyKey(algo SigningAlgo, replyPublic string) (byte, []byte, error) {
	public, err := unhex(replyPublic)
	if err != nil {
		return 0, nil, err
	}
	switch algo {
	case ECDSA:
		if len(public) == 64 {
			public = append([]byte{4}, public...)
		}
		if len(public) != 65 || public[0] != 4 {
			return 0, nil, failure("e2ee.model_public_key_invalid", nil)
		}
		if _, err = secp.ParsePubKey(public); err != nil {
			return 0, nil, err
		}
		return 1, public, nil
	case Ed25519:
		if _, err = new(edwards25519.Point).SetBytes(public); err != nil {
			return 0, nil, err
		}
		return 2, public, nil
	default:
		return 0, nil, failure("e2ee.model_public_key_invalid", nil)
	}
}

func requestAAD(algo SigningAlgo, replyPublic string) ([]byte, error) {
	suite, public, err := canonicalReplyKey(algo, replyPublic)
	if err != nil {
		return nil, err
	}
	aad := append([]byte("nearai-e2ee-request-v3"), suite)
	return append(aad, public...), nil
}

func encryptText(text string, key E2EEModelKey) (string, error) {
	return encryptTextWithAAD(text, key, nil)
}

func fieldAAD(aad []byte, field string) []byte {
	if len(aad) == 0 {
		return nil
	}
	result := make([]byte, 0, len(aad)+1+len(field))
	result = append(result, aad...)
	result = append(result, 0)
	return append(result, field...)
}

func encryptTextWithAAD(text string, key E2EEModelKey, aad []byte) (string, error) {
	return encryptBytesWithAAD([]byte(text), key, aad)
}

func encryptBytesWithAAD(plaintext []byte, key E2EEModelKey, aad []byte) (string, error) {
	ct, _, err := encryptBytesWithAADAndSharedSecret(plaintext, key, aad)
	return ct, err
}

func encryptBytesWithAADAndSharedSecret(plaintext []byte, key E2EEModelKey, aad []byte) (string, []byte, error) {
	pub, e := unhex(key.PublicKey)
	if e != nil {
		return "", nil, failure("e2ee.model_public_key_invalid", e)
	}
	var prefix, shared []byte
	var aead cipher.AEAD
	switch key.SigningAlgo {
	case Ed25519:
		point, e := new(edwards25519.Point).SetBytes(pub)
		if e != nil {
			return "", nil, failure("e2ee.model_public_key_invalid", e)
		}
		target, e := ecdh.X25519().NewPublicKey(point.BytesMontgomery())
		if e != nil {
			return "", nil, e
		}
		ephemeral, e := ecdh.X25519().GenerateKey(rand.Reader)
		if e != nil {
			return "", nil, e
		}
		shared, e = ephemeral.ECDH(target)
		if e != nil || isAllZero32(shared) {
			return "", nil, failure("e2ee.model_public_key_invalid", e)
		}
		prefix = ephemeral.PublicKey().Bytes()
		derived, e := deriveKey(shared, Ed25519)
		if e != nil {
			return "", nil, e
		}
		aead, e = chacha20poly1305.NewX(derived)
		if e != nil {
			return "", nil, e
		}
	case ECDSA:
		if len(pub) == 64 {
			pub = append([]byte{4}, pub...)
		}
		target, e := secp.ParsePubKey(pub)
		if e != nil || len(pub) != 65 {
			return "", nil, failure("e2ee.model_public_key_invalid", e)
		}
		ephemeral, e := secp.GeneratePrivateKey()
		if e != nil {
			return "", nil, e
		}
		shared = secp.GenerateSharedSecret(ephemeral, target)
		prefix = ephemeral.PubKey().SerializeUncompressed()
		derived, e := deriveKey(shared, ECDSA)
		if e != nil {
			return "", nil, e
		}
		block, e := aes.NewCipher(derived)
		if e != nil {
			return "", nil, e
		}
		aead, e = cipher.NewGCM(block)
		if e != nil {
			return "", nil, e
		}
	default:
		return "", nil, failure("e2ee.model_public_key_invalid", nil)
	}
	n := make([]byte, aead.NonceSize())
	if _, e = rand.Read(n); e != nil {
		return "", nil, e
	}
	out := append(prefix, n...)
	out = aead.Seal(out, n, plaintext, aad)
	return hex.EncodeToString(out), shared, nil
}

func decryptText(text string, key e2eeKey) (string, error) {
	return decryptTextWithAAD(text, key, nil)
}

func decryptTextWithAAD(text string, key e2eeKey, aad []byte) (string, error) {
	if text == "" {
		return "", nil
	}
	plaintext, err := decryptBytesWithAAD(text, key, aad)
	if err != nil || !utf8.Valid(plaintext) {
		return "", failure("e2ee.decryption_failed", err)
	}
	return string(plaintext), nil
}

func decryptBytesWithAAD(text string, key e2eeKey, aad []byte) ([]byte, error) {
	pt, _, err := decryptBytesWithAADAndSharedSecret(text, key, aad)
	return pt, err
}

func decryptBytesWithAADAndSharedSecret(text string, key e2eeKey, aad []byte) ([]byte, []byte, error) {
	if text == "" {
		return nil, nil, failure("e2ee.decryption_failed", nil)
	}
	raw, e := unhex(text)
	if e != nil {
		return nil, nil, failure("e2ee.decryption_failed", e)
	}
	prefix, nonceSize := 32, 24
	if key.algo == ECDSA {
		prefix, nonceSize = 65, 12
	}
	if len(raw) < prefix+nonceSize+16 {
		return nil, nil, failure("e2ee.decryption_failed", nil)
	}
	var shared []byte
	var aead cipher.AEAD
	if key.algo == Ed25519 {
		pub, e := ecdh.X25519().NewPublicKey(raw[:prefix])
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		priv, e := ecdh.X25519().NewPrivateKey(key.secret)
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		shared, e = priv.ECDH(pub)
		if e != nil || isAllZero32(shared) {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		derived, e := deriveKey(shared, Ed25519)
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		aead, e = chacha20poly1305.NewX(derived)
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
	} else {
		if raw[0] != 4 {
			return nil, nil, failure("e2ee.decryption_failed", nil)
		}
		pub, e := secp.ParsePubKey(raw[:prefix])
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		shared = secp.GenerateSharedSecret(secp.PrivKeyFromBytes(key.secret), pub)
		derived, e := deriveKey(shared, ECDSA)
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		block, e := aes.NewCipher(derived)
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
		aead, e = cipher.NewGCM(block)
		if e != nil {
			return nil, nil, failure("e2ee.decryption_failed", e)
		}
	}
	plaintext, e := aead.Open(nil, raw[prefix:prefix+nonceSize], raw[prefix+nonceSize:], aad)
	if e != nil {
		return nil, nil, failure("e2ee.decryption_failed", e)
	}
	return plaintext, shared, nil
}

func objects(v any) []map[string]any {
	var out []map[string]any
	if list, ok := v.([]any); ok {
		for _, item := range list {
			if obj, ok := item.(map[string]any); ok {
				out = append(out, obj)
			}
		}
	}
	return out
}

func object(v any) map[string]any { o, _ := v.(map[string]any); return o }

func transformFields(target map[string]any, transform func(string) (string, error), fields ...string) error {
	for _, field := range fields {
		if text, ok := target[field].(string); ok {
			v, e := transform(text)
			if e != nil {
				return e
			}
			target[field] = v
		} else if target[field] != nil {
			return failure("e2ee.decryption_failed", nil)
		}
	}
	return nil
}

func encryptFields(target map[string]any, key E2EEModelKey, aad []byte, path string, fields ...string) error {
	for _, field := range fields {
		transform := func(s string) (string, error) { return encryptTextWithAAD(s, key, fieldAAD(aad, path+"."+field)) }
		if err := transformFields(target, transform, field); err != nil {
			return err
		}
	}
	return nil
}

func encryptChat(body map[string]any, key E2EEModelKey, aad []byte) error {
	for _, m := range objects(body["messages"]) {
		if list, ok := m["content"].([]any); ok {
			encoded, e := json.Marshal(list)
			if e != nil {
				return e
			}
			m["content"] = string(encoded)
		}
		if e := encryptFields(m, key, aad, "messages[]", "content", "reasoning_content", "reasoning", "name", "refusal"); e != nil {
			return e
		}
		if e := encryptFields(object(m["audio"]), key, aad, "messages[].audio", "data"); e != nil {
			return e
		}
		for _, call := range objects(m["tool_calls"]) {
			if e := encryptFields(object(call["function"]), key, aad, "messages[].tool_calls[].function", "name", "arguments"); e != nil {
				return e
			}
		}
		if e := encryptFields(object(m["function_call"]), key, aad, "messages[].function_call", "name", "arguments"); e != nil {
			return e
		}
	}
	for _, tool := range objects(body["tools"]) {
		fn := object(tool["function"])
		if e := encryptFields(fn, key, aad, "tools[].function", "name", "description"); e != nil {
			return e
		}
		if p, ok := fn["parameters"]; ok {
			b, e := json.Marshal(p)
			if e != nil {
				return e
			}
			fn["parameters"], e = encryptTextWithAAD(string(b), key, fieldAAD(aad, "tools[].function.parameters"))
			if e != nil {
				return e
			}
		}
	}
	if e := encryptFields(object(object(body["tool_choice"])["function"]), key, aad, "tool_choice.function", "name"); e != nil {
		return e
	}
	return encryptFields(object(body["function_call"]), key, aad, "function_call", "name")
}

func responseObject(value any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	return obj, nil
}

func responseObjects(value any) ([]map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, failure("e2ee.decryption_failed", nil)
	}
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		obj, err := responseObject(item)
		if err != nil || obj == nil {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		result = append(result, obj)
	}
	return result, nil
}

func decryptChat(body map[string]any, key e2eeKey, stream bool) error {
	f := func(s string) (string, error) { return decryptText(s, key) }
	decryptObject := func(value any, fields ...string) error {
		obj, err := responseObject(value)
		if err != nil {
			return err
		}
		return transformFields(obj, f, fields...)
	}
	field := "message"
	if stream {
		field = "delta"
	}
	choices, err := responseObjects(body["choices"])
	if err != nil {
		return err
	}
	for _, choice := range choices {
		m, err := responseObject(choice[field])
		if err != nil {
			return err
		}
		if e := transformFields(m, f, "reasoning_content", "reasoning", "refusal"); e != nil {
			return e
		}
		if parts, ok := m["content"].([]any); ok {
			for _, part := range parts {
				obj, ok := part.(map[string]any)
				if !ok {
					return failure("e2ee.decryption_failed", nil)
				}
				if e := transformFields(obj, f, "text"); e != nil {
					return e
				}
			}
		} else {
			if e := transformFields(m, f, "content"); e != nil {
				return e
			}
		}
		if e := decryptObject(m["audio"], "data"); e != nil {
			return e
		}
		calls, err := responseObjects(m["tool_calls"])
		if err != nil {
			return err
		}
		for _, call := range calls {
			if e := decryptObject(call["function"], "name", "arguments"); e != nil {
				return e
			}
		}
		if e := decryptObject(m["function_call"], "name", "arguments"); e != nil {
			return e
		}
		if stream {
			if e := decryptObject(m["nearai_tool_result"], "output"); e != nil {
				return e
			}
		}
		logprobs, err := responseObject(choice["logprobs"])
		if err != nil {
			return err
		}
		for _, field := range []string{"content", "refusal"} {
			if e := decryptLogprobs(logprobs[field], f); e != nil {
				return e
			}
		}
	}
	return nil
}

func decryptLogprobs(value any, f func(string) (string, error)) error {
	entries, err := responseObjects(value)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if e := transformFields(entry, f, "token"); e != nil {
			return e
		}
		if text, ok := entry["bytes"].(string); ok {
			s, e := f(text)
			if e != nil {
				return e
			}
			var v any
			if e = json.Unmarshal([]byte(s), &v); e != nil {
				return failure("e2ee.decryption_failed", e)
			}
			entry["bytes"] = v
		} else if entry["bytes"] != nil {
			return failure("e2ee.decryption_failed", nil)
		}
		if e := decryptLogprobs(entry["top_logprobs"], f); e != nil {
			return e
		}
	}
	return nil
}

func removeE2EEHeaders(h http.Header) {
	for _, name := range []string{"X-Signing-Algo", "X-Client-Pub-Key", "X-Model-Pub-Key", "X-Encryption-Version", "X-Encrypt-All-Fields"} {
		h.Del(name)
	}
}

func removeBodyHeaders(h http.Header) {
	for _, name := range []string{
		"Content-Length",
		"Transfer-Encoding",
		"Trailer",
		"Content-MD5",
		"Digest",
		"Content-Digest",
		"Repr-Digest",
		"Content-Encoding",
		"ETag",
		"Last-Modified",
	} {
		h.Del(name)
	}
}

func decodeObject(b []byte) (map[string]any, error) {
	var v map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if e := d.Decode(&v); e != nil || v == nil || !json.Valid(b) || !utf8.Valid(b) {
		return nil, failure("api.invalid_response", e)
	}
	return v, nil
}

// PrepareE2EEChatRequest encrypts a Chat request using the default E2EE version.
func PrepareE2EEChatRequest(req *http.Request, key E2EEModelKey) (*PreparedE2EEChatRequest, error) {
	return PrepareE2EEChatRequestWithVersion(req, key, 0)
}

func prepareE2EEV3ChatRequest(req *http.Request, key E2EEModelKey) (*PreparedE2EEChatRequest, error) {
	if req.Method != "POST" || req.Body == nil {
		return nil, failure("api.invalid_input", nil)
	}
	b, e := io.ReadAll(req.Body)
	if e != nil {
		return nil, e
	}
	body, e := decodeObject(b)
	if e != nil {
		return nil, e
	}
	if model, ok := body["model"].(string); !ok || model == "" {
		return nil, failure("api.invalid_input", nil)
	}
	clientKey, e := newE2EEKey(key.SigningAlgo)
	if e != nil {
		return nil, e
	}
	aad, e := requestAAD(key.SigningAlgo, clientKey.public)
	if e != nil {
		return nil, e
	}
	if e = encryptChat(body, key, aad); e != nil {
		return nil, e
	}
	encoded, e := json.Marshal(body)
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
	r.Header.Set("X-Encrypt-All-Fields", "true")
	r.Header.Set(NoAliasingHeader, "true")
	r.Header.Set("X-Encryption-Version", "3")
	return &PreparedE2EEChatRequest{Request: r, key: clientKey, version: E2EEVersion3}, nil
}

func (p *PreparedE2EEChatRequest) DecryptJSON(wire []byte) ([]byte, error) {
	if p.version == E2EEVersion4 {
		if p.v4OuterStream {
			return nil, failure("e2ee.decryption_failed", nil)
		}
		body, e := decodeObject(wire)
		if e != nil {
			return nil, e
		}
		inner, e := decryptV4Response(body, p.key.algo, p.key.public, p.v4Shared, p.v4Nonce, p.v4Endpoint)
		if e != nil {
			return nil, e
		}
		return json.Marshal(inner)
	}
	body, e := decodeObject(wire)
	if e != nil {
		return nil, e
	}
	if e = decryptChat(body, p.key, false); e != nil {
		return nil, e
	}
	return json.Marshal(body)
}
