package nearai

import (
	"context"
	"io"
	"testing"

	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

// NEAR reports usage on every chunk, and both nodes take the first chunk with
// usage for the last one. So usage goes from every chunk that carries choices
// and stays on the usage-only chunk; the rest of a chunk and the end of the
// stream are kept. The receipt covers the stream as it came.
func TestStreamResponse(t *testing.T) {
	const (
		chunk  = `data: {"choices":[{"delta":{"content":"say [DONE]"}}],"id":"c1"`
		usage  = `data: {"choices":[],"id":"c1","usage":{"total_tokens":9}}` + "\n\n"
		done   = "data: [DONE]\n\n"
		stream = chunk + `,"usage":{"total_tokens":3}}` + "\n\n" + usage + done
		want   = chunk + "}\n\n" + usage + done
	)
	c, upstream, _ := receiptClient(contentTypeEventStream, stream, func(request, response []byte) (sdk.CompletionSignature, error) {
		return signReceipt("provider_tee", testModelKey, request, response), nil
	})
	resp, settle, err := post(c, testSession, upstream, chatBody(`"messages":[],"stream":true`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(resp.Body)
	if reply := settle(context.Background()); string(out) != want || err != nil || reply.Receipt != "verified" {
		t.Errorf("the adapter reads %q, %v, receipt %q; want %q, verified", out, err, reply.Receipt, want)
	}
}
