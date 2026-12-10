package nearai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

const contentTypeEventStream = "text/event-stream"

// roundTripper is the transport of the client that one chat request of the
// stock OpenAI adapter is given. The adapter builds a plain OpenAI request; the
// only thing that leaves here is that request encrypted to a verified model key,
// inside OHTTP on the provider's session route.
type roundTripper struct {
	c         *Client
	upstream  string
	keyConfig json.RawMessage
	routes    nearrelay.Routes
	cacheSalt string

	// receipt is set once a completion arrived, and read once the adapter is
	// done with it.
	receipt func() receipt
}

// exchange is one encrypted request and NEAR's answer to it.
type exchange struct {
	decryptor decryptor
	wire      []byte // the exact bytes sent; the receipt is signed over them
	response  *http.Response
}

// decryptor opens the answer to the request it was made with.
type decryptor interface {
	DecryptJSON(wire []byte) ([]byte, error)
	DecryptSSE(source io.ReadCloser) io.ReadCloser
}

// sealV4 encrypts the whole body of a chat request to the model key. This is
// the only place where content is encrypted for the model.
func sealV4(clear *http.Request, key sdk.E2EEModelKey) (decryptor, *http.Request, error) {
	prepared, err := sdk.PrepareE2EEV4Request(clear, key, "/v1/chat/completions")
	if err != nil {
		return nil, nil, err
	}
	return prepared, prepared.Request, nil
}

func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// A RoundTripper owns the request body and closes it on every path.
	defer req.Body.Close()

	plain, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, bodyError("reading the request", err)
	}
	body, err := protectBody(plain, rt.cacheSalt)
	var refusal *bodyRefused
	if errors.As(err, &refusal) {
		return refusal.response(req), nil
	}
	if err != nil {
		return nil, err
	}

	ctx := req.Context()
	v, err := rt.c.ensure(ctx, rt.upstream, rt.keyConfig, rt.routes)
	if err != nil {
		return nil, err
	}
	ex, err := rt.send(ctx, v, body, req.Header.Get("Accept"))
	if err != nil {
		return nil, err
	}
	if ex.response.StatusCode == http.StatusMisdirectedRequest {
		// NEAR no longer serves the key this request is encrypted to, and has
		// not processed it. So the model is verified again and the request sent
		// once more, encrypted anew from the plaintext.
		discard(ex.response.Body)
		rt.c.drop(rt.upstream, v)
		if v, err = rt.c.ensure(ctx, rt.upstream, rt.keyConfig, rt.routes); err != nil {
			return nil, err
		}
		if ex, err = rt.send(ctx, v, body, req.Header.Get("Accept")); err != nil {
			return nil, err
		}
		if ex.response.StatusCode == http.StatusMisdirectedRequest {
			discard(ex.response.Body)
			return nil, errors.New("nearai: HTTP 421 right after a new verification")
		}
	}
	return rt.deliver(v, ex)
}

// bodyRefused is a request turned away for what its body holds. It is answered
// the way a backend answers a bad request, so that the caller sees a 400.
type bodyRefused struct {
	reason string // names a field at most, never a value
}

func (e *bodyRefused) Error() string {
	return "nearai: request refused: " + e.reason
}

// response is the 400 the adapter reads and passes on to the caller, in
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

// inputFields are the top-level keys, and mediaKeys the keys inside them, where
// NEAR's model proxy looks for media.
var (
	inputFields = []string{"messages", "input", "prompt", "query", "queries", "documents", "items", "text_1", "text_2", "data_1", "data_2"}
	mediaKeys   = []string{"image_url", "input_image", "image", "image_pil", "audio_url", "video_url", "video"}
)

// protectBody returns the body that is encrypted for the model, or why it is
// not sent. Encryption protects the content on its way; this keeps the model's
// TEE from sending any of it out again.
func protectBody(plain []byte, cacheSalt string) ([]byte, error) {
	var body map[string]any
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil || body == nil {
		return nil, &bodyRefused{"the body is not a JSON object"}
	}

	// NEAR runs a tool of its own for some other types, web_context_search for
	// one, which sends queries written by the model to a search service.
	tools, _ := body["tools"].([]any)
	for _, item := range tools {
		if tool, _ := item.(map[string]any); tool["type"] != "function" {
			return nil, &bodyRefused{`only tools of type "function" are supported`}
		}
	}
	// NEAR's TEE downloads a linked file, so the link would leave it.
	for _, field := range inputFields {
		if key := linkedMedia(body[field]); key != "" {
			return nil, &bodyRefused{key + ` must be a "data:" URL, links are not supported`}
		}
	}
	// All consumers of one provider are one customer to NEAR and would share its
	// prompt cache: one could guess another's prompt and see in cached_tokens
	// that it was right.
	body["cache_salt"] = cacheSalt

	protected, err := json.Marshal(body)
	if err != nil {
		return nil, bodyError("encoding the request", err)
	}
	return protected, nil
}

// linkedMedia returns the first key under value that names a medium by anything
// but a data: URL, "" if there is none. The URL is the key's value or its url.
func linkedMedia(value any) string {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			if key := linkedMedia(item); key != "" {
				return key
			}
		}
	case map[string]any:
		for _, key := range mediaKeys {
			medium := value[key]
			if medium == nil {
				continue
			}
			if object, ok := medium.(map[string]any); ok {
				medium = object["url"]
			}
			if url, _ := medium.(string); !strings.HasPrefix(url, "data:") {
				return key
			}
		}
		for _, item := range value {
			if key := linkedMedia(item); key != "" {
				return key
			}
		}
	}
	return ""
}

// send encrypts the body to the verified model key and sends it inside OHTTP on
// the session route. Every send has its own client key, so a repeated send
// shares nothing with the one before it.
func (rt *roundTripper) send(ctx context.Context, v *verification, body []byte, accept string) (*exchange, error) {
	// This request only carries the plaintext into the SDK. It is built from
	// scratch so that nothing of the adapter's request but the body and the
	// Accept header can reach NEAR, and it is never given to a transport.
	clear, err := http.NewRequestWithContext(ctx, http.MethodPost, nearrelay.ChatCompletionsURL, bytes.NewReader(body))
	if err != nil {
		return nil, bodyError("building the request", err)
	}
	if accept != "" {
		clear.Header.Set("Accept", accept)
	}
	// The receipt is signed over the bytes of the response as the model wrote
	// them, so NEAR's gateway must not compress them.
	clear.Header.Set("Accept-Encoding", "identity")

	answer, out, err := rt.c.seal(clear, v.key)
	if err != nil {
		return nil, bodyError("encrypting the request", err)
	}
	wire, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, bodyError("encrypting the request", err)
	}
	out.Body = io.NopCloser(bytes.NewReader(wire))

	transport, err := v.ohttp(rt.routes.InSession)
	if err != nil {
		return nil, stepError("nearai: sending the request", err)
	}
	response, err := transport.RoundTrip(out)
	if err != nil {
		return nil, stepError("nearai: sending the request", err)
	}
	return &exchange{decryptor: answer, wire: wire, response: response}, nil
}

// deliver turns NEAR's answer into what the adapter reads: an upstream error as
// it came, a completion decrypted. For a completion it also keeps what its
// receipt is checked against.
func (rt *roundTripper) deliver(v *verification, ex *exchange) (*http.Response, error) {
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

	r := receipt{verification: v, request: ex.wire}

	if isEventStream(response.Header) {
		capture := &wireCapture{src: response.Body}
		stream := newStreamBody(ex.decryptor.DecryptSSE(capture))
		rt.receipt = func() receipt {
			r.completionID = stream.completionID
			switch {
			case !capture.eof || (stream.err != nil && stream.err != io.EOF):
				r.unverifiable = "the stream did not complete"
			case capture.overflow:
				r.unverifiable = "the response is larger than a receipt can cover"
			default:
				r.response = capture.buf.Bytes()
			}
			return r
		}
		response.Body = stream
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
	plain, err := ex.decryptor.DecryptJSON(wire)
	if err != nil {
		return nil, bodyError("decrypting the response", err)
	}
	response.Body = io.NopCloser(bytes.NewReader(plain))
	response.ContentLength = int64(len(plain))
	response.Header.Set("Content-Length", strconv.Itoa(len(plain)))

	r.response = wire
	r.completionID = completionID(plain)
	rt.receipt = func() receipt { return r }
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

	wire, err := io.ReadAll(io.LimitReader(body, maxCapturedBody+1))
	if err != nil {
		return nil, bodyError("reading the response", err)
	}
	if len(wire) > maxCapturedBody {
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
