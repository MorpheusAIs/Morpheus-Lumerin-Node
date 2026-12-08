package nearai

import (
	"context"
	"os"
	"testing"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

// TestLiveSession verifies a model of NEAR's TEE fleet over the real network:
// the Gateway, Intel and NVIDIA are all contacted. It needs no API key.
//
//	NEAR_TEE_INTEGRATION_TEST=1 go test ./internal/nearai -run TestLiveSession -v
//
// NEAR_TEE_TEST_MODEL names another fleet model than the default.
func TestLiveSession(t *testing.T) {
	if os.Getenv("NEAR_TEE_INTEGRATION_TEST") != "1" {
		t.Skip("set NEAR_TEE_INTEGRATION_TEST=1 to verify a NEAR fleet model over the network")
	}
	model := os.Getenv("NEAR_TEE_TEST_MODEL")
	if model == "" {
		model = testUpstreamModel
	}

	v := NewVerifier(Options{
		Log: lib.NewTestLogger(),
		Models: func(string) (ModelInfo, bool) {
			return ModelInfo{UpstreamModel: model, APIURL: ChatCompletionsURL}, true
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), attestationTimeout)
	defer cancel()

	if err := v.ReattestBackend(ctx, testModelID, ChatCompletionsURL); err != nil {
		t.Fatalf("attestation of %s failed: %s", model, err)
	}
	status := v.GetStatus(testModelID)
	if status == nil || status.Status != attestation.StatusPassed {
		t.Fatalf("status of %s is %+v, want passed", model, status)
	}
	t.Logf("verified %s: %v", model, status.Details)
}
