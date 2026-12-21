package proxyapi

import (
	"bytes"
	"context"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/aiengine"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/blockchainapi/structs"
	gcs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/chatstorage/genericchatstorage"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearai"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	msgs "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/proxyapi/morrpcmessage"
	sessionrepo "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/repositories/session"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/storages"
	"github.com/ethereum/go-ethereum/common"
	"github.com/sashabaranov/go-openai"
	"github.com/stretchr/testify/require"
)

// fakeNear stands in for the NEAR client: every verification passes, a chat is
// sent as it is, and its receipt is wrong.
type fakeNear struct{}

func (fakeNear) Prepare(context.Context, string, nearrelay.Routes) error { return nil }

func (fakeNear) Chat(_ common.Hash, _ string, r nearrelay.Routes) (*http.Client, func(context.Context) nearrelay.Reply) {
	send := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		outer, _ := http.NewRequest(http.MethodPost, nearrelay.OHTTPURL, req.Body)
		return r.InSession.RoundTrip(outer)
	})
	return &http.Client{Transport: send}, func(context.Context) nearrelay.Reply {
		return nearrelay.Reply{ID: "1", Receipt: nearrelay.ReceiptFailed}
	}
}

// newNearHarness is a provider that relays a model to a NEAR that answers every
// request with the same completion.
func newNearHarness(t *testing.T) *videoHarness {
	h := newVideoHarness(t, videoHarnessOpts{apiType: aiengine.API_TYPE_NEAR_RELAY})
	h.c.relayClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		answer := `{"object":"chat.completion","choices":[{"message":{"content":"hi"}}]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answer))}, nil
	})
	return h
}

// The answer is sealed for the consumer, so a byte changed, lost or taken for
// complete on the way makes it unreadable or cuts it unnoticed.
func TestRelayEndToEnd(t *testing.T) {
	h := newNearHarness(t)
	sender, _ := newTestSender(t, keyPair{priv: h.userPrKey})
	sender.cnodePnodeTimeout = time.Minute // the body is large for a busy machine
	route := sender.relayRoutes(context.Background(), e2eServe(t, h.c), h.sessionID).InSession
	sealed := bytes.Repeat([]byte{0x00, 0xff, '\n', '"'}, relayFrameSize)

	for _, tc := range []struct {
		name   string
		status int
		end    error
		want   []byte
	}{
		{"whole answer", http.StatusOK, io.EOF, sealed},
		{"outer 429", http.StatusTooManyRequests, io.EOF, []byte{}},
		{"cut answer", http.StatusOK, io.ErrUnexpectedEOF, sealed},
	} {
		h.c.relayClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(io.MultiReader(r.Body, iotest.ErrReader(tc.end)))}, nil
		})
		req, err := http.NewRequest(http.MethodPost, nearrelay.OHTTPURL, bytes.NewReader(sealed))
		require.NoError(t, err, tc.name)
		res, err := route.RoundTrip(req)
		require.NoError(t, err, tc.name)
		got, err := io.ReadAll(res.Body)
		require.Equal(t, tc.end == io.EOF, err == nil, tc.name)
		require.Equal(t, tc.status, res.StatusCode, tc.name)
		require.True(t, bytes.Equal(tc.want, got), tc.name)
	}
}

// Only the provider's signed yes selects the relay, nothing unsigned takes it
// back, and a provider without the mark is not even asked.
func TestRelaySelection(t *testing.T) {
	near, other := newNearHarness(t), newVideoHarness(t, videoHarnessOpts{})
	nearAddr, err := lib.PubKeyHexToAddr(near.providerPub.Hex())
	require.NoError(t, err)
	otherAddr, err := lib.PubKeyHexToAddr(other.providerPub.Hex())
	require.NoError(t, err)

	var asked []string
	observe := func(method string) { asked = append(asked, method) }
	nearURL, otherURL := e2eServe(t, near.c, observe), e2eServe(t, other.c, observe)
	describe := []string{"network.relay.describe"}
	_, ss := newTestSender(t, newKeyPair(t))

	// In this order: the signed yes leaves a record, which the last row finds.
	for _, tc := range []struct {
		name     string
		provider common.Address
		url      string
		client   nearrelay.Client
		marked   bool
		relayed  bool
		refused  error
		asked    []string
	}{
		{"no client", nearAddr, nearURL, nil, true, false, nil, nil},
		{"not marked", nearAddr, nearURL, fakeNear{}, false, false, nil, nil},
		{"marked, signed no", otherAddr, otherURL, fakeNear{}, true, false, nil, describe},
		{"marked, signed by another", nearAddr, otherURL, fakeNear{}, true, false, ErrRelayDescribe, describe},
		{"marked, signed yes", nearAddr, nearURL, fakeNear{}, true, true, nil, describe},
		{"relayed before, now without the mark", nearAddr, otherURL, fakeNear{}, false, false, ErrRelayDescribe, describe},
	} {
		asked = nil
		sender, _ := newTestSender(t, newKeyPair(t)) // as after a restart
		sender.sessionStorage = ss
		sender.SetNearClient(tc.client)
		relayed, err := sender.PrepareRelay(context.Background(), tc.url, tc.provider, near.modelID, tc.marked)
		require.ErrorIs(t, err, tc.refused, tc.name)
		require.Equal(t, tc.relayed, relayed, tc.name)
		require.Equal(t, tc.asked, asked, tc.name)
	}
}

// The second step of an open by hand knows only the approval, so the first one has
// to note how it got it. Nothing changes for a model that is not relayed. But an
// approval can be one for a relayed session that someone has held back, so for a
// model that was relayed before only the provider's signed word counts.
func TestManualOpen(t *testing.T) {
	handshake := []string{"network.capabilities", "session.request"}
	for _, tc := range []struct {
		name     string
		apiType  string
		client   nearrelay.Client
		before   bool // relayed before
		heldBack bool // the ordinary request gets an approval that someone held back
		opened   bool
		teeMode  string
		sent     []string
	}{
		{"not relayed", aiengine.API_TYPE_OPENAI, fakeNear{}, false, false, true, sessionrepo.TeeModeNone, handshake},
		{"not relayed any more", aiengine.API_TYPE_OPENAI, fakeNear{}, true, false, true, sessionrepo.TeeModeNone, append(handshake, "network.relay.describe")},
		{"relayed", aiengine.API_TYPE_NEAR_RELAY, fakeNear{}, false, false, true, nearrelay.Scheme, append(append(handshake, "network.relay.describe"), handshake...)},
		{"relayed, an approval held back", aiengine.API_TYPE_NEAR_RELAY, fakeNear{}, true, true, true, nearrelay.Scheme, append(append(handshake, "network.relay.describe"), handshake...)},
		{"relayed, no client", aiengine.API_TYPE_NEAR_RELAY, nil, false, false, false, "", handshake},
	} {
		chain := &videoTestChainSessions{bid: &structs.Bid{ModelAgentId: common.HexToHash(videoTestModelID)}}
		h := newVideoHarness(t, videoHarnessOpts{apiType: tc.apiType, chain: chain})
		provider, err := lib.PubKeyHexToAddr(h.providerPub.Hex())
		require.NoError(t, err)
		chain.bid.Provider = provider

		var sent []string
		url := serve(t, func(ctx context.Context, msg msgs.RPCMessage, send SendResponse) error {
			sent = append(sent, msg.Method)
			if tc.heldBack && msg.Method == "session.request" && !strings.Contains(string(msg.Params), nearrelay.Scheme) {
				res, err := msgs.NewMorRpc().InitiateSessionResponse(h.providerPub, h.userAddr, common.Hash{1}, h.receiver.privateKeyHex, msg.ID, big.NewInt(1))
				require.NoError(t, err)
				return send(res)
			}
			return h.c.Handle(ctx, msg, lib.NewTestLogger(), send)
		})
		sender, ss := newTestSender(t, keyPair{priv: h.userPrKey})
		sender.SetSessionService(chain)
		sender.SetNearClient(tc.client)
		if tc.before {
			require.NoError(t, ss.AddRelayRecord(provider.Hex(), h.modelID.Hex()))
		}

		res, err := sender.InitiateManualSession(context.Background(), h.userAddr, provider, big.NewInt(1), common.Hash{1}, url)
		require.Equal(t, tc.opened, err == nil, tc.name)
		require.Equal(t, tc.sent, sent, tc.name)
		if tc.opened {
			require.Equal(t, tc.teeMode, sender.ApprovalTeeMode(res.Approval), tc.name)
		}
	}
}

// The contract's openSession takes any approval of the bid, whoever it names. So
// someone on the way could hand over one that he got for himself, and this node
// would not see that the provider wants a relayed session.
func TestApprovalOfAnotherIsRefused(t *testing.T) {
	consumer, provider, other, bid := newKeyPair(t), newKeyPair(t), newKeyPair(t), common.Hash{1}
	for _, tc := range []struct {
		name  string
		user  common.Address
		bid   common.Hash
		taken bool
	}{
		{"own", consumer.addr, bid, true},
		{"another user", other.addr, bid, false},
		{"another bid", consumer.addr, common.Hash{2}, false},
	} {
		url := serve(t, func(_ context.Context, msg msgs.RPCMessage, send SendResponse) error {
			res, err := msgs.NewMorRpc().InitiateSessionResponse(provider.pub, tc.user, tc.bid, provider.priv, msg.ID, big.NewInt(1))
			require.NoError(t, err)
			return send(res)
		})
		sender, _ := newTestSender(t, consumer)
		_, err := sender.InitiateSession(context.Background(), consumer.addr, provider.addr, big.NewInt(1), bid, url, "")
		require.Equal(t, tc.taken, err == nil, tc.name)
	}
}

// A session opened through the relay has no other way out, and a wrong receipt
// closes that one too, also after a restart.
func TestRelayedSessionSendsOnlyRelay(t *testing.T) {
	h := newNearHarness(t)
	var sent []string
	url := e2eServe(t, h.c, func(method string) { sent = append(sent, method) })
	sender, ss := newTestSender(t, keyPair{priv: h.userPrKey})
	sender.SetNearClient(fakeNear{})
	onChain, err := h.ss.GetSession(h.sessionID.Hex())
	require.NoError(t, err)
	require.NoError(t, ss.AddUser(&storages.User{Addr: onChain.ProviderAddr, PubKey: h.providerPub.Hex(), Url: url}))

	ctx := context.Background()
	opened := *onChain
	opened.TeeMode = nearrelay.Scheme
	ignore := func(context.Context, gcs.Chunk, *gcs.AiEngineErrorResponse) error { return nil }
	prompt := func() error {
		_, err := sender.SendPromptV2(ctx, h.sessionID, &gcs.OpenAICompletionRequestExtra{}, ignore)
		return err
	}
	for _, tc := range []struct {
		name    string
		before  func() error
		send    func() error
		refused error
		sent    []string
	}{
		{"embeddings, after a restart", func() error {
			require.NoError(t, ss.AddSession(&opened))
			return ss.RestoreSession(onChain)
		}, func() error {
			_, err := sender.SendEmbeddings(ctx, h.sessionID, &gcs.EmbeddingsRequest{}, ignore)
			return err
		}, ErrRelayChatOnly, nil},
		{"agent tools", func() error { return nil }, func() error {
			_, err := sender.GetAgentTools(ctx, h.sessionID)
			return err
		}, ErrRelayChatOnly, nil},
		{"prompt, opened by hand in the ordinary way but relayed before", func() error {
			ordinary := *onChain
			ordinary.TeeMode = sessionrepo.TeeModeNone
			require.NoError(t, ss.AddSession(&ordinary))
			return ss.AddRelayRecord(onChain.ProviderAddr, onChain.ModelID)
		}, prompt, ErrProvider, []string{"network.capabilities", "session.prompt"}},
		{"prompt, mode unknown but relayed before", func() error {
			return ss.AddSession(onChain)
		}, prompt, nil, []string{"network.relay.describe", "session.relay"}},
		{"prompt after its wrong receipt", func() error { return nil }, prompt, ErrReceiptFailed, nil},
		{"the same after a restart", func() error { return ss.RestoreSession(onChain) }, prompt, ErrReceiptFailed, nil},
	} {
		require.NoError(t, tc.before(), tc.name)
		sent = nil
		require.ErrorIs(t, tc.send(), tc.refused, tc.name)
		require.Equal(t, tc.sent, sent, tc.name)
	}
	tee, err := sender.SessionTee(ctx, h.sessionID)
	require.NoError(t, err)
	require.Equal(t, nearrelay.Scheme, tee.TeeMode, "its stored mode is empty")
}

// Against real NEAR, Intel and NVIDIA, through a provider on this machine: the
// gateway is attested directly, the model through the relay. Run it before every
// release.
func TestNearRelayLive(t *testing.T) {
	if os.Getenv("NEAR_TEE_INTEGRATION_TEST") != "1" {
		t.Skip("set NEAR_TEE_INTEGRATION_TEST=1, and NEAR_API_KEY for the chat part")
	}
	apiKey := os.Getenv("NEAR_API_KEY")
	h := newVideoHarness(t, videoHarnessOpts{apiType: aiengine.API_TYPE_NEAR_RELAY, modelName: "z-ai/glm-5.3-flash", apiKey: apiKey})
	url := e2eServe(t, h.c)
	sender, ss := newTestSender(t, keyPair{priv: h.userPrKey})
	sender.cnodePnodeTimeout = 6 * time.Minute // what a node waits by default; NEAR can be slow
	sender.SetNearClient(nearai.NewClient(lib.NewTestLogger()))
	session, err := h.ss.GetSession(h.sessionID.Hex())
	require.NoError(t, err)

	ctx := context.Background()
	relayed, err := sender.PrepareRelay(ctx, url, common.HexToAddress(session.ProviderAddr), h.modelID, true)
	require.NoError(t, err)
	require.True(t, relayed)

	if apiKey == "" {
		t.Skip("NEAR is verified; set NEAR_API_KEY for the chat part")
	}
	require.NoError(t, ss.AddUser(&storages.User{Addr: session.ProviderAddr, PubKey: h.providerPub.Hex(), Url: url}))
	require.NoError(t, ss.AddSession(session))
	for _, stream := range []bool{true, false} {
		prompt := &gcs.OpenAICompletionRequestExtra{ChatCompletionRequest: openai.ChatCompletionRequest{
			Stream:   stream,
			Messages: []openai.ChatCompletionMessage{{Role: "user", Content: "Reply with the word ready."}},
		}}
		var reply strings.Builder
		_, err := sender.SendPromptV2(ctx, h.sessionID, prompt, func(_ context.Context, chunk gcs.Chunk, engineErr *gcs.AiEngineErrorResponse) error {
			require.Nil(t, engineErr)
			reply.WriteString(chunk.String())
			return nil
		})
		require.NoError(t, err)
		require.Contains(t, strings.ToLower(reply.String()), "ready")

		// Held until the receipt is checked.
		require.NoError(t, sender.sessionSema.Acquire(ctx, h.sessionID))
		sender.sessionSema.Release(h.sessionID)
		tee, err := sender.SessionTee(ctx, h.sessionID)
		require.NoError(t, err)
		require.Equal(t, nearrelay.ReceiptVerified, tee.LastReply.Receipt)
	}
}
