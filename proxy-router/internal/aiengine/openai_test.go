package aiengine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/stretchr/testify/require"
)

func promptViaMockBackend(t *testing.T, statusCode int, responseBody string) *gcs.AiEngineErrorResponse {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()

	engine := NewOpenAIEngine("test-model", server.URL, "", nil, time.Minute, &lib.LoggerMock{}, nil)

	var captured *gcs.AiEngineErrorResponse
	err := engine.Prompt(context.Background(), &gcs.OpenAICompletionRequestExtra{}, func(ctx context.Context, completion gcs.Chunk, errResp *gcs.AiEngineErrorResponse) error {
		captured = errResp
		return nil
	})
	if err != nil {
		t.Fatalf("Prompt returned unexpected error: %v", err)
	}
	if captured == nil {
		t.Fatal("expected error callback with AiEngineErrorResponse, got none")
	}
	return captured
}

func TestReadErrorPropagatesUpstreamStatusCode(t *testing.T) {
	resp := promptViaMockBackend(t, http.StatusTooManyRequests, `{"error":{"message":"Rate limit exceeded","code":"rate_limit_exceeded"}}`)

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusTooManyRequests)
	}
	if resp.ProviderModelError == nil {
		t.Error("ProviderModelError should contain the parsed upstream body")
	}
}

func TestReadErrorPropagatesStatusForNonJSONBody(t *testing.T) {
	resp := promptViaMockBackend(t, http.StatusServiceUnavailable, "upstream capacity exhausted")

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusServiceUnavailable)
	}
	wrapped, ok := resp.ProviderModelError.(map[string]interface{})
	if !ok {
		t.Fatalf("ProviderModelError = %T, want wrapped map", resp.ProviderModelError)
	}
	inner, ok := wrapped["error"].(map[string]interface{})
	if !ok {
		t.Fatalf("wrapped error missing: %v", wrapped)
	}
	if inner["message"] != "upstream capacity exhausted" {
		t.Errorf("message = %v, want raw upstream text", inner["message"])
	}
}

func TestAiEngineErrorResponseHTTPStatusCode(t *testing.T) {
	cases := []struct {
		name     string
		upstream int
		want     int
	}{
		{"unknown defaults to 400", 0, 400},
		{"429 preserved", 429, 429},
		{"503 preserved", 503, 503},
		{"non-error code falls back to 400", 200, 400},
		{"out-of-range falls back to 400", 700, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := gcs.NewAiEngineErrorResponse(tc.upstream, map[string]interface{}{})
			if got := resp.HTTPStatusCode(); got != tc.want {
				t.Errorf("HTTPStatusCode() = %d, want %d", got, tc.want)
			}
		})
	}
}

// Only the terminator line ends a stream. A delta that carries the text
// "[DONE]" is content: taking it for the end would cut the answer short and
// still report it as complete.
func TestReadStreamEndsOnlyAtExactDone(t *testing.T) {
	chunk := func(content string) string {
		return `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"` + content + `"}}]}` + "\n\n"
	}
	body := chunk("print [DONE] when") + chunk(" finished") + "data: [DONE] \n\n" + chunk("after the end")

	_, chunks, errResp := promptWithMeta(t, metaBackend{status: 200, headers: map[string]string{"Content-Type": "text/event-stream"}, body: body}, true)
	require.Nil(t, errResp)
	require.Len(t, chunks, 3)
	require.Equal(t, "print [DONE] when", chunks[0].String())
	require.Equal(t, " finished", chunks[1].String())
	require.Equal(t, gcs.ChunkTypeControl, chunks[2].Type())
}
