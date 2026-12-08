package attestation

import "testing"

// claimingScheme claims a host the way a vendor scheme does. The embedded
// interface only completes the method set; SchemeFor never calls it.
type claimingScheme struct {
	BackendScheme
	host string
}

func (s *claimingScheme) Name() string { return "vendor" }

func (s *claimingScheme) HandlesEndpoint(apiURL string) bool {
	return EndpointMatchesHost(apiURL, s.host)
}

// The apiUrl's host alone decides which scheme verifies a backend: any URL on
// the vendor's host is the vendor's, however its scheme, port or case is
// written, and any other host stays with the default scheme.
func TestBackendDispatcher_SchemeByHost(t *testing.T) {
	vendor := &claimingScheme{host: "cloud-api.near.ai"}
	def := NewBackendVerifier("http://unused", nil, nil, nil, testLog())
	d := NewBackendDispatcher(def, []BackendScheme{vendor}, func(string) string { return "" }, testLog())

	cases := []struct {
		name   string
		apiURL string
		want   string
	}{
		{"exact host", "https://cloud-api.near.ai/v1/chat/completions", "vendor"},
		{"same endpoint typed differently", "HTTPS://Cloud-API.Near.AI.:0443/v1/chat/completions", "vendor"},
		// net/http dials the IDNA form of a host, so these reach the vendor too.
		{"fullwidth letter", "https://cloud-api.near.ａi/v1/chat/completions", "vendor"},
		{"soft hyphen", "https://cloud-api.near.a­i/v1/chat/completions", "vendor"},
		{"percent-encoded", "https://cloud-api.near.%EF%BD%81i/v1/chat/completions", "vendor"},
		{"sub-domain", "https://eu.cloud-api.near.ai/v1/chat/completions", SchemeSecretVM},
		{"host as a prefix of another", "https://cloud-api.near.ai.example.com/v1/chat/completions", SchemeSecretVM},
		// Kept by the vendor scheme, which then refuses them, rather than
		// sent to the vendor on the plain path.
		{"another port", "https://cloud-api.near.ai:8443/v1/chat/completions", "vendor"},
		{"userinfo", "https://user@cloud-api.near.ai/v1/chat/completions", "vendor"},
		{"http", "http://cloud-api.near.ai/v1/chat/completions", "vendor"},
		{"host hidden in userinfo", "https://cloud-api.near.ai@example.com/v1/chat/completions", SchemeSecretVM},
		{"unparsable", "https://cloud-api.near.ai/%zz", SchemeSecretVM},
		{"unrelated host", "https://secretai-rytn.scrtlabs.com:21434/v1/chat/completions", SchemeSecretVM},
		{"no apiUrl", "", SchemeSecretVM},
	}
	for _, c := range cases {
		if got := d.SchemeFor(c.apiURL).Name(); got != c.want {
			t.Errorf("%s: SchemeFor(%q) = %s, want %s", c.name, c.apiURL, got, c.want)
		}
	}
}
