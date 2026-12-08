package nearai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	sdk "github.com/nearai/inference-sdk/go"
)

const (
	contentTypeEventStream = "text/event-stream"

	// pinMismatch is the SDK's code for a Gateway that presented another TLS
	// key than the one its report bound. The handshake fails on it, so not a
	// byte of the request has been written.
	pinMismatch = "binding.spki_fingerprint_mismatch"
)

// roundTripper is the transport of the client a NEAR model's adapter is given.
// The adapter builds a plain OpenAI request; whatever the adapter was asked to
// do, the only thing that leaves here is a chat completion encrypted to a
// model key of a passed session, on the connection pinned for that session.
// There is no path from here to an unencrypted request or an unpinned client.
//
// The SDK encrypts message content, tool definitions and the names in a tool
// or function choice, and sends every other field as it is. So a body is sent
// only when each of its top-level keys is one of requestFields, and the Gateway
// can still read: the model, the roles and order of the messages, tool-call
// ids, the sampling and control fields of requestFields, stop, user and, in
// the answer, usage.
type roundTripper struct {
	v       *Verifier
	modelID string
}

// chatCall is an admitted chat completion, still in the clear.
type chatCall struct {
	model  string
	body   []byte
	apiKey string
	accept string
}

// exchange is one encrypted request and the Gateway's answer to it.
type exchange struct {
	prepared *sdk.PreparedE2EEChatRequest
	wire     []byte // the exact bytes sent; the receipt is signed over them
	response *http.Response
}

func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		// A RoundTripper owns the request body and closes it on every path.
		defer req.Body.Close()
	}

	call, err := rt.admit(req)
	var refusal *bodyRefused
	if errors.As(err, &refusal) {
		return refusal.response(req), nil
	}
	if err != nil {
		return nil, err
	}

	ctx := req.Context()
	s, err := rt.v.ensure(ctx, rt.modelID, false)
	if err != nil {
		return nil, err
	}

	ex, err := call.send(ctx, s)
	if stale := staleSession(ex, err); stale != "" {
		// The Gateway no longer serves the key this session encrypts to, or no
		// longer presents the TLS key it is pinned to, so the session is stale.
		// Neither answer means the request was processed, so it is verified
		// again and sent once more, encrypted from the plaintext to the newly
		// attested key.
		if s, err = rt.v.renew(ctx, rt.modelID, s); err != nil {
			return nil, err
		}
		ex, err = call.send(ctx, s)
		if stale := staleSession(ex, err); stale != "" {
			err = fmt.Errorf("nearai: %s right after a new attestation", stale)
		}
	}
	if err != nil {
		return nil, err
	}

	return rt.deliver(s, call, ex)
}

// staleSession names how the Gateway turned the session down, "" if it did
// not. A 421 answer is drained here, as it is not passed on.
func staleSession(ex *exchange, err error) string {
	var sdkErr *sdk.Error
	switch {
	case err == nil && ex.response.StatusCode == http.StatusMisdirectedRequest:
		discard(ex.response.Body)
		return "HTTP 421"
	case errors.As(err, &sdkErr) && sdkErr.Code == pinMismatch:
		return "a TLS key change"
	}
	return ""
}

// admit lets through only what can be protected: a chat completion body for
// the configured upstream model, POSTed to the chat completions URL. The
// adapter sends embeddings and audio to the same apiUrl, and the node's own
// HTTP API reaches the adapter without the receiver's checks, so this is the
// place that keeps every other request off the network.
func (rt *roundTripper) admit(req *http.Request) (*chatCall, error) {
	if req.Method != http.MethodPost || req.URL == nil || req.URL.String() != ChatCompletionsURL {
		return nil, refused("only POST " + ChatCompletionsURL + " is served")
	}
	if req.Body == nil || req.Body == http.NoBody {
		return nil, &bodyRefused{"the request has no body"}
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, refused("the request body cannot be read")
	}
	model, err := chatModel(body)
	if err != nil {
		return nil, err
	}

	info, err := rt.v.resolve(rt.modelID)
	if err != nil {
		return nil, err
	}
	// The receipt is signed over the model name in the request, and aliases
	// are off, so a body for any other name is not this model's request.
	if model != info.UpstreamModel {
		return nil, &bodyRefused{"the body is for another model than the configured one"}
	}

	return &chatCall{
		model:  model,
		body:   body,
		apiKey: bearerKey(req.Header),
		accept: req.Header.Get("Accept"),
	}, nil
}

func refused(reason string) error {
	return fmt.Errorf("nearai: request refused: %s", reason)
}

// bodyRefused is a request turned away for what its body holds. That is the
// sender's doing, not the backend's, so it is answered the way a backend
// answers a bad request: an error from RoundTrip would count against the
// model's health.
type bodyRefused struct {
	reason string // names a field at most, never a value
}

func (e *bodyRefused) Error() string {
	return "nearai: request refused: " + e.reason
}

// response is the 400 the adapter reads and passes on to the consumer, in
// OpenAI's error format. Nothing was sent.
func (e *bodyRefused) response(req *http.Request) *http.Response {
	body, _ := json.Marshal(map[string]map[string]string{
		"error": {"message": e.Error(), "type": "invalid_request_error"},
	})
	return &http.Response{
		Status:        "400 Bad Request",
		StatusCode:    http.StatusBadRequest,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// requestFields is every top-level key a chat completion body may carry to
// NEAR, with the shape its value must have. The SDK encrypts a fixed set of
// fields and sends every other key as it came, so any key not listed here, or
// a value of another shape, could carry content to the Gateway in the clear:
// legacy functions, a prediction, a JSON schema, metadata, documents.
//
// Keys match exactly, as the SDK matches them: it encrypts "messages" and
// would send "Messages" as it is.
var requestFields = map[string]func(json.RawMessage) bool{
	"model":    isString,
	"messages": isObjectArray,

	"stream": isBool,
	"stream_options": objectWith(map[string]func(json.RawMessage) bool{
		"include_usage":          isBool,
		"continuous_usage_stats": isBool,
	}),

	"max_tokens":            isNumber,
	"max_completion_tokens": isNumber,
	"temperature":           isNumber,
	"top_p":                 isNumber,
	"top_k":                 isNumber,
	"min_p":                 isNumber,
	"n":                     isNumber,
	"seed":                  isNumber,
	"presence_penalty":      isNumber,
	"frequency_penalty":     isNumber,
	"repetition_penalty":    isNumber,
	"top_logprobs":          isNumber,

	"logprobs":            isBool,
	"logit_bias":          objectOf(isNumber),
	"parallel_tool_calls": isBool,
	"store":               isBool,

	"reasoning_effort":  isString,
	"service_tier":      isString,
	"user":              isString,
	"safety_identifier": isString,
	"stop":              either(isString, arrayOf(isString)),

	"tools": arrayOf(objectWith(map[string]func(json.RawMessage) bool{
		"type": isString,
		// The SDK encrypts name, description and parameters; any other key
		// of a tool's function would go out as it is.
		"function": objectWith(map[string]func(json.RawMessage) bool{
			"name":        isString,
			"description": isString,
			"parameters":  func(json.RawMessage) bool { return true },
			"strict":      isBool,
		}),
	})),
	"tool_choice": either(isString, objectWith(map[string]func(json.RawMessage) bool{
		"type":     oneOf("function"),
		"function": objectWith(map[string]func(json.RawMessage) bool{"name": isString}, "name"),
	}, "type", "function")),
	"function_call":        either(isString, objectWith(map[string]func(json.RawMessage) bool{"name": isString}, "name")),
	"response_format":      objectWith(map[string]func(json.RawMessage) bool{"type": oneOf("text", "json_object")}, "type"),
	"chat_template_kwargs": isTemplateKwargs,
}

// templateKwargWords are the template switches that take a word, each with
// every word its template knows. The reasoning bindings of internal/apispec
// set them for gpt-oss and MiniMax-M3. A word from a closed set says no more
// than a bool; any other string could carry text.
var templateKwargWords = map[string]func(json.RawMessage) bool{
	"reasoning_effort": oneOf("low", "medium", "high"),
	"thinking_mode":    oneOf("enabled", "disabled", "adaptive"),
}

// isTemplateKwargs accepts template switches such as enable_thinking: bools,
// numbers, and the words of templateKwargWords under their own keys.
func isTemplateKwargs(value json.RawMessage) bool {
	fields := jsonObject(value)
	if fields == nil {
		return false
	}
	for key, field := range fields {
		word, takesWord := templateKwargWords[key]
		if !isBool(field) && !isNumber(field) && !(takesWord && word(field)) {
			return false
		}
	}
	return true
}

// chatModel returns the model a chat completion body names, or why the body
// is not sent. A body counts as a chat completion only if messages is an array
// of objects: that is the shape the SDK encrypts, and it leaves any other
// shape in the clear without an error.
func chatModel(body []byte) (string, error) {
	fields := jsonObject(body)
	var model string
	if fields == nil || !isObjectArray(fields["messages"]) || !isString(fields["model"]) ||
		json.Unmarshal(fields["model"], &model) != nil || model == "" {
		return "", &bodyRefused{"the body is not a chat completion request"}
	}

	// In order, so that a body with several refused fields is always refused
	// for the same one.
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		shape, known := requestFields[key]
		switch {
		case !known:
			return "", &bodyRefused{fmt.Sprintf("field %q is not sent to NEAR", key)}
		case jsonKind(fields[key]) == 'n':
			// null stands for a field left out; model and messages are checked above.
		case !shape(fields[key]):
			return "", &bodyRefused{fmt.Sprintf("field %q has a form that is not sent to NEAR", key)}
		}
	}
	return model, nil
}

// jsonKind is the first byte of a JSON value, which tells its type, or 0 for
// no value. The values checked here come out of a document that parsed.
func jsonKind(value json.RawMessage) byte {
	value = bytes.TrimLeft(value, " \t\r\n")
	if len(value) == 0 {
		return 0
	}
	return value[0]
}

func isString(value json.RawMessage) bool {
	return jsonKind(value) == '"'
}

func isBool(value json.RawMessage) bool {
	kind := jsonKind(value)
	return kind == 't' || kind == 'f'
}

func isNumber(value json.RawMessage) bool {
	kind := jsonKind(value)
	return kind == '-' || (kind >= '0' && kind <= '9')
}

func isObjectArray(value json.RawMessage) bool {
	return arrayOf(func(item json.RawMessage) bool { return jsonObject(item) != nil })(value)
}

// jsonObject decodes an object, nil if the value is not one.
func jsonObject(value json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if jsonKind(value) != '{' || json.Unmarshal(value, &fields) != nil {
		return nil
	}
	return fields
}

// arrayOf accepts an array whose every item has the shape.
func arrayOf(shape func(json.RawMessage) bool) func(json.RawMessage) bool {
	return func(value json.RawMessage) bool {
		var items []json.RawMessage
		if jsonKind(value) != '[' || json.Unmarshal(value, &items) != nil {
			return false
		}
		for _, item := range items {
			if !shape(item) {
				return false
			}
		}
		return true
	}
}

// objectOf accepts an object whose every value has the shape.
func objectOf(shape func(json.RawMessage) bool) func(json.RawMessage) bool {
	return func(value json.RawMessage) bool {
		fields := jsonObject(value)
		if fields == nil {
			return false
		}
		for _, field := range fields {
			if !shape(field) {
				return false
			}
		}
		return true
	}
}

// objectWith accepts an object that has the required keys and no key without
// a shape, each value of its key's shape.
func objectWith(shapes map[string]func(json.RawMessage) bool, required ...string) func(json.RawMessage) bool {
	return func(value json.RawMessage) bool {
		fields := jsonObject(value)
		if fields == nil {
			return false
		}
		for _, key := range required {
			if _, ok := fields[key]; !ok {
				return false
			}
		}
		for key, field := range fields {
			if shape, ok := shapes[key]; !ok || !shape(field) {
				return false
			}
		}
		return true
	}
}

func either(shapes ...func(json.RawMessage) bool) func(json.RawMessage) bool {
	return func(value json.RawMessage) bool {
		return slices.ContainsFunc(shapes, func(shape func(json.RawMessage) bool) bool { return shape(value) })
	}
}

// oneOf accepts a string that is one of values.
func oneOf(values ...string) func(json.RawMessage) bool {
	return func(value json.RawMessage) bool {
		var text string
		return isString(value) && json.Unmarshal(value, &text) == nil && slices.Contains(values, text)
	}
}

func bearerKey(header http.Header) string {
	scheme, key, ok := strings.Cut(header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(key)
}

// send encrypts the call to the session's model key and sends it on the
// session's pinned connection. Every send has its own client key, so a
// repeated send shares nothing with the one before it.
func (c *chatCall) send(ctx context.Context, s *session) (*exchange, error) {
	// A config reload between admission and here can have renamed the model's
	// upstream. The key of a session attested for another name is not one to
	// encrypt this body to.
	if s.upstreamModel != c.model {
		return nil, refused("the model was reconfigured while the request was on its way")
	}

	// This request only carries the plaintext into the SDK. It is built from
	// scratch so that nothing of the adapter's request but the body, the key
	// and the Accept header can reach NEAR, and it is never given to a transport.
	clear, err := http.NewRequestWithContext(ctx, http.MethodPost, ChatCompletionsURL, bytes.NewReader(c.body))
	if err != nil {
		return nil, bodyError("building the request", err)
	}
	if c.apiKey != "" {
		clear.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	if c.accept != "" {
		clear.Header.Set("Accept", c.accept)
	}
	// The receipt is signed over the bytes of the response as the model wrote
	// them, so the Gateway must not compress them.
	clear.Header.Set("Accept-Encoding", "identity")

	prepared, err := sdk.PrepareE2EEChatRequest(clear, s.key)
	if err != nil {
		return nil, bodyError("encrypting the request", err)
	}
	out := prepared.Request
	wire, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, bodyError("encrypting the request", err)
	}
	out.Body = io.NopCloser(bytes.NewReader(wire))
	// Without GetBody the transport cannot send the request a second time by
	// itself after a connection failure.
	out.GetBody = nil

	response, err := s.transport.RoundTrip(out)
	if err != nil {
		return nil, fmt.Errorf("nearai: sending the request: %w", err)
	}
	return &exchange{prepared: prepared, wire: wire, response: response}, nil
}

// deliver turns the Gateway's answer into what the adapter reads: an upstream
// error as it came, a completion decrypted. For a completion it also arranges
// the receipt check, which runs once the response is complete and never holds
// the response back.
func (rt *roundTripper) deliver(s *session, call *chatCall, ex *exchange) (*http.Response, error) {
	response := ex.response
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return response, nil
	}

	// The receipt covers the bytes on the wire. Identity was asked for; an
	// answer in another encoding could be neither decrypted nor checked.
	if encoding := strings.TrimSpace(response.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		discard(response.Body)
		return nil, errors.New("nearai: the response is content-encoded although identity was requested")
	}

	r := receipt{modelID: rt.modelID, session: s, apiKey: call.apiKey, request: ex.wire}

	if isEventStream(response.Header) {
		capture := &wireCapture{src: response.Body}
		response.Body = newStreamBody(ex.prepared.DecryptSSE(&wireLimit{src: capture}), func(completionID string, failed bool) {
			r.completionID = completionID
			switch {
			case failed || !capture.eof:
				rt.v.settle(r, "the stream did not complete")
			case capture.overflow:
				rt.v.settle(r, "the response is larger than a receipt can cover")
			default:
				r.response = capture.buf.Bytes()
				rt.v.settle(r, "")
			}
		})
		// The adapter compares the media type exactly; what is returned here is a stream.
		response.Header.Set("Content-Type", contentTypeEventStream)
		response.Header.Del("Content-Length")
		response.ContentLength = -1
		return response, nil
	}

	wire, err := readCaptured(response.Body)
	if err != nil {
		return nil, err
	}
	plain, err := ex.prepared.DecryptJSON(wire)
	if err != nil {
		return nil, bodyError("decrypting the response", err)
	}
	response.Body = io.NopCloser(bytes.NewReader(plain))
	response.ContentLength = int64(len(plain))
	response.Header.Set("Content-Length", strconv.Itoa(len(plain)))

	r.response = wire
	r.completionID = completionID(plain)
	rt.v.settle(r, "")
	return response, nil
}

func isEventStream(header http.Header) bool {
	mediaType, _, _ := strings.Cut(header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), contentTypeEventStream)
}

// readCaptured reads a whole response body, which is both decrypted and kept
// for the receipt, and so may not be larger than what a receipt can cover.
func readCaptured(body io.ReadCloser) ([]byte, error) {
	defer body.Close()

	wire, err := io.ReadAll(io.LimitReader(body, MaxCapturedBody+1))
	if err != nil {
		return nil, bodyError("reading the response", err)
	}
	if len(wire) > MaxCapturedBody {
		return nil, errors.New("nearai: the response is larger than a receipt can cover")
	}
	return wire, nil
}

func completionID(body []byte) string {
	var completion struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &completion); err != nil {
		return ""
	}
	return completion.ID
}

// discard drops a response that is not passed on, reading a little of it first
// so that the connection can be reused.
func discard(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}
