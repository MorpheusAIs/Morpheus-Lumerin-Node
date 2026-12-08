package nearai

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/nearai/inference-sdk/go"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

const (
	testModelID       = "0x0000000000000000000000000000000000000000000000000000000000000001"
	testUpstreamModel = "z-ai/glm-5.3-flash"
)

var (
	// testModelKey is the key every offline session selects: requests are
	// encrypted to it and only its receipts count.
	testModelKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	// otherCandidateKey is a second candidate every offline session verified
	// but did not select.
	otherCandidateKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func signerOf(key ed25519.PrivateKey) sdk.SigningIdentity {
	return sdk.SigningIdentity{SigningAlgo: sdk.Ed25519, SigningAddress: hex.EncodeToString(key.Public().(ed25519.PublicKey))}
}

// offlineVerifier returns a verifier for one configured model that never
// reaches NEAR: every session it builds is counted, selects testModelKey and
// sends through upstream, and no receipt can be fetched.
func offlineVerifier(upstream http.RoundTripper) (*Verifier, *atomic.Int32) {
	v := NewVerifier(Options{
		Log: &lib.LoggerMock{},
		Models: func(string) (ModelInfo, bool) {
			return ModelInfo{UpstreamModel: testUpstreamModel, APIURL: ChatCompletionsURL}, true
		},
	})
	builds := new(atomic.Int32)
	v.build = func(context.Context, ModelInfo) (*session, error) {
		builds.Add(1)
		selected := sdk.VerifiedAttestation{Signer: signerOf(testModelKey)}
		return &session{
			transport: upstream,
			key:       sdk.E2EEModelKey{SigningAlgo: sdk.Ed25519, PublicKey: selected.Signer.SigningAddress},
			selected:  selected,
			models:    []sdk.VerifiedAttestation{selected, {Signer: signerOf(otherCandidateKey)}},
		}, nil
	}
	v.fetchSignature = func(context.Context, *session, string, string) (sdk.CompletionSignature, error) {
		return sdk.CompletionSignature{}, errors.New("no receipt offline")
	}
	return v, builds
}

// receiptVerifier is an offlineVerifier whose upstream answers every request
// with response, and whose Gateway publishes, for completion c1 only, the
// receipt sign makes over the request bytes the upstream received and the
// response bytes it sent.
func receiptVerifier(contentType string, response string, sign func(request, response []byte) (sdk.CompletionSignature, error)) (*Verifier, *atomic.Int32) {
	var request []byte
	v, builds := offlineVerifier(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		request, _ = io.ReadAll(r.Body)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	}))
	v.fetchSignature = func(_ context.Context, _ *session, _ string, completionID string) (sdk.CompletionSignature, error) {
		if completionID != "c1" {
			return sdk.CompletionSignature{}, errors.New("no receipt for this completion")
		}
		return sign(request, []byte(response))
	}
	return v, builds
}

// post sends body through the client the verifier hands a NEAR model's adapter.
func post(t *testing.T, v *Verifier, body string) (*http.Response, error) {
	t.Helper()
	client, err := v.BackendHTTPClient(testModelID, ChatCompletionsURL)
	if err != nil {
		t.Fatal(err)
	}
	return client.Post(ChatCompletionsURL, "application/json", strings.NewReader(body))
}

// eventually waits a few seconds for cond, which the receipt check and a
// background verification make true from goroutines of their own.
func eventually(cond func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

func chatBody(model string, content string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"` + content + `"}]}`
}

// Only a chat completion for the configured model, made of fields that are
// either encrypted or carry no content, may leave the node. Anything else is
// refused before a session is built or a byte is sent: with an error when the
// node's configuration sent it the wrong way, with a 400 when the body is the
// sender's mistake, so that it does not count against the model's health. A
// template switch set to a word its template knows is sent.
func TestRoundTripperRefusesAllButChat(t *testing.T) {
	chat := chatBody(testUpstreamModel, "hi")
	with := func(field string) string { return strings.TrimSuffix(chat, "}") + "," + field + "}" }
	cases := []struct {
		name, method, url, body string
		want                    string
	}{
		{"wrong path", http.MethodPost, BaseURL + "/embeddings", chat, "error"},
		{"wrong method", http.MethodGet, ChatCompletionsURL, chat, "error"},
		{"wrong host", http.MethodPost, "https://example.com/v1/chat/completions", chat, "error"},
		{"body is not JSON", http.MethodPost, ChatCompletionsURL, "model=" + testUpstreamModel, "400"},
		{"body for another model", http.MethodPost, ChatCompletionsURL, chatBody("other/model", "hi"), "400"},
		{"embeddings body on the chat URL", http.MethodPost, ChatCompletionsURL, `{"model":"` + testUpstreamModel + `","input":"hi"}`, "400"},
		{"messages under another case", http.MethodPost, ChatCompletionsURL, with(`"Messages":[{"role":"user","content":"hi"}]`), "400"},
		{"legacy functions", http.MethodPost, ChatCompletionsURL, with(`"functions":[{"name":"f","parameters":{}}]`), "400"},
		{"prediction", http.MethodPost, ChatCompletionsURL, with(`"prediction":{"type":"content","content":"hi"}`), "400"},
		{"metadata", http.MethodPost, ChatCompletionsURL, with(`"metadata":{"note":"hi"}`), "400"},
		{"unknown field", http.MethodPost, ChatCompletionsURL, with(`"documents":[{"text":"hi"}]`), "400"},
		{"json_schema response format", http.MethodPost, ChatCompletionsURL, with(`"response_format":{"type":"json_schema","json_schema":{"name":"s","schema":{}}}`), "400"},
		{"tool_choice with an extra key", http.MethodPost, ChatCompletionsURL, with(`"tool_choice":{"type":"function","function":{"name":"f"},"note":"hi"}`), "400"},
		{"chat_template_kwargs with a string", http.MethodPost, ChatCompletionsURL, with(`"chat_template_kwargs":{"system":"hi"}`), "400"},
		{"chat_template_kwargs with text under a word switch", http.MethodPost, ChatCompletionsURL, with(`"chat_template_kwargs":{"reasoning_effort":"hi"}`), "400"},
		{"chat_template_kwargs with a known word", http.MethodPost, ChatCompletionsURL, with(`"chat_template_kwargs":{"reasoning_effort":"high"}`), "sent"},
	}
	for _, c := range cases {
		sent := 0
		v, builds := offlineVerifier(roundTripFunc(func(*http.Request) (*http.Response, error) {
			sent++
			return nil, errors.New("nothing may be sent")
		}))
		client, err := v.BackendHTTPClient(testModelID, ChatCompletionsURL)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}

		outcome := "error"
		if resp, err := client.Do(req); err == nil {
			outcome = strconv.Itoa(resp.StatusCode)
			resp.Body.Close()
		}
		if sent != 0 {
			outcome = "sent"
		}
		if outcome != c.want || (sent == 0 && builds.Load() != 0) {
			t.Errorf("%s: %s with %d session(s) built; want %s, and no session unless sent", c.name, outcome, builds.Load(), c.want)
		}
	}
}

// HTTP 421 says the session's model key is no longer served, and a pin
// mismatch that the Gateway's TLS key changed: either way the session is
// rebuilt, and the request is encrypted again and sent once more through the
// new session. A second refusal is an error, not a third attempt.
func TestRoundTripperRenewsStaleSession(t *testing.T) {
	const content = "plaintext-marker"
	cases := []struct {
		name    string
		answers []string // what the Gateway does with each send
		wantErr bool
	}{
		{"HTTP 421 once", []string{"421", "ok"}, false},
		{"HTTP 421 twice", []string{"421", "421"}, true},
		{"TLS key changed", []string{"pin mismatch", "ok"}, false},
	}
	for _, c := range cases {
		var sent [][]byte
		var sentBy []int32 // the build whose session each send went through
		v, builds := offlineVerifier(nil)
		build := v.build
		v.build = func(ctx context.Context, info ModelInfo) (*session, error) {
			s, err := build(ctx, info)
			n := builds.Load()
			s.transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(r.Body)
				sent, sentBy = append(sent, body), append(sentBy, n)
				switch c.answers[min(len(sent), len(c.answers))-1] {
				case "pin mismatch":
					return nil, &sdk.Error{Code: pinMismatch}
				case "421":
					return &http.Response{StatusCode: http.StatusMisdirectedRequest, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"c1","choices":[]}`))}, nil
			})
			return s, err
		}

		resp, err := post(t, v, chatBody(testUpstreamModel, content))
		if err == nil {
			resp.Body.Close()
		}
		if (err != nil) != c.wantErr || builds.Load() != 2 || !slices.Equal(sentBy, []int32{1, 2}) {
			t.Errorf("%s: err=%v, %d session(s) built, sent through builds %v; want error=%t, 2, [1 2]", c.name, err, builds.Load(), sentBy, c.wantErr)
			continue
		}
		if bytes.Equal(sent[0], sent[1]) || bytes.Contains(sent[0], []byte(content)) || bytes.Contains(sent[1], []byte(content)) {
			t.Errorf("%s: the repeated request was not encrypted anew", c.name)
		}
	}
}

// A session close to the end of its TTL is still served at once, and exactly
// one new verification starts in the background, so no request waits for it.
func TestSessionRefreshesAheadOfExpiry(t *testing.T) {
	v, _ := offlineVerifier(nil)
	first, err := v.ensure(context.Background(), testModelID, false)
	if err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	first.verifiedAt = time.Now().Add(refreshMargin/2 - AttestationTTL)
	v.mu.Unlock()

	var started atomic.Int32
	release := make(chan struct{})
	build := v.build
	v.build = func(ctx context.Context, info ModelInfo) (*session, error) {
		started.Add(1)
		<-release
		return build(ctx, info)
	}
	// The refresh is held until both callers are served: neither may wait for it.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for range 2 {
		if s, err := v.ensure(ctx, testModelID, false); s != first || err != nil {
			t.Fatalf("ensure within the refresh margin returned %p, %v; want the current session at once", s, err)
		}
	}
	close(release)

	refreshed := eventually(func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		s := v.states[testModelID].session
		return s != nil && s != first
	})
	if !refreshed || started.Load() != 1 {
		t.Errorf("refreshed=%t with %d background verification(s); want true and 1", refreshed, started.Load())
	}
}
