package proxyapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/aiengine"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/blockchainapi/structs"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	m "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/system"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A NEAR model has no path on which this node would read content, whatever the
// consumer's version, and the model's key goes out only for the session's user.
// The node signs that it serves a model in the ordinary way only if it does.
func TestRelayOnlyModel(t *testing.T) {
	h := newVideoHarness(t, videoHarnessOpts{
		apiType: aiengine.API_TYPE_NEAR_RELAY,
		chain:   &videoTestChainSessions{bid: &structs.Bid{ModelAgentId: common.HexToHash(videoTestModelID)}},
	})
	var sent []string
	h.c.relayClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.URL.String()+" "+r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("sealed"))}, nil
	})
	built := func(msg *m.RPCMessage, err error) *m.RPCMessage {
		require.NoError(t, err)
		return msg
	}

	res, err := h.handle(t, built(h.rpc.PingRequest("r", h.userPrKey, lib.HexString{1})))
	require.NoError(t, err)
	var pong m.PongRes
	require.NoError(t, json.Unmarshal(*res.Result, &pong))
	require.Len(t, pong.Models, 1)
	require.Equal(t, system.ModelHealthStatusTeeUnverified, pong.Models[0].Status)
	require.Equal(t, system.ModelHealthStatusSkipped, pong.Models[0].RelayStatus)

	sealed := []byte("sealed")
	for _, tc := range []struct {
		name    string
		msg     *m.RPCMessage
		refused string
		sent    []string
	}{
		{"session.request without relay", built(h.rpc.InitiateSessionRequest(h.userAddr, h.userAddr, big.NewInt(1), h.modelID, h.userPrKey, "r", false, "")), ErrNearRelayOnly.Error(), nil},
		{"network.relay.describe of a model it does not serve", built(h.rpc.RelayDescribeRequest("r", lib.HexString{1}, common.Hash{9})), ErrModelNotServed.Error(), nil},
		{"session.prompt", built(h.rpc.SessionPromptRequest(h.sessionID, secretPrompt, h.providerPub, h.userPrKey, "r", true)), ErrNearRelayOnly.Error(), nil},
		{"session.relay signed by another", built(h.rpc.SessionRelayRequest(h.sessionID, sealed, newKeyPair(t).priv, "r")), "invalid signature", nil},
		{"network.relay", built(h.rpc.RelayRequest("r", sealed)), "", []string{nearrelay.OHTTPURL + " "}},
		{"session.relay", built(h.rpc.SessionRelayRequest(h.sessionID, sealed, h.userPrKey, "r")), "", []string{nearrelay.OHTTPURL + " Bearer " + videoTestVendorKey}},
	} {
		sent = nil
		err := h.c.Handle(context.Background(), *tc.msg, &lib.LoggerMock{}, func(*m.RpcResponse) error { return nil })
		if tc.refused == "" {
			require.NoError(t, err, tc.name)
		} else {
			require.EqualError(t, err, tc.refused, tc.name)
		}
		require.Equal(t, tc.sent, sent, tc.name)
	}
}

// The on-chain TPS is averaged over the samples, and is 0 without any. So every
// completion must be one, with a speed that fits it, and a receipt must not.
func TestRelayStats(t *testing.T) {
	type chunk struct {
		atMs, length int
	}
	start := time.Unix(1000, 0)
	for _, tc := range []struct {
		name      string
		chunks    []chunk
		endMs     int
		tps, ttft int
		ok        bool
	}{
		{"streamed", []chunk{{400, 20}, {400, 128}, {1500, 129}, {2000, 300}, {3500, 5000}, {3600, 30}}, 4000, 750, 1500, true},
		{"streamed in under a second", []chunk{{400, 20}, {500, 1200}, {700, 1200}, {900, 400}}, 950, 3000, 500, true},
		{"one word in one piece", []chunk{{400, 200}, {400, 1385}}, 950, 35000, 400, true},
		{"long answer in one piece", []chunk{{400, 20}, {3000, 16000}, {3500, 16000}, {3999, 16000}}, 5000, 1167400, 3000, true},
		{"receipt", []chunk{{400, 20}, {400, 900}}, 5000, 0, 0, false},
	} {
		meter := newRelayMeter(start)
		add := func(atMs int, wire []byte) {
			for i := range wire { // lengths are split between reads
				meter.add(wire[i:i+1], start.Add(time.Duration(atMs)*time.Millisecond))
			}
		}
		add(0, make([]byte, ohttpNonceSize))
		for _, c := range tc.chunks {
			add(c.atMs, append(binary.BigEndian.AppendUint16(nil, 0x4000|uint16(c.length)), make([]byte, c.length)...))
		}
		// The final chunk has the length 0 and runs to the end.
		add(tc.endMs, append([]byte{0}, []byte(strings.Repeat("\x7f", 200))...))

		tps, ttft, ok := meter.sample(start.Add(time.Duration(tc.endMs) * time.Millisecond))
		require.Equal(t, []any{tc.tps, tc.ttft, tc.ok}, []any{tps, ttft, ok}, tc.name)
	}
}
