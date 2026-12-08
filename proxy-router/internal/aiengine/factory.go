package aiengine

import (
	"net/http"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

// ApiAdapterFactory creates the appropriate AI engine adapter for the given API type.
// httpClient is optional; when non-nil it overrides the default http.Client used by
// adapters that support it (see adapterUsesHTTPClient). Pass nil for default behavior.
func ApiAdapterFactory(apiType string, modelName string, url string, apikey string, parameters ModelParameters, llmTimeout time.Duration, log lib.ILogger, httpClient *http.Client) (AIEngineStream, bool) {
	switch apiType {
	case API_TYPE_OPENAI:
		return NewOpenAIEngine(modelName, url, apikey, llmTimeout, log, httpClient), true
	case API_TYPE_PRODIA_SD:
		return NewProdiaSDEngine(modelName, url, apikey, log), true
	case API_TYPE_PRODIA_SDXL:
		return NewProdiaSDXLEngine(modelName, url, apikey, log), true
	case API_TYPE_PRODIA_V2:
		return NewProdiaV2Engine(modelName, url, apikey, log), true
	case API_TYPE_HYPERBOLIC_SD:
		return NewHyperbolicSDEngine(modelName, url, apikey, parameters, log), true
	case API_TYPE_CLAUDEAI:
		return NewClaudeAIEngine(modelName, url, apikey, llmTimeout, log, httpClient), true
	case API_TYPE_DECISIONS:
		return NewDecisionsEngine(modelName, url, apikey, llmTimeout, log, httpClient), true
	case API_TYPE_RENDERFUL:
		// Video adapters answer the streaming methods with ErrVideoNotSupported;
		// jobs go through NewVideoJobEngine.
		return NewRenderfulEngine(modelName, url, apikey, log, httpClient), true
	case API_TYPE_BYTEPLUS_VIDEO:
		return NewBytePlusVideoEngine(modelName, url, apikey, log, httpClient), true
	}
	return nil, false
}

// adapterUsesHTTPClient reports whether the adapter ApiAdapterFactory builds
// for apiType sends every request through the httpClient it was given. The
// other adapters call http.DefaultClient, so a backend that may only be
// reached through its own client must not be served by them. An API type
// missing here is refused for such a backend, which is the safe way to be wrong.
func adapterUsesHTTPClient(apiType string) bool {
	switch apiType {
	case API_TYPE_OPENAI, API_TYPE_CLAUDEAI, API_TYPE_DECISIONS, API_TYPE_RENDERFUL, API_TYPE_BYTEPLUS_VIDEO:
		return true
	}
	return false
}
