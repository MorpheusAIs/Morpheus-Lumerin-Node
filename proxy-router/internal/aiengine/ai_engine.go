package aiengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/config"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/ethereum/go-ethereum/common"
	mcpClient "github.com/mark3labs/mcp-go/client"
	mcp "github.com/mark3labs/mcp-go/mcp"
)

type AiEngine struct {
	modelsConfigLoader *config.ModelConfigLoader
	agentsConfigLoader *config.AgentConfigLoader
	service            ProxyService
	storage            gcs.ChatStorageInterface
	llmTimeout         time.Duration
	log                lib.ILogger
	backendClients     BackendHTTPClientProvider
}

// BackendHTTPClientProvider decides which HTTP client a local model's adapter
// reaches its backend with. It returns nil, nil for a backend that has no
// client of its own, and an error for a backend that must not be called.
type BackendHTTPClientProvider interface {
	BackendHTTPClient(modelID string, apiURL string) (*http.Client, error)
}

type AgentCallToolParams struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments,omitempty"`
	Meta      *struct {
		ProgressToken mcp.ProgressToken `json:"progressToken,omitempty"`
	} `json:"_meta,omitempty"`
}

var (
	ErrChatCompletion                = errors.New("chat completion error")
	ErrImageGenerationInvalidRequest = errors.New("invalid prodia image generation request")
	ErrImageGenerationRequest        = errors.New("image generation error")
	ErrJobCheckRequest               = errors.New("job status check error")
	ErrJobFailed                     = errors.New("job failed")
)

func NewAiEngine(service ProxyService, storage gcs.ChatStorageInterface, modelsConfigLoader *config.ModelConfigLoader, agentsConfigLoader *config.AgentConfigLoader, llmTimeout time.Duration, log lib.ILogger) *AiEngine {
	return &AiEngine{
		modelsConfigLoader: modelsConfigLoader,
		agentsConfigLoader: agentsConfigLoader,
		service:            service,
		storage:            storage,
		llmTimeout:         llmTimeout,
		log:                log,
	}
}

// SetBackendHTTPClientProvider sets who supplies the HTTP client of a local
// model's adapter. Call it before the engine serves requests. Without a
// provider every adapter keeps its default client.
func (a *AiEngine) SetBackendHTTPClientProvider(p BackendHTTPClientProvider) {
	a.backendClients = p
}

func (a *AiEngine) GetAdapter(ctx context.Context, chatID, modelID, sessionID common.Hash, storeChatContext, forwardChatContext bool) (AIEngineStream, error) {
	var engine AIEngineStream
	if sessionID == (common.Hash{}) {
		// local model
		modelConfig := a.modelsConfigLoader.ModelConfigFromID(modelID.Hex())
		if modelConfig == nil {
			return nil, fmt.Errorf("model not found: %s", modelID.Hex())
		}

		httpClient, err := a.backendHTTPClient(modelID.Hex(), modelConfig)
		if err != nil {
			return nil, err
		}

		var ok bool
		engine, ok = ApiAdapterFactory(modelConfig.ApiType, modelConfig.ModelName, modelConfig.ApiURL, modelConfig.ApiKey, modelConfig.Parameters, a.llmTimeout, a.log, httpClient)
		if !ok {
			return nil, fmt.Errorf("api adapter not found: %s", modelConfig.ApiType)
		}
	} else {
		// remote model
		engine = &RemoteModel{sessionID: sessionID, service: a.service}
	}

	if storeChatContext {
		var actualModelID common.Hash
		// Only recover modelID from the session when we actually have one.
		// `modelID == zero` is the legitimate identifier for the bundled
		// local (tinyllama) model, so we must not treat zero as "missing"
		// when there's no session to look up — that path returns
		// "session not found" and breaks local chats.
		if modelID == (common.Hash{}) && sessionID != (common.Hash{}) {
			recoveredModelID, err := a.service.GetModelIdSession(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			actualModelID = recoveredModelID
		} else {
			actualModelID = modelID
		}
		engine = NewHistory(engine, a.storage, chatID, actualModelID, forwardChatContext, a.log)
	}

	return engine, nil
}

// backendHTTPClient returns the client the model's adapter must be built with,
// nil when the backend has none of its own. It fails closed: a backend whose
// provider refuses it, or whose adapter would not send through the client it
// was given, gets no adapter at all.
func (a *AiEngine) backendHTTPClient(modelID string, modelConfig *config.ModelConfig) (*http.Client, error) {
	if a.backendClients == nil {
		return nil, nil
	}

	httpClient, err := a.backendClients.BackendHTTPClient(modelID, modelConfig.ApiURL)
	if err != nil {
		return nil, fmt.Errorf("backend of model %s cannot be used: %w", modelID, err)
	}
	if httpClient != nil && !adapterUsesHTTPClient(modelConfig.ApiType) {
		return nil, fmt.Errorf("backend of model %s cannot be used with api type %q", modelID, modelConfig.ApiType)
	}
	return httpClient, nil
}

func (a *AiEngine) GetLocalModels() ([]LocalModel, error) {
	models := []LocalModel{}

	IDs, modelsFromConfig := a.modelsConfigLoader.GetAll()
	for i, model := range modelsFromConfig {
		models = append(models, LocalModel{
			Id:             IDs[i].Hex(),
			Name:           model.ModelName,
			Model:          model.ModelName,
			ApiType:        model.ApiType,
			ApiStack:       model.ApiStack,
			ApiUrl:         model.ApiURL,
			Slots:          model.ConcurrentSlots,
			CapacityPolicy: model.CapacityPolicy,
		})
	}

	return models, nil
}

func (a *AiEngine) GetLocalAgents() ([]LocalAgent, error) {
	agents := []LocalAgent{}

	IDs, agentsFromConfig := a.agentsConfigLoader.GetAll()
	for i, agent := range agentsFromConfig {
		agents = append(agents, LocalAgent{
			Id:              IDs[i].Hex(),
			Name:            agent.AgentName,
			Command:         agent.Command,
			Args:            agent.Args,
			ConcurrentSlots: agent.ConcurrentSlots,
			CapacityPolicy:  agent.CapacityPolicy,
		})
	}

	return agents, nil
}

func (a *AiEngine) GetAgentTools(ctx context.Context, sessionID common.Hash, agentID common.Hash) ([]AgentTool, error) {
	tools := []AgentTool{}

	if sessionID != (common.Hash{}) {
		result, err := a.service.GetAgentTools(ctx, sessionID)
		if err != nil {
			return nil, err
		}

		var tools []AgentTool
		err = json.Unmarshal([]byte(result), &tools)
		if err != nil {
			return nil, err
		}
		return tools, nil
	}

	if agentID == (common.Hash{}) {
		return nil, fmt.Errorf("agent ID is required")
	}

	agentConfig := a.agentsConfigLoader.AgentConfigFromID(agentID.Hex())
	if agentConfig == nil {
		return nil, fmt.Errorf("agent not found: %s", agentID.Hex())
	}

	envs := []string{}
	for key, value := range agentConfig.Env {
		envs = append(envs, fmt.Sprintf("%s=%s", key, value))
	}

	mcpStdioClient, err := mcpClient.NewStdioMCPClient(agentConfig.Command, envs, agentConfig.Args...)
	if err != nil {
		return nil, fmt.Errorf("failed to create MCP client: %s", err)
	}

	_, err = mcpStdioClient.Initialize(context.Background(), mcp.InitializeRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize MCP client: %s", err)
	}

	toolsResponse, err := mcpStdioClient.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to list tools: %s", err)
	}

	for _, tool := range toolsResponse.Tools {
		tools = append(tools, AgentTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: ToolInputSchema{
				Type:       tool.InputSchema.Type,
				Properties: tool.InputSchema.Properties,
				Required:   tool.InputSchema.Required,
			},
		})
	}

	mcpStdioClient.Close()

	return tools, nil
}

func (a *AiEngine) CallAgentTool(ctx context.Context, sessionID common.Hash, agentID common.Hash, toolName string, input map[string]interface{}) (interface{}, error) {
	if sessionID != (common.Hash{}) {
		result, err := a.service.CallAgentTool(ctx, sessionID, toolName, input)
		if err != nil {
			return nil, err
		}

		var toolResult *interface{}
		err = json.Unmarshal([]byte(result), &toolResult)
		if err != nil {
			return nil, err
		}
		return toolResult, nil
	}

	if agentID == (common.Hash{}) {
		return nil, fmt.Errorf("agent ID is required")
	}

	agentConfig := a.agentsConfigLoader.AgentConfigFromID(agentID.Hex())
	if agentConfig == nil {
		return nil, fmt.Errorf("agent not found: %s", agentID.Hex())
	}

	envs := []string{}
	for key, value := range agentConfig.Env {
		envs = append(envs, fmt.Sprintf("%s=%s", key, value))
	}

	mcpStdioClient, err := mcpClient.NewStdioMCPClient(agentConfig.Command, envs, agentConfig.Args...)
	if err != nil {
		return nil, fmt.Errorf("failed to create MCP client: %s", err)
	}

	_, err = mcpStdioClient.Initialize(context.Background(), mcp.InitializeRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize MCP client: %s", err)
	}

	callToolParams := AgentCallToolParams{
		Name:      toolName,
		Arguments: input,
		Meta:      nil,
	}
	callToolResponse, err := mcpStdioClient.CallTool(context.Background(), mcp.CallToolRequest{
		Params: callToolParams,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to call tool: %s", err)
	}

	mcpStdioClient.Close()

	return callToolResponse, nil
}
