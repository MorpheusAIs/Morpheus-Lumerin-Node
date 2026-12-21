package nearai

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

// A TEE model counts only under NEAR's own id. NEAR answers for an alias with
// the model that it stands for, but consumers cannot verify the alias.
func TestCatalogTeeAttested(t *testing.T) {
	answers := map[string]string{
		"/v1/model/near/tee":   `{"modelId":"near/tee","metadata":{"providerType":"vllm","attestationSupported":true}}`,
		"/v1/model/near/alias": `{"modelId":"near/tee","metadata":{"providerType":"vllm","attestationSupported":true}}`,
		"/v1/model/vendor/llm": `{"modelId":"vendor/llm","metadata":{"providerType":"external","attestationSupported":false}}`,
	}
	catalog := &Catalog{log: &lib.LoggerMock{}, client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answers[r.URL.Path]))}, nil
	})}}

	for model, attested := range map[string]bool{"near/tee": true, "near/alias": false, "vendor/llm": false} {
		got, err := catalog.TeeAttested(context.Background(), model)
		require.NoError(t, err, model)
		require.Equal(t, attested, got, model)
	}
}
