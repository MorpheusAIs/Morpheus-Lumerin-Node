package nearai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"

	sdk "github.com/nearai/inference-sdk/go"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
)

// catalogEntryLimit bounds NEAR's answer about one model.
const catalogEntryLimit = 1 << 20

// Catalog reads NEAR's public catalog of models for the provider's health
// check. It asks NEAR directly and sends no API key.
type Catalog struct {
	log    lib.ILogger
	client *http.Client // a field so that tests can stand in for NEAR
}

func NewCatalog(log lib.ILogger) *Catalog {
	return &Catalog{log: log, client: directClient()}
}

// catalogEntry is what the check reads of NEAR's answer about one model.
type catalogEntry struct {
	ModelID  string `json:"modelId"`
	Metadata struct {
		ProviderType         string `json:"providerType"`
		AttestationSupported bool   `json:"attestationSupported"`
	} `json:"metadata"`
}

// TeeAttested reports whether NEAR serves a model in its own TEE. The rule is
// the one of the SDK's client, which asks for the reports of a model only then.
// The name must also be NEAR's own id of the model: for an alias NEAR answers
// here with the model that the alias stands for, but it refuses the alias when
// a consumer asks for the model's reports.
func (c *Catalog) TeeAttested(ctx context.Context, model string) (bool, error) {
	entry, err := retryOnce(ctx, func() (catalogEntry, error) {
		return c.fetch(ctx, model)
	})
	if err != nil {
		return false, gatewayError("model catalog", err)
	}
	if entry.ModelID != model {
		c.log.Warnf("modelName %q is an alias of %q at NEAR, and consumers cannot verify an alias: set modelName to %q", model, entry.ModelID, entry.ModelID)
		return false, nil
	}
	return entry.Metadata.ProviderType == "vllm" && entry.Metadata.AttestationSupported, nil
}

// fetch reads NEAR's answer about one model. It fails as the SDK does for the
// same request, so retryOnce and gatewayError read its errors.
func (c *Catalog) fetch(ctx context.Context, model string) (catalogEntry, error) {
	var entry catalogEntry
	if model == "" || model == "." || model == ".." {
		return entry, &sdk.Error{Code: "api.invalid_input"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nearrelay.BaseURL+"/model/"+url.PathEscape(model), nil)
	if err != nil {
		return entry, err
	}
	res, err := c.client.Do(req)
	if err != nil {
		return entry, &sdk.Error{Code: "api.transport_failed", Retryable: true, Cause: err}
	}
	defer res.Body.Close()
	if status := res.StatusCode; status < 200 || status >= 300 {
		return entry, &sdk.Error{
			Code:      "api.http_status",
			Details:   map[string]any{"status": status},
			Retryable: status == 408 || status == 425 || status == 429 || status >= 500,
		}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, catalogEntryLimit)).Decode(&entry); err != nil || entry.ModelID == "" {
		return entry, &sdk.Error{Code: "api.invalid_response", Cause: err}
	}
	return entry, nil
}
