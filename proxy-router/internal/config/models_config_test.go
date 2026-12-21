package config

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestModelConfigV2ParsesModelFamilyAndApiStack(t *testing.T) {
	raw := `{"models":[{"modelId":"0x01","modelName":"qwen3-235b","apiType":"openai","apiStack":"vllm","modelFamily":"qwen3","apiUrl":"http://h:8000/v1/chat/completions"}]}`
	var v2 ModelConfigsV2
	require.NoError(t, json.Unmarshal([]byte(raw), &v2))
	require.Len(t, v2.Models, 1)
	require.Equal(t, "openai", v2.Models[0].ApiType)
	require.Equal(t, "vllm", v2.Models[0].ApiStack)
	require.Equal(t, "qwen3", v2.Models[0].ModelFamily)
}

func TestModelConfigModelFamilyAndApiStackAreOptional(t *testing.T) {
	var cfg ModelConfig
	require.NoError(t, json.Unmarshal([]byte(`{"modelName":"m","apiType":"openai","apiUrl":"http://h/v1"}`), &cfg))
	require.Equal(t, "", cfg.ModelFamily)
	require.Equal(t, "", cfg.ApiStack)
}

func TestStackTransportTable(t *testing.T) {
	require.Len(t, StackTransport, 10)
	for _, stack := range []string{"openai", "vllm", "sglang", "llamacpp", "ollama", "venice", "openrouter", "litellm", "gemini"} {
		require.Equal(t, "openai", StackTransport[stack], stack)
	}
	require.Equal(t, "claudeai", StackTransport["anthropic"])
	for _, legacy := range []string{"claudeai", "prodia-sd", "prodia-sdxl", "prodia-v2", "hyperbolic-sd"} {
		require.NotContains(t, StackTransport, legacy, "legacy adapter %q must not be an apiStack value", legacy)
	}
}

func TestIsChatTransport(t *testing.T) {
	require.True(t, IsChatTransport("openai"))
	require.True(t, IsChatTransport("claudeai"))
	require.False(t, IsChatTransport("prodia-v2"))
	require.False(t, IsChatTransport(""))
}

func TestValidateApiStackAcceptsEveryPresetOnItsTransport(t *testing.T) {
	for stack, adapter := range StackTransport {
		require.NoError(t, ValidateApiStack("0x01", ModelConfig{ApiType: adapter, ApiStack: stack}), stack)
	}
}

func TestValidateApiStackRejectsUnknown(t *testing.T) {
	err := ValidateApiStack("0x01", ModelConfig{ApiType: "openai", ApiStack: "bogus"})
	require.EqualError(t, err, `model 0x01: unknown apiStack "bogus"`)
	err = ValidateApiStack("0x02", ModelConfig{ApiType: "claudeai", ApiStack: "claudeai"})
	require.EqualError(t, err, `model 0x02: unknown apiStack "claudeai"`)
}

func TestValidateApiStackRejectsTransportMismatch(t *testing.T) {
	err := ValidateApiStack("0x01", ModelConfig{ApiType: "claudeai", ApiStack: "vllm"})
	require.EqualError(t, err, `model 0x01: apiStack "vllm" requires apiType "openai", got "claudeai"`)
	err = ValidateApiStack("0x02", ModelConfig{ApiType: "openai", ApiStack: "anthropic"})
	require.EqualError(t, err, `model 0x02: apiStack "anthropic" requires apiType "claudeai", got "openai"`)
}

// Gemini's OpenAI-compatible endpoint speaks the openai transport; claudeai is
// a mismatch exactly like for every other openai preset.
func TestValidateApiStackGemini(t *testing.T) {
	require.NoError(t, ValidateApiStack("0x01", ModelConfig{ApiType: "openai", ApiStack: "gemini"}))
	err := ValidateApiStack("0x02", ModelConfig{ApiType: "claudeai", ApiStack: "gemini"})
	require.EqualError(t, err, `model 0x02: apiStack "gemini" requires apiType "openai", got "claudeai"`)
}

// The schema enum is what editors validate against; it must name exactly the
// presets the loader accepts.
func TestSchemaApiStackEnumMatchesStackTransport(t *testing.T) {
	raw, err := os.ReadFile("models-config-schema.json")
	require.NoError(t, err)
	var schema struct {
		Properties struct {
			Models struct {
				Items struct {
					Properties struct {
						ApiStack struct {
							Enum []string `json:"enum"`
						} `json:"apiStack"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"models"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	want := make([]string, 0, len(StackTransport))
	for stack := range StackTransport {
		want = append(want, stack)
	}
	require.ElementsMatch(t, want, schema.Properties.Models.Items.Properties.ApiStack.Enum)
}

func TestInitV2GeminiPresetTransport(t *testing.T) {
	const url = "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions"
	l := newLoaderFromContent(t, `{"models":[
		{"modelId":"0x01","modelName":"gemini-2.5-flash","apiType":"openai","apiStack":"gemini","apiUrl":"`+url+`"},
		{"modelId":"0x02","modelName":"gemini-2.5-flash","apiType":"claudeai","apiStack":"gemini","apiUrl":"`+url+`"}]}`)
	require.NoError(t, l.Init())
	ids, _ := l.GetAll()
	require.Len(t, ids, 2)
	require.Equal(t, "gemini", l.ModelConfigFromID("0x01").ApiStack)
	require.Equal(t, "", l.ModelConfigFromID("0x02").ApiStack, "claudeai transport: apiStack dropped, model kept")
	require.Equal(t, "gemini-2.5-flash", l.ModelConfigFromID("0x02").ModelName)
}

func TestValidateApiStackEmptyIsAcceptedForEveryLegacyApiType(t *testing.T) {
	for _, legacy := range []string{"openai", "claudeai", "prodia-sd", "prodia-sdxl", "prodia-v2", "hyperbolic-sd"} {
		require.NoError(t, ValidateApiStack("0x01", ModelConfig{ApiType: legacy}), legacy)
	}
}

type noopValidator struct{}

func (noopValidator) Struct(interface{}) error { return nil }

type fakeChain struct{}

func (fakeChain) ModelExists(context.Context, common.Hash) (bool, error) { return true, nil }

type fakeConn struct{}

func (fakeConn) TryConnect(context.Context, string) error { return nil }

func newLoaderFromContent(t *testing.T, content string) *ModelConfigLoader {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models-config.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return NewModelConfigLoader(path, "", noopValidator{}, fakeChain{}, fakeConn{}, lib.NewTestLogger())
}

func TestInitContentOverwritesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "models-config.json")
	old := `{"models":[{"modelId":"0x01","modelName":"old","apiType":"openai","apiUrl":"http://h/v1"}]}`
	neu := `{"models":[{"modelId":"0x02","modelName":"new","apiType":"openai","apiUrl":"http://h/v1"}]}`
	require.NoError(t, os.WriteFile(path, []byte(old), 0o644))
	l := NewModelConfigLoader(path, neu, noopValidator{}, fakeChain{}, fakeConn{}, lib.NewTestLogger())
	require.NoError(t, l.Init())
	require.Equal(t, "new", l.ModelConfigFromID("0x02").ModelName)
	require.Empty(t, l.ModelConfigFromID("0x01").ModelName)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, neu, string(got))
}

func TestInitEmptyContentKeepsExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "models-config.json")
	old := `{"models":[{"modelId":"0x01","modelName":"old","apiType":"openai","apiUrl":"http://h/v1"}]}`
	require.NoError(t, os.WriteFile(path, []byte(old), 0o644))
	l := NewModelConfigLoader(path, "", noopValidator{}, fakeChain{}, fakeConn{}, lib.NewTestLogger())
	require.NoError(t, l.Init())
	require.Equal(t, "old", l.ModelConfigFromID("0x01").ModelName)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, old, string(got))
}

func TestInitV2AcceptsApiStackAndLegacyApiTypes(t *testing.T) {
	l := newLoaderFromContent(t, `{"models":[
		{"modelId":"0x01","modelName":"qwen3-32b","apiType":"openai","apiStack":"vllm","apiUrl":"http://h/v1/chat/completions"},
		{"modelId":"0x02","modelName":"claude-sonnet-4-5","apiType":"claudeai","apiStack":"anthropic","apiUrl":"https://api.anthropic.com/v1/messages"},
		{"modelId":"0x03","modelName":"sd-xl","apiType":"prodia-v2","apiUrl":"https://inference.prodia.com/v2"}]}`)
	require.NoError(t, l.Init())
	ids, _ := l.GetAll()
	require.Len(t, ids, 3)
	require.Equal(t, "vllm", l.ModelConfigFromID("0x01").ApiStack)
	require.Equal(t, "anthropic", l.ModelConfigFromID("0x02").ApiStack)
	require.Equal(t, "", l.ModelConfigFromID("0x03").ApiStack)
}

func TestInitV2IgnoresBadApiStackAndKeepsEveryModel(t *testing.T) {
	l := newLoaderFromContent(t, `{"models":[
		{"modelId":"0x01","modelName":"ok","apiType":"openai","apiStack":"vllm","apiUrl":"http://h/v1"},
		{"modelId":"0x02","modelName":"mismatch","apiType":"openai","apiStack":"anthropic","apiUrl":"http://h/v1"},
		{"modelId":"0x03","modelName":"unknown","apiType":"openai","apiStack":"bogus","apiUrl":"http://h/v1"}]}`)
	require.NoError(t, l.Init())
	ids, _ := l.GetAll()
	require.Len(t, ids, 3, "every model is stored; only the bad apiStack is dropped")
	require.Equal(t, "vllm", l.ModelConfigFromID("0x01").ApiStack)
	require.Equal(t, "", l.ModelConfigFromID("0x02").ApiStack, "transport mismatch: apiStack dropped, model kept")
	require.Equal(t, "mismatch", l.ModelConfigFromID("0x02").ModelName)
	require.Equal(t, "", l.ModelConfigFromID("0x03").ApiStack, "unknown preset: apiStack dropped, model kept")
	require.Equal(t, "unknown", l.ModelConfigFromID("0x03").ModelName)
}

// The NEAR key goes only to the compiled URL, whatever the file says.
func TestInitPinsNearURL(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"v2", `{"models":[{"modelId":"0x01","modelName":"m","apiType":"near-relay","apiUrl":"https://example.com/v1/chat/completions"}]}`},
		{"legacy", `{"0x01":{"modelName":"m","apiType":"near-relay","apiUrl":"https://example.com/v1/chat/completions"}}`},
	} {
		l := newLoaderFromContent(t, tc.content)
		require.NoError(t, l.Init(), tc.name)
		require.Equal(t, nearrelay.ChatCompletionsURL, l.ModelConfigFromID("0x01").ApiURL, tc.name)
	}
}

func TestInitLegacyMapIgnoresUnknownApiStack(t *testing.T) {
	l := newLoaderFromContent(t, `{"0x01":{"modelName":"m","apiType":"openai","apiStack":"bogus","apiUrl":"http://h/v1"}}`)
	require.NoError(t, l.Init())
	ids, _ := l.GetAll()
	require.Len(t, ids, 1)
	require.Equal(t, "", l.ModelConfigFromID("0x01").ApiStack)
	require.Equal(t, "m", l.ModelConfigFromID("0x01").ModelName)
}

func TestValidateApiStackNormalizesWhitespaceAndCase(t *testing.T) {
	require.Equal(t, "vllm", NormalizeApiStack(" vLLM\t"))
	require.Equal(t, "", NormalizeApiStack("   "))
	require.NoError(t, ValidateApiStack("0x01", ModelConfig{ApiType: "openai", ApiStack: " VLLM "}))
	require.NoError(t, ValidateApiStack("0x01", ModelConfig{ApiType: "claudeai", ApiStack: "Anthropic"}))
	for _, legacy := range []string{"openai", "claudeai", "prodia-sd", "prodia-sdxl", "prodia-v2", "hyperbolic-sd"} {
		require.NoError(t, ValidateApiStack("0x01", ModelConfig{ApiType: legacy, ApiStack: " "}), legacy)
	}
	require.EqualError(t, ValidateApiStack("0x02", ModelConfig{ApiType: "openai", ApiStack: " Bogus "}), `model 0x02: unknown apiStack "bogus"`)
	require.EqualError(t, ValidateApiStack("0x03", ModelConfig{ApiType: "openai", ApiStack: "ANTHROPIC"}), `model 0x03: apiStack "anthropic" requires apiType "claudeai", got "openai"`)
}

func TestInitV2NormalizesApiStack(t *testing.T) {
	l := newLoaderFromContent(t, `{"models":[
		{"modelId":"0x01","modelName":"a","apiType":"openai","apiStack":" Vllm ","apiUrl":"http://h/v1"},
		{"modelId":"0x02","modelName":"b","apiType":"openai","apiStack":" ","apiUrl":"http://h/v1"}]}`)
	require.NoError(t, l.Init())
	ids, _ := l.GetAll()
	require.Len(t, ids, 2)
	require.Equal(t, "vllm", l.ModelConfigFromID("0x01").ApiStack, "stored normalized")
	require.Equal(t, "", l.ModelConfigFromID("0x02").ApiStack, "whitespace-only reads as unset")
}

func TestInitLegacyMapNormalizesApiStack(t *testing.T) {
	l := newLoaderFromContent(t, `{"0x01":{"modelName":"m","apiType":"claudeai","apiStack":" ANTHROPIC ","apiUrl":"http://h/v1"}}`)
	require.NoError(t, l.Init())
	require.Equal(t, "anthropic", l.ModelConfigFromID("0x01").ApiStack)
}

func TestInitLegacyMapAcceptsApiStack(t *testing.T) {
	l := newLoaderFromContent(t, `{"0x01":{"modelName":"qwen3-32b","apiType":"openai","apiStack":"sglang","apiUrl":"http://h/v1"}}`)
	require.NoError(t, l.Init())
	require.Equal(t, "sglang", l.ModelConfigFromID("0x01").ApiStack)
}

func TestInitV2KeepsValidCapabilitiesAndDropsInvalidOnes(t *testing.T) {
	l := newLoaderFromContent(t, `{"models":[
		{"modelId":"0x01","modelName":"ok","apiType":"openai","apiStack":"vllm","apiUrl":"http://h/v1","capabilities":{"context":32768,"maxOutput":4096,"modalities":{"input":["text","image"]},"tools":true,"structured":["json_schema"],"webSearch":false,"embeddings":false}},
		{"modelId":"0x02","modelName":"zero","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"context":0}},
		{"modelId":"0x03","modelName":"unknownkey","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"context":4096,"reasoning":true}},
		{"modelId":"0x04","modelName":"badtype","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"tools":"yes"}},
		{"modelId":"0x05","modelName":"badvocab","apiType":"openai","apiStack":"ollama","apiUrl":"http://h/v1","capabilities":{"modalities":{"input":["vision"]}}},
		{"modelId":"0x06","modelName":"none","apiType":"openai","apiUrl":"http://h/v1"},
		{"modelId":"0x07","modelName":"emptyblock","apiType":"openai","apiStack":"vllm","apiUrl":"http://h/v1","capabilities":{}}]}`)
	require.NoError(t, l.Init(), "an invalid capabilities block never fails the load")
	ids, _ := l.GetAll()
	require.Len(t, ids, 7, "every model is stored; only the bad capabilities are dropped")

	ok := l.ModelConfigFromID("0x01")
	require.NotNil(t, ok.Capabilities)
	require.Equal(t, int64(32768), *ok.Capabilities.Context)
	require.Equal(t, int64(4096), *ok.Capabilities.MaxOutput)
	require.Equal(t, []string{"text", "image"}, ok.Capabilities.Modalities.Input)
	require.True(t, *ok.Capabilities.Tools)
	require.Equal(t, []string{"json_schema"}, ok.Capabilities.Structured)
	require.False(t, *ok.Capabilities.WebSearch, "an explicit false is kept")
	require.False(t, *ok.Capabilities.Embeddings)
	require.Equal(t, "vllm", ok.ApiStack, "apiStack unaffected")

	for _, id := range []string{"0x02", "0x03", "0x04", "0x05"} {
		cfg := l.ModelConfigFromID(id)
		require.Nil(t, cfg.Capabilities, "%s: invalid block cleared, model kept", id)
		require.NotEqual(t, "", cfg.ModelName, id)
	}
	require.Equal(t, "ollama", l.ModelConfigFromID("0x05").ApiStack, "a bad capabilities block does not cost the model its apiStack")
	require.Nil(t, l.ModelConfigFromID("0x06").Capabilities)
	require.Nil(t, l.ModelConfigFromID("0x07").Capabilities, "{} declares nothing and is stored as absent")
	require.Equal(t, "vllm", l.ModelConfigFromID("0x07").ApiStack)
}

func TestInitLegacyMapValidatesCapabilities(t *testing.T) {
	l := newLoaderFromContent(t, `{
		"0x01":{"modelName":"ok","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"context":8192,"tools":false}},
		"0x02":{"modelName":"bad","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"structured":["xml"]}}}`)
	require.NoError(t, l.Init())
	ids, _ := l.GetAll()
	require.Len(t, ids, 2)
	require.Equal(t, int64(8192), *l.ModelConfigFromID("0x01").Capabilities.Context)
	require.False(t, *l.ModelConfigFromID("0x01").Capabilities.Tools)
	require.Nil(t, l.ModelConfigFromID("0x02").Capabilities)
	require.Equal(t, "bad", l.ModelConfigFromID("0x02").ModelName)
}

func TestReloadRevalidatesCapabilities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models-config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"models":[{"modelId":"0x01","modelName":"m","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"context":4096}}]}`), 0o644))
	l := NewModelConfigLoader(path, "", noopValidator{}, fakeChain{}, fakeConn{}, lib.NewTestLogger())
	require.NoError(t, l.Init())
	require.Equal(t, int64(4096), *l.ModelConfigFromID("0x01").Capabilities.Context)

	require.NoError(t, os.WriteFile(path, []byte(`{"models":[{"modelId":"0x01","modelName":"m","apiType":"openai","apiUrl":"http://h/v1","capabilities":{"context":-1}}]}`), 0o644))
	_, _, err := l.Reload()
	require.NoError(t, err)
	require.Nil(t, l.ModelConfigFromID("0x01").Capabilities, "the edited, now invalid block is dropped on reload; the model stays")
}
