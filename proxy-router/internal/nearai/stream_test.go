package nearai

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	sdk "github.com/nearai/inference-sdk/go"
)

// What the adapter reads of a streamed completion, and whether its receipt is
// checked:
//   - NEAR reports usage on every chunk, and both nodes take the first chunk
//     with usage for the last one, so usage goes from every chunk that carries
//     choices and stays on the usage-only chunk; the rest of a chunk is kept.
//   - An event with empty data, such as a keep-alive, is passed over.
//   - A stream the Gateway ended with an error event is passed on as it came,
//     but its receipt is counted as missing, never checked, so the model is
//     not failed over bytes the model never signed.
//   - An event, or a tail after [DONE], larger than the SDK may hold ends the
//     stream with an error before the SDK holds it, and the receipt is
//     counted as missing too.
func TestStreamResponse(t *testing.T) {
	chunk := func(choices string, usage string) string {
		return `data: {"id":"c1","object":"chat.completion.chunk","choices":[` + choices + `],"usage":{"total_tokens":` + usage + `}}` + "\n\n"
	}
	first := chunk(`{"index":0,"delta":{"role":"assistant"}}`, "3")
	usageOnly := chunk("", "9")
	done := "data: [DONE]\n\n"
	request := strings.TrimSuffix(chatBody(testUpstreamModel, "hi"), "}") + `,"stream":true,"stream_options":{"include_usage":true}}`

	cases := []struct {
		name    string
		stream  string
		keys    []string // the top-level keys of each chunk the adapter reads
		readErr error
		receipt string
	}{
		{"usage on every chunk", first + usageOnly + done, []string{"choices,id,object", "choices,id,object,usage"}, nil, "verified"},
		{"empty data event", first + "data:\n\n" + usageOnly + done, []string{"choices,id,object", "choices,id,object,usage"}, nil, "verified"},
		{"error event", first + "event: error\ndata: {\"error\":{\"message\":\"upstream timeout\"}}\n\n", []string{"choices,id,object", "error"}, nil, "missing"},
		{"oversized tail after [DONE]", first + usageOnly + done + strings.Repeat("x", maxStreamTail+1), []string{"choices,id,object", "choices,id,object,usage"}, errStreamWire, "missing"},
	}
	for _, c := range cases {
		v, _ := receiptVerifier(contentTypeEventStream, c.stream, func(request, response []byte) (sdk.CompletionSignature, error) {
			return signReceipt("provider_tee", testModelKey, request, response), nil
		})

		resp, err := post(t, v, request)
		if err != nil {
			t.Fatal(err)
		}
		out, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()

		var keys []string
		for _, line := range strings.Split(string(out), "\n") {
			payload, isData := strings.CutPrefix(line, "data:")
			if payload = strings.TrimPrefix(payload, " "); !isData || payload == streamDone {
				continue
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(payload), &fields); err != nil {
				t.Fatalf("%s: the adapter is given a data line that is not JSON: %q", c.name, line)
			}
			keys = append(keys, strings.Join(slices.Sorted(maps.Keys(fields)), ","))
		}
		if receipt := receiptOutcome(v); !slices.Equal(keys, c.keys) || !errors.Is(readErr, c.readErr) || receipt != c.receipt {
			t.Errorf("%s: chunks %v, read error %v, receipt %s; want %v, %v, %s", c.name, keys, readErr, receipt, c.keys, c.readErr, c.receipt)
		}
	}

	// The event cap is read below the SDK: through the round trip, the SDK and
	// the capture would hold the event up to the cap first. The tail row above
	// shows that the same error counts the receipt as missing.
	event := io.MultiReader(strings.NewReader(first+"data: "), io.LimitReader(endless('x'), maxStreamWire))
	if _, err := io.Copy(io.Discard, &wireLimit{src: io.NopCloser(event)}); !errors.Is(err, errStreamWire) {
		t.Errorf("oversized event: read error %v; want %v", err, errStreamWire)
	}
}

// endless is a stream of one byte without end, so a long one costs no memory.
type endless byte

func (b endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}
