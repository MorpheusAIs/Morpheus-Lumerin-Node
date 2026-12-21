package aiengine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	c "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal"
	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	"github.com/sashabaranov/go-openai"
)

const API_TYPE_OPENAI = "openai"

// API_TYPE_NEAR_RELAY is a NEAR AI Cloud model. If its model has the tee tag on
// chain, the node serves it only through a relay: consumers verify NEAR and
// encrypt to it themselves, and the node forwards what it cannot read. Then this
// adapter carries only the node's own requests, the health probe and the
// operator's local chat. Without the tag it is an ordinary model, and this
// adapter serves its prompts too. Either way it sends the NEAR key only to
// nearrelay.ChatCompletionsURL, which the models-config loader sets.
const API_TYPE_NEAR_RELAY = nearrelay.ApiType

type OpenAI struct {
	baseURL    string
	apiKey     string
	modelName  string
	parameters ModelParameters
	client     *http.Client
	llmTimeout time.Duration
	log        lib.ILogger
}

func NewOpenAIEngine(modelName, baseURL, apiKey string, parameters ModelParameters, llmTimeout time.Duration, log lib.ILogger, httpClient *http.Client) *OpenAI {
	if baseURL != "" {
		baseURL = strings.TrimSuffix(baseURL, "/")
	}
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &OpenAI{
		baseURL:    baseURL,
		modelName:  modelName,
		apiKey:     apiKey,
		parameters: parameters,
		client:     httpClient,
		llmTimeout: llmTimeout,
		log:        log,
	}
}

func (a *OpenAI) Prompt(ctx context.Context, compl *gcs.OpenAICompletionRequestExtra, cb gcs.CompletionCallback) error {
	if a.llmTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.llmTimeout)
		defer cancel()
	}

	compl.Model = a.modelName
	requestBody, err := json.Marshal(compl)
	if err != nil {
		return fmt.Errorf("failed to encode request: %v", err)
	}
	requestBody, err = applyModelParameters(requestBody, a.parameters)
	if err != nil {
		return fmt.Errorf("failed to apply model parameters: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", a.baseURL, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("failed to create request: %v", err)
	}

	if a.apiKey != "" {
		req.Header.Set(c.HEADER_AUTHORIZATION, fmt.Sprintf("%s %s", c.BEARER, a.apiKey))
	}
	req.Header.Set(c.HEADER_CONTENT_TYPE, c.CONTENT_TYPE_JSON)
	req.Header.Set(c.HEADER_CONNECTION, c.CONNECTION_KEEP_ALIVE)
	if compl.Stream {
		req.Header.Set(c.HEADER_ACCEPT, c.CONTENT_TYPE_EVENT_STREAM)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %v", err)
	}
	defer resp.Body.Close()

	log := a.log.With("request_id", lib.RequestIDFromContext(ctx))
	log.Infof("AI Model responded with status code: %d", resp.StatusCode)
	responseMetaFrom(ctx).recordResponse(resp.StatusCode, resp.Header)

	if resp.StatusCode != http.StatusOK {
		log.Warnf("AI Model responded with error: %d", resp.StatusCode)
		return a.readError(ctx, resp.StatusCode, resp.Body, cb)
	}

	if isContentTypeStream(resp.Header) {
		return a.readStream(ctx, resp.Body, cb)
	}

	return a.readResponse(ctx, resp.Body, cb)
}

func (a *OpenAI) readResponse(ctx context.Context, body io.Reader, cb gcs.CompletionCallback) error {
	var compl gcs.ChatCompletionResponseExtra
	if err := json.NewDecoder(body).Decode(&compl); err != nil {
		return fmt.Errorf("failed to decode response: %v", err)
	}
	responseMetaFrom(ctx).recordCompletion(&compl)

	chunk := gcs.NewChunkText(&compl)
	err := cb(ctx, chunk, nil)
	if err != nil {
		return fmt.Errorf("callback failed: %v", err)
	}

	return nil
}

func (a *OpenAI) readError(ctx context.Context, statusCode int, body io.Reader, cb gcs.CompletionCallback) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("failed to read error response body: %v", err)
	}
	responseMetaFrom(ctx).recordError(statusCode, raw)

	var parsed interface{}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		log := a.log.With("request_id", lib.RequestIDFromContext(ctx))
		response := strings.TrimSpace(string(raw))
		log.Errorf("No JSON found in error response from model: %v", response)
		parsed = map[string]interface{}{
			"error": map[string]interface{}{
				"message": response,
				"type":    "upstream_error",
			},
		}
		return cb(ctx, nil, gcs.NewAiEngineErrorResponse(statusCode, parsed))
	}

	if cbErr := cb(ctx, nil, gcs.NewAiEngineErrorResponse(statusCode, parsed)); cbErr != nil {
		return fmt.Errorf("callback failed: %v", cbErr)
	}
	return nil
}

func (a *OpenAI) readStream(ctx context.Context, body io.Reader, cb gcs.CompletionCallback) error {
	scanner := newSSEScanner(body)
	for scanner.Scan() {
		line := scanner.Text()

		if strings.HasPrefix(line, StreamDataPrefix) {
			data := line[len(StreamDataPrefix):] // Skip the "data: " prefix
			if isStreamFinished(data) {
				doneChunk := gcs.NewChunkControl(StreamDone)
				if err := cb(ctx, doneChunk, nil); err != nil {
					return fmt.Errorf("callback failed for done marker: %v", err)
				}
				return nil
			}

			var compl gcs.ChatCompletionStreamResponseExtra
			if err := json.Unmarshal([]byte(data), &compl); err != nil {
				return fmt.Errorf("error decoding response: %s\n%s", err, line)
			}
			responseMetaFrom(ctx).recordStreamChunk(&compl)

			// Call the callback function with the unmarshalled completion
			chunk := gcs.NewChunkStreaming(&compl)
			err := cb(ctx, chunk, nil)
			if err != nil {
				return fmt.Errorf("callback failed: %v", err)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading stream: %v", err)
	}

	return nil
}

// readTranscriptionStream handles streaming audio transcription responses
func (a *OpenAI) readTranscriptionStream(ctx context.Context, body io.Reader, cb gcs.CompletionCallback) error {
	scanner := newSSEScanner(body)
	for scanner.Scan() {
		line := scanner.Text()

		if strings.HasPrefix(line, StreamDataPrefix) {
			data := line[len(StreamDataPrefix):] // Skip the "data: " prefix

			if isStreamFinished(data) {
				return nil
			}

			var event map[string]interface{}
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				return fmt.Errorf("error decoding transcription stream response: %s\n%s", err, line)
			}

			eventType, ok := event["type"].(string)
			if !ok {
				continue
			}
			switch eventType {
			case "transcript.text.delta":
				dataStruct := gcs.AudioTranscriptionDelta{
					Delta: event["delta"].(string),
					Type:  eventType,
				}
				chunk := gcs.NewChunkAudioTranscriptionDelta(dataStruct)
				if err := cb(ctx, chunk, nil); err != nil {
					return fmt.Errorf("callback failed: %v", err)
				}

			case "transcript.text.done":
				dataStruct := gcs.AudioTranscriptionDelta{
					Type: eventType,
					Text: event["text"].(string),
				}
				chunk := gcs.NewChunkAudioTranscriptionDelta(dataStruct)
				if err := cb(ctx, chunk, nil); err != nil {
					return fmt.Errorf("callback failed: %v", err)
				}
				return nil

			case "error":
				errorMsg, _ := event["error"].(map[string]interface{})
				return fmt.Errorf("transcription error: %v", errorMsg)

			default:
				a.log.With("request_id", lib.RequestIDFromContext(ctx)).Infof("Received transcription event: %s", eventType)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading transcription stream: %v", err)
	}

	return nil
}

func (a *OpenAI) AudioTranscription(ctx context.Context, audioRequest *gcs.AudioTranscriptionRequest, cb gcs.CompletionCallback) error {
	audioRequest.Model = a.modelName
	stream := audioRequest.Stream

	// Prepare the request
	req, err := a.prepareTranscriptionRequest(ctx, audioRequest)
	if err != nil {
		return fmt.Errorf("failed to prepare transcription request: %w", err)
	}

	if stream {
		req.Header.Set(c.HEADER_ACCEPT, c.CONTENT_TYPE_EVENT_STREAM)
	}

	// Send the request
	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send transcription request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return a.readError(ctx, resp.StatusCode, resp.Body, cb)
	}

	// Check if response is streaming
	if stream && isContentTypeStream(resp.Header) {
		return a.readTranscriptionStream(ctx, resp.Body, cb)
	}

	// Process the response
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	return a.processTranscriptionResponse(ctx, responseBody, string(audioRequest.Format), cb)
}

func (a *OpenAI) prepareTranscriptionRequest(ctx context.Context, audioRequest *gcs.AudioTranscriptionRequest) (*http.Request, error) {
	// Open the audio file
	var file *os.File
	var err error = nil
	if audioRequest.FilePath != "" {
		file, err = os.Open(audioRequest.FilePath)
	} else {
		file, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open audio file: %w", err)
	}

	// Create multipart form data
	pr, contentType, err := a.createMultipartForm(file, audioRequest)
	if err != nil {
		return nil, err
	}

	// Create the request
	req, err := http.NewRequestWithContext(ctx, "POST", a.baseURL, pr)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(c.HEADER_CONNECTION, c.CONNECTION_KEEP_ALIVE)
	if a.apiKey != "" {
		req.Header.Set(c.HEADER_AUTHORIZATION, fmt.Sprintf("%s %s", c.BEARER, a.apiKey))
	}

	return req, nil
}

func (a *OpenAI) createMultipartForm(
	file *os.File,
	audioReq *gcs.AudioTranscriptionRequest,
) (*io.PipeReader, string, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)

	go func() {
		defer pw.Close()
		defer mw.Close()
		if file != nil {
			defer file.Close()
		}

		audioReq.FilePath = ""
		if err := lib.WriteForm(mw, audioReq); err != nil {
			_ = pw.CloseWithError(err)
			return
		}

		if file != nil {
			part, err := mw.CreateFormFile("file", filepath.Base(file.Name()))
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(part, file); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
	}()

	return pr, mw.FormDataContentType(), nil
}

func (a *OpenAI) processTranscriptionResponse(ctx context.Context, responseBody []byte, format string, cb gcs.CompletionCallback) error {
	if format == "json" || format == "verbose_json" {
		// Create a transcription response wrapper since we don't have a direct openai.AudioResponse struct
		var transcriptionResponse gcs.AudioResponseExtra
		if err := json.Unmarshal(responseBody, &transcriptionResponse); err != nil {
			return fmt.Errorf("failed to parse transcription response: %w", err)
		}

		// Create a proper response chunk
		chunk := gcs.NewChunkAudioTranscriptionJson(transcriptionResponse)

		// Call the callback with the transcription result
		if err := cb(ctx, chunk, nil); err != nil {
			return fmt.Errorf("callback failed: %w", err)
		}
		return nil
	} else {
		chunk := gcs.NewChunkAudioTranscriptionText(string(responseBody))
		if err := cb(ctx, chunk, nil); err != nil {
			return fmt.Errorf("callback failed: %w", err)
		}

		return nil
	}
}

func (a *OpenAI) AudioSpeech(ctx context.Context, audioRequest *gcs.AudioSpeechRequest, cb gcs.CompletionCallback) error {
	audioRequest.Model = openai.SpeechModel(a.modelName)

	// Prepare the speech request
	req, err := a.prepareSpeechRequest(ctx, audioRequest)
	if err != nil {
		return fmt.Errorf("failed to prepare speech request: %w", err)
	}

	// Send the request
	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send speech request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return a.readError(ctx, resp.StatusCode, resp.Body, cb)
	}

	// Stream the audio response in chunks
	return a.streamAudioResponse(ctx, resp.Body, cb)
}

// Embeddings handles vector embedding generation requests
func (a *OpenAI) Embeddings(ctx context.Context, embedRequest *gcs.EmbeddingsRequest, cb gcs.CompletionCallback) error {
	if a.llmTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.llmTimeout)
		defer cancel()
	}

	embedRequest.Model = openai.EmbeddingModel(a.modelName)

	requestBody, err := json.Marshal(embedRequest)
	if err != nil {
		return fmt.Errorf("failed to encode request: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", a.baseURL, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("failed to create request: %v", err)
	}

	if a.apiKey != "" {
		req.Header.Set(c.HEADER_AUTHORIZATION, fmt.Sprintf("%s %s", c.BEARER, a.apiKey))
	}
	req.Header.Set(c.HEADER_CONTENT_TYPE, c.CONTENT_TYPE_JSON)
	req.Header.Set(c.HEADER_CONNECTION, c.CONNECTION_KEEP_ALIVE)

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return a.readError(ctx, resp.StatusCode, resp.Body, cb)
	}

	var embResp gcs.EmbeddingsResponse
	if err := json.NewDecoder(resp.Body).Decode(&embResp); err != nil {
		return fmt.Errorf("failed to decode response: %v", err)
	}

	chunk := gcs.NewChunkEmbedding(embResp)
	return cb(ctx, chunk, nil)
}

func (a *OpenAI) prepareSpeechRequest(ctx context.Context, audioRequest *gcs.AudioSpeechRequest) (*http.Request, error) {
	jsonBody, err := json.Marshal(audioRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	// Create the request
	req, err := http.NewRequestWithContext(ctx, "POST", a.baseURL, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(c.HEADER_CONNECTION, c.CONNECTION_KEEP_ALIVE)
	if a.apiKey != "" {
		req.Header.Set(c.HEADER_AUTHORIZATION, fmt.Sprintf("%s %s", c.BEARER, a.apiKey))
	}

	return req, nil
}

func (a *OpenAI) streamAudioResponse(ctx context.Context, body io.Reader, cb gcs.CompletionCallback) error {
	const chunkSize = 8192 // 8KB chunks
	buffer := make([]byte, chunkSize)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		n, err := body.Read(buffer)
		if n > 0 {
			// Create a copy of the data to avoid buffer reuse issues
			chunkData := make([]byte, n)
			copy(chunkData, buffer[:n])

			// Create audio speech chunk
			chunk := gcs.NewChunkAudioSpeech(chunkData)

			// Call the callback with the audio chunk
			if cbErr := cb(ctx, chunk, nil); cbErr != nil {
				return fmt.Errorf("callback failed: %w", cbErr)
			}
		}

		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read response body: %w", err)
		}
	}

	chunk := gcs.NewChunkAudioSpeech(nil) // Final chunk to indicate end of stream
	if err := cb(ctx, chunk, nil); err != nil {
		return fmt.Errorf("callback failed for final chunk: %w", err)
	}

	return nil
}

func (a *OpenAI) Decisions(ctx context.Context, prompt *gcs.DecisionsRequest, cb gcs.CompletionCallback) error {
	return fmt.Errorf("decisions not supported")
}

func (a *OpenAI) ApiType() string {
	return API_TYPE_OPENAI
}

// isStreamFinished is true only for the terminator itself, which some backends
// send in quotes. A chunk whose content merely contains the text "[DONE]" is a
// chunk like any other: taking it for the end would cut the answer short and
// report it as complete.
func isStreamFinished(data string) bool {
	return strings.Trim(data, " \"\r") == StreamDone
}

func isContentTypeStream(header http.Header) bool {
	contentType := header.Get(c.HEADER_CONTENT_TYPE)
	cTypeParams := strings.Split(contentType, ";")
	cType := strings.TrimSpace(cTypeParams[0])
	return cType == c.CONTENT_TYPE_EVENT_STREAM
}

const (
	StreamDone       = "[DONE]"
	StreamDataPrefix = "data: "
)

var _ AIEngineStream = &OpenAI{}

// reservedRequestFields are top-level chat-completions fields a model's
// configured parameters may not replace: the consumer request or the adapter
// itself sets them per call.
var reservedRequestFields = map[string]struct{}{
	"model":    {},
	"messages": {},
	"stream":   {},
}

// applyModelParameters merges a model's configured parameters into a
// marshalled chat-completions request body. Keys are either a top-level field
// name ("top_k") or a dotted path into a nested object
// ("venice_parameters.include_venice_system_prompt"). A value that is valid
// JSON is sent as that JSON value (false, 40, {"a":1}); anything else is sent
// as a JSON string. Reserved fields are never replaced, and a path that cannot
// be written (an empty segment, or a parent that is not an object) is skipped:
// a misconfigured parameter must not break consumer traffic.
func applyModelParameters(body []byte, parameters ModelParameters) ([]byte, error) {
	if len(parameters) == 0 {
		return body, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	for key, value := range parameters {
		segments := strings.Split(key, ".")
		if !usableParameterPath(segments) {
			continue
		}
		setNestedField(payload, segments, encodeParameterValue(value))
	}
	return json.Marshal(payload)
}

// usableParameterPath reports whether key's segments name a field the adapter
// should write.
func usableParameterPath(segments []string) bool {
	if len(segments) == 0 {
		return false
	}
	if _, reserved := reservedRequestFields[segments[0]]; reserved {
		return false
	}
	for _, segment := range segments {
		if segment == "" {
			return false
		}
	}
	return true
}

// encodeParameterValue turns a configured string into the JSON value sent
// upstream: valid JSON is passed through, anything else becomes a JSON string.
func encodeParameterValue(value string) json.RawMessage {
	if json.Valid([]byte(value)) {
		return json.RawMessage(value)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return encoded
}

// setNestedField writes value at path inside payload, creating intermediate
// objects as needed. A path whose parent exists as a non-object is skipped,
// leaving the existing field untouched.
func setNestedField(payload map[string]json.RawMessage, path []string, value json.RawMessage) {
	if len(path) == 1 {
		payload[path[0]] = value
		return
	}
	var child map[string]json.RawMessage
	if raw, exists := payload[path[0]]; exists {
		if err := json.Unmarshal(raw, &child); err != nil {
			return
		}
	}
	if child == nil {
		child = map[string]json.RawMessage{}
	}
	setNestedField(child, path[1:], value)
	nested, err := json.Marshal(child)
	if err != nil {
		return
	}
	payload[path[0]] = nested
}
