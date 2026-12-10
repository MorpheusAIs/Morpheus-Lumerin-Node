package nearai

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearrelay"
	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

const testUpstreamModel = "z-ai/glm-5.3-flash"

var (
	testSession = common.HexToHash("0x01")
	// testModelKey is the key every offline verification selects: requests are
	// encrypted to it and only its receipts count.
	testModelKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func signerOf(key ed25519.PrivateKey) sdk.SigningIdentity {
	return sdk.SigningIdentity{SigningAlgo: sdk.Ed25519, SigningAddress: hex.EncodeToString(key.Public().(ed25519.PublicKey))}
}

// passThrough stands in for the SDK's decryptor, as the SDK cannot encrypt an
// answer. It too reads the whole stream before it hands out the end of it.
type passThrough struct{}

func (passThrough) DecryptJSON(wire []byte) ([]byte, error) { return wire, nil }

func (passThrough) DecryptSSE(source io.ReadCloser) io.ReadCloser {
	wire, _ := io.ReadAll(source)
	return io.NopCloser(bytes.NewReader(wire))
}

// offlineClient returns a client that never reaches NEAR: every verification is
// counted, selects testModelKey and leaves the route as it is. Requests are
// encrypted for real, answers are taken as plaintext, and no receipt can be
// fetched.
func offlineClient() (*Client, *atomic.Int32) {
	c := NewClient(&lib.LoggerMock{})
	builds := new(atomic.Int32)
	c.build = func(context.Context, string, json.RawMessage, nearrelay.Routes) (*verification, error) {
		builds.Add(1)
		selected := sdk.VerifiedAttestation{Signer: signerOf(testModelKey)}
		return &verification{
			key:      sdk.E2EEModelKey{SigningAlgo: sdk.Ed25519, PublicKey: selected.Signer.SigningAddress},
			selected: selected,
			ohttp:    func(route http.RoundTripper) (http.RoundTripper, error) { return route, nil },
		}, nil
	}
	c.seal = func(clear *http.Request, key sdk.E2EEModelKey) (decryptor, *http.Request, error) {
		_, out, err := sealV4(clear, key)
		return passThrough{}, out, err
	}
	c.fetchSignature = func(context.Context, *verification, http.RoundTripper, string) (sdk.CompletionSignature, error) {
		return sdk.CompletionSignature{}, errors.New("no receipt offline")
	}
	return c, builds
}

// receiptClient is an offlineClient with an upstream that answers every request
// with response, and publishes, for completion c1 only, the receipt sign makes
// over the request bytes it received and the response bytes it sent.
func receiptClient(contentType string, response string, sign func(request, response []byte) (sdk.CompletionSignature, error)) (*Client, http.RoundTripper, *atomic.Int32) {
	var request []byte
	c, builds := offlineClient()
	c.fetchSignature = func(_ context.Context, _ *verification, _ http.RoundTripper, completionID string) (sdk.CompletionSignature, error) {
		if completionID != "c1" {
			return sdk.CompletionSignature{}, errors.New("no receipt for this completion")
		}
		return sign(request, []byte(response))
	}
	return c, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		request, _ = io.ReadAll(r.Body)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	}), builds
}

// post sends body the way the stock adapter does, through the client of one chat.
func post(c *Client, session common.Hash, upstream http.RoundTripper, body string) (*http.Response, func(context.Context) nearrelay.Reply, error) {
	client, settle := c.Chat(session, testUpstreamModel, nil, nearrelay.Routes{InSession: upstream})
	resp, err := client.Post(nearrelay.ChatCompletionsURL, "application/json", strings.NewReader(body))
	return resp, settle, err
}

func chatBody(fields string) string {
	return `{"model":"` + testUpstreamModel + `",` + fields + `}`
}

// Nothing in a body may make NEAR's TEE send content out: such a request is
// answered with a 400 before anything is sent. And no one may share a session's
// prompt cache, so every body carries a salt of its session, whatever the caller
// put there.
func TestRoundTripperRefusesAllButChat(t *testing.T) {
	image := func(url string) string {
		return `"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}}]}]`
	}
	allowed := image("data:image/png;base64,AAAA") + `,"tools":[{"type":"function","function":{"name":"f"}}],"cache_salt":"mine"`
	cases := []struct {
		name, fields string
		session      common.Hash
		want         string
	}{
		{"web_context_search", `"messages":[],"tools":[{"type":"web_context_search"}]`, testSession, "400"},
		{"image link", image("https://example.com/secret.png"), testSession, "400"},
		{"function tool and inline image", allowed, testSession, "sent"},
		{"the same in another session", allowed, common.HexToHash("0x02"), "sent"},
	}
	c, _ := offlineClient()
	var salts []string
	seal := c.seal
	c.seal = func(clear *http.Request, key sdk.E2EEModelKey) (decryptor, *http.Request, error) {
		var body struct {
			CacheSalt string `json:"cache_salt"`
		}
		_ = json.NewDecoder(clear.Body).Decode(&body)
		salts = append(salts, body.CacheSalt)
		clear.Body, _ = clear.GetBody()
		return seal(clear, key)
	}
	for _, tc := range cases {
		outcome := ""
		resp, _, err := post(c, tc.session, roundTripFunc(func(*http.Request) (*http.Response, error) {
			outcome = "sent"
			return nil, errors.New("not answered")
		}), chatBody(tc.fields))
		if err == nil {
			outcome += strconv.Itoa(resp.StatusCode)
		}
		if outcome != tc.want {
			t.Errorf("%s: %s (%v); want %s", tc.name, outcome, err, tc.want)
		}
	}
	if len(salts) != 2 || salts[0] == salts[1] || slices.Contains(salts, "") || slices.Contains(salts, "mine") {
		t.Errorf("cache salts of two sessions: %q; want two different ones, not the caller's", salts)
	}
}

// HTTP 421 says the model key is no longer served: the model is verified again,
// and the request is encrypted again and sent once more. A second refusal is an
// error, not a third attempt.
func TestRoundTripperRenewsStaleSession(t *testing.T) {
	const content = "plaintext-marker"
	cases := []struct {
		name    string
		answers []int // the status of each answer
		wantErr bool
	}{
		{"HTTP 421 once", []int{421, 200}, false},
		{"HTTP 421 twice", []int{421, 421}, true},
	}
	for _, tc := range cases {
		var sent [][]byte
		c, builds := offlineClient()
		_, _, err := post(c, testSession, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			sent = append(sent, body)
			return &http.Response{StatusCode: tc.answers[min(len(sent), len(tc.answers))-1], Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"c1"}`))}, nil
		}), chatBody(`"messages":[{"role":"user","content":"`+content+`"}]`))

		if (err != nil) != tc.wantErr || builds.Load() != 2 || len(sent) != 2 {
			t.Errorf("%s: err=%v, %d verification(s), %d send(s); want error=%t, 2, 2", tc.name, err, builds.Load(), len(sent), tc.wantErr)
			continue
		}
		if bytes.Equal(sent[0], sent[1]) || bytes.Contains(sent[0], []byte(content)) || bytes.Contains(sent[1], []byte(content)) {
			t.Errorf("%s: the repeated request was not encrypted anew", tc.name)
		}
	}
}
