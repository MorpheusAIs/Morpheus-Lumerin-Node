package attestation

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/lib"
)

// SchemeSecretVM names the scheme implemented by BackendVerifier. It is the
// default: every backend that no vendor scheme claims is verified this way.
const SchemeSecretVM = "secretvm"

// BackendScheme is one way of verifying a model's backend.
type BackendScheme interface {
	Name() string
	FastVerifyBackend(ctx context.Context, modelID string) error
	ReattestBackend(ctx context.Context, modelID string, endpoint string) error
	GetStatus(modelID string) *BackendAttestationSnapshot
	GetAllStatuses() map[string]*BackendAttestationSnapshot
	Forget(modelID string)
}

var _ BackendScheme = (*BackendVerifier)(nil)

// EndpointMatcher is implemented by a scheme that claims backends by their apiUrl.
type EndpointMatcher interface {
	HandlesEndpoint(apiURL string) bool
}

// BackendClientProvider is implemented by a scheme whose backend may only be
// reached through the scheme's own HTTP client.
type BackendClientProvider interface {
	BackendHTTPClient(modelID string, apiURL string) (*http.Client, error)
}

// ChatOnlyScheme is implemented by a scheme that can protect chat completions
// only, so every other request type has to be refused for its backends.
type ChatOnlyScheme interface {
	ChatOnly() bool
}

// EndpointResolver returns the configured apiUrl of a model ("" if unknown).
type EndpointResolver func(modelID string) string

// EndpointMatchesHost reports whether apiURL points at exactly the given host.
// A vendor scheme claims its backends with it, so every scheme reads a URL the
// same way.
//
// The host alone decides. A URL on the vendor's host with another scheme, port
// or userinfo is still the vendor's, so the vendor scheme refuses it instead of
// letting it reach the vendor on the plain path. Letter case, a trailing root
// dot and a non-ASCII host that IDNA maps to the vendor's host are read as the
// same host, because net/http dials the same server for all of them. A URL
// that does not parse matches nothing.
func EndpointMatchesHost(apiURL string, host string) bool {
	u, err := url.Parse(apiURL)
	if err != nil {
		return false
	}
	hostname := strings.TrimSuffix(u.Hostname(), ".")
	if strings.ContainsFunc(hostname, func(r rune) bool { return r >= utf8.RuneSelf }) {
		// The same mapping net/http applies before it dials and sets SNI.
		if hostname, err = idna.Lookup.ToASCII(hostname); err != nil {
			return false
		}
	}
	return strings.EqualFold(strings.TrimSuffix(hostname, "."), host)
}

// BackendDispatcher sends each model to the scheme that verifies its backend.
// It is the one object the receiver, the health checker and the status
// endpoint hold in place of a single verifier.
//
// The scheme is derived from the model's apiUrl on every call and never
// remembered per model, so a config reload that moves a model to another host
// takes effect on the next call.
//
// Always build it with NewBackendDispatcher and pass that pointer on: a nil
// *BackendDispatcher stored in one of the consumers' interfaces is not a nil
// interface and would get past their "is a verifier set" checks.
type BackendDispatcher struct {
	// schemes[0] is the default; vendor schemes follow in the order they are asked.
	schemes []BackendScheme
	resolve EndpointResolver
	log     lib.ILogger
}

// NewBackendDispatcher builds a dispatcher over the default scheme and the
// vendor schemes. vendors may be nil, and nil entries in it are skipped; def
// and resolve are required.
func NewBackendDispatcher(def BackendScheme, vendors []BackendScheme, resolve EndpointResolver, log lib.ILogger) *BackendDispatcher {
	schemes := make([]BackendScheme, 0, 1+len(vendors))
	schemes = append(schemes, def)
	for _, vendor := range vendors {
		if vendor != nil {
			schemes = append(schemes, vendor)
		}
	}

	return &BackendDispatcher{
		schemes: schemes,
		resolve: resolve,
		log:     log,
	}
}

// SchemeFor returns the first vendor scheme that claims apiURL, else the default.
func (d *BackendDispatcher) SchemeFor(apiURL string) BackendScheme {
	return d.schemes[d.indexFor(apiURL)]
}

func (d *BackendDispatcher) indexFor(apiURL string) int {
	for i, scheme := range d.schemes[1:] {
		if matcher, ok := scheme.(EndpointMatcher); ok && matcher.HandlesEndpoint(apiURL) {
			return i + 1
		}
	}
	return 0
}

// route returns the scheme that owns the model's backend and makes every other
// scheme forget the model, so a model that moved hosts after a config reload
// keeps no stale snapshot (and none is reused if it ever moves back).
//
// A model with no known apiUrl goes to the default scheme and nothing is
// forgotten: a failed config lookup says nothing about where the model lives,
// and must not wipe a state that another scheme holds for it.
func (d *BackendDispatcher) route(modelID string, apiURL string) BackendScheme {
	owner := d.indexFor(apiURL)
	if apiURL != "" {
		for i, scheme := range d.schemes {
			if i != owner {
				scheme.Forget(modelID)
			}
		}
	}
	return d.schemes[owner]
}

// FastVerifyBackend runs the per-request check of the scheme that owns the
// model's currently configured backend.
func (d *BackendDispatcher) FastVerifyBackend(ctx context.Context, modelID string) error {
	return d.route(modelID, d.resolve(modelID)).FastVerifyBackend(ctx, modelID)
}

// ReattestBackend runs a full verification with the scheme that claims
// endpoint, the model's apiUrl as the caller read it from the config.
func (d *BackendDispatcher) ReattestBackend(ctx context.Context, modelID string, endpoint string) error {
	scheme := d.route(modelID, endpoint)
	d.log.Debugf("backend attestation: re-attesting model %s with scheme %s", modelID, scheme.Name())
	return scheme.ReattestBackend(ctx, modelID, endpoint)
}

// GetStatus returns the snapshot held by the scheme that owns the model's
// currently configured backend, or nil if that scheme has none.
func (d *BackendDispatcher) GetStatus(modelID string) *BackendAttestationSnapshot {
	return d.route(modelID, d.resolve(modelID)).GetStatus(modelID)
}

// GetAllStatuses merges the snapshots of all schemes, one per model. A
// configured model is reported only by the scheme that owns its backend now,
// so a leftover from before a host change never shows as the model's state.
// A model that is no longer configured is reported by the first scheme that
// still remembers it.
func (d *BackendDispatcher) GetAllStatuses() map[string]*BackendAttestationSnapshot {
	result := make(map[string]*BackendAttestationSnapshot)
	for i, scheme := range d.schemes {
		for modelID, snapshot := range scheme.GetAllStatuses() {
			apiURL := d.resolve(modelID)
			if apiURL != "" {
				if d.indexFor(apiURL) == i {
					result[modelID] = snapshot
				}
				continue
			}
			if _, reported := result[modelID]; !reported {
				result[modelID] = snapshot
			}
		}
	}
	return result
}

// BackendHTTPClient returns the HTTP client the adapter must use for the
// model's backend. nil, nil means the owning scheme has no client of its own
// and the adapter keeps its default; an error means the backend must not be
// called.
func (d *BackendDispatcher) BackendHTTPClient(modelID string, apiURL string) (*http.Client, error) {
	provider, ok := d.SchemeFor(apiURL).(BackendClientProvider)
	if !ok {
		return nil, nil
	}
	return provider.BackendHTTPClient(modelID, apiURL)
}

// ChatOnlyBackend reports whether the model's currently configured backend
// belongs to a scheme that serves chat completions only.
func (d *BackendDispatcher) ChatOnlyBackend(modelID string) bool {
	return d.ChatOnlyEndpoint(d.resolve(modelID))
}

// ChatOnlyEndpoint reports whether the backend at apiURL belongs to a scheme
// that serves chat completions only. A caller that has read the model's
// config asks with the apiUrl it read, so the answer is about the backend it
// is going to call.
func (d *BackendDispatcher) ChatOnlyEndpoint(apiURL string) bool {
	scheme, ok := d.SchemeFor(apiURL).(ChatOnlyScheme)
	return ok && scheme.ChatOnly()
}
