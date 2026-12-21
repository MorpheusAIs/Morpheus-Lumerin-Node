package aiengine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/stretchr/testify/require"
)

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

func TestApplyModelParametersNoParametersLeavesBodyUnchanged(t *testing.T) {
	body := []byte(`{"model":"m"}`)
	got, err := applyModelParameters(body, nil)
	require.NoError(t, err)
	require.JSONEq(t, string(body), string(got))
}

func TestApplyModelParametersWritesNestedObjectForDottedKey(t *testing.T) {
	body := []byte(`{"model":"llama-3.3-70b","messages":[]}`)
	got, err := applyModelParameters(body, ModelParameters{
		"venice_parameters.include_venice_system_prompt": "false",
	})
	require.NoError(t, err)

	out := decodeBody(t, got)
	venice, ok := out["venice_parameters"].(map[string]any)
	require.True(t, ok, "venice_parameters should be an object, got %T", out["venice_parameters"])
	require.Equal(t, false, venice["include_venice_system_prompt"], "valid JSON false must be sent as a boolean")
	require.Equal(t, "llama-3.3-70b", out["model"])
}

func TestApplyModelParametersKeepsExistingSiblingAndNonJSONAsString(t *testing.T) {
	body := []byte(`{"model":"m","venice_parameters":{"enable_web_search":"on"}}`)
	got, err := applyModelParameters(body, ModelParameters{
		"venice_parameters.include_venice_system_prompt": "false",
		"top_k": "40",
		"user":  "reseller-1",
	})
	require.NoError(t, err)

	out := decodeBody(t, got)
	venice := out["venice_parameters"].(map[string]any)
	require.Equal(t, "on", venice["enable_web_search"], "existing nested key must survive")
	require.Equal(t, false, venice["include_venice_system_prompt"])
	require.Equal(t, float64(40), out["top_k"], "numeric JSON must be sent as a number")
	require.Equal(t, "reseller-1", out["user"], "non-JSON text must be sent as a string")
}

func TestApplyModelParametersNeverReplacesReservedFields(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	got, err := applyModelParameters(body, ModelParameters{
		"model":    "attacker",
		"messages": "[]",
		"stream":   "false",
	})
	require.NoError(t, err)

	out := decodeBody(t, got)
	require.Equal(t, "m", out["model"])
	require.Equal(t, true, out["stream"])
	messages := out["messages"].([]any)
	require.Len(t, messages, 1)
}

func TestApplyModelParametersSkipsUnusablePaths(t *testing.T) {
	body := []byte(`{"model":"m","temperature":0.5}`)
	got, err := applyModelParameters(body, ModelParameters{
		"":                  "ignored",
		"temperature.extra": "ignored", // parent is a number, not an object
		".top":              "ignored",
		"a..b":              "ignored",
	})
	require.NoError(t, err)

	out := decodeBody(t, got)
	require.Equal(t, float64(0.5), out["temperature"], "a non-object parent must be left untouched")
	require.NotContains(t, out, "")
	require.NotContains(t, out, ".top")
}

// TestOpenAIPromptSendsConfiguredParameters proves the adapter actually puts
// the model's configured parameters on the wire, which is what lets a resale
// provider set venice_parameters.include_venice_system_prompt without a shim.
func TestOpenAIPromptSendsConfiguredParameters(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = decodeBody(t, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	engine := NewOpenAIEngine("llama-3.3-70b", server.URL, "key", ModelParameters{
		"venice_parameters.include_venice_system_prompt": "false",
	}, time.Minute, &lib.LoggerMock{}, nil)

	req := &gcs.OpenAICompletionRequestExtra{}
	require.NoError(t, engine.Prompt(context.Background(), req, func(ctx context.Context, chunk gcs.Chunk, errResp *gcs.AiEngineErrorResponse) error {
		return nil
	}))

	require.Equal(t, "llama-3.3-70b", received["model"])
	venice, ok := received["venice_parameters"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, false, venice["include_venice_system_prompt"])
}

// TestApiAdapterFactoryPassesParametersToOpenAIAdapter guards the factory
// wiring: the parameters argument must reach the OpenAI adapter, not be dropped.
func TestApiAdapterFactoryPassesParametersToOpenAIAdapter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received := decodeBody(t, body)
		venice, _ := received["venice_parameters"].(map[string]any)
		if venice == nil || venice["include_venice_system_prompt"] != false {
			t.Errorf("parameters did not reach the upstream request: %s", string(body))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[]}`))
	}))
	defer server.Close()

	engine, ok := ApiAdapterFactory(API_TYPE_OPENAI, "m", server.URL, "key", ModelParameters{
		"venice_parameters.include_venice_system_prompt": "false",
	}, time.Minute, &lib.LoggerMock{}, nil)
	require.True(t, ok)

	require.NoError(t, engine.Prompt(context.Background(), &gcs.OpenAICompletionRequestExtra{}, func(ctx context.Context, chunk gcs.Chunk, errResp *gcs.AiEngineErrorResponse) error {
		return nil
	}))
}
