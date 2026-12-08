package nearai

import (
	"context"
	"fmt"
	"net/http"
	"time"

	sdk "github.com/nearai/inference-sdk/go"
)

// attestationTimeout bounds one full verification: the Gateway quote plus one
// or two quotes and a GPU check per model candidate, each a handful of calls
// to Intel and NVIDIA.
const attestationTimeout = 3 * time.Minute

// refreshMargin is how long before AttestationTTL a session in use is
// verified again in the background, so that no request has to wait for it.
// It is longer than attestationTimeout: the new session is ready before the
// old one expires.
const refreshMargin = 10 * time.Minute

// session is the outcome of one passed verification of a model: the pinned
// connection to the Gateway, the model key that chat content is encrypted to,
// and the report of that key, which a receipt has to be signed by. It is
// read-only once built.
type session struct {
	upstreamModel string
	apiURL        string
	verifiedAt    time.Time

	transport http.RoundTripper // pinned to the TLS key the Gateway attested
	key       sdk.E2EEModelKey
	// selected is the report whose key requests are encrypted to. Only the
	// holder of that key can read a request, so only its receipt counts;
	// models also holds the other candidates that verified.
	selected sdk.VerifiedAttestation
	models   []sdk.VerifiedAttestation
	details  map[string]string
}

// builtFor is false after a config reload changed what the model points at:
// the reports and the key belong to the model the session was built for.
func (s *session) builtFor(info ModelInfo) bool {
	return s.upstreamModel == info.UpstreamModel && s.apiURL == info.APIURL
}

// release closes the idle connections of a session that is no longer current.
// Requests still running on it finish normally.
func (s *session) release() {
	if t, ok := s.transport.(interface{ CloseIdleConnections() }); ok {
		t.CloseIdleConnections()
	}
}

// pendingBuild is one verification in flight and the callers waiting for it.
type pendingBuild struct {
	info ModelInfo
	done chan struct{}

	// Set before done is closed.
	session *session
	err     error
}

// ensure returns a passed session for the model. The current one is reused
// while it is younger than AttestationTTL and was built for what the model
// points at now; force skips the reuse. Within refreshMargin of the TTL it is
// still returned at once, and a new verification starts in the background.
//
// One verification runs per model at a time and every caller waits for it. It
// runs detached from the caller that started it, under its own time limit, so
// a caller that gives up does not fail the ones waiting with it.
func (v *Verifier) ensure(ctx context.Context, modelID string, force bool) (*session, error) {
	info, err := v.resolve(modelID)
	if err != nil {
		return nil, err
	}

	v.mu.Lock()
	st := v.states[modelID]
	if st == nil {
		st = &modelState{}
		v.states[modelID] = st
	}
	if s := st.session; s != nil && !force && s.builtFor(info) {
		if age := time.Since(s.verifiedAt); age < AttestationTTL {
			if age >= AttestationTTL-refreshMargin && st.pending == nil {
				// What the refresh decides takes effect when it ends, through
				// runBuild: a failure drops this session as well.
				st.pending = &pendingBuild{info: info, done: make(chan struct{})}
				go v.runBuild(context.WithoutCancel(ctx), modelID, st, st.pending)
			}
			v.mu.Unlock()
			return s, nil
		}
	}
	p := st.pending
	if p == nil || p.info.UpstreamModel != info.UpstreamModel || p.info.APIURL != info.APIURL {
		p = &pendingBuild{info: info, done: make(chan struct{})}
		st.pending = p
		go v.runBuild(context.WithoutCancel(ctx), modelID, st, p)
	}
	v.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("nearai: waiting for the attestation of model %s: %w", modelID, ctx.Err())
	case <-p.done:
		return p.session, p.err
	}
}

// renew replaces a session the Gateway has just refused. The stale session is
// dropped only if it is still the current one: when several requests were
// refused together, the first to arrive verifies and the rest reuse its result.
func (v *Verifier) renew(ctx context.Context, modelID string, stale *session) (*session, error) {
	v.mu.Lock()
	if st := v.states[modelID]; st != nil && st.session == stale {
		st.session = nil
		stale.release()
	}
	v.mu.Unlock()

	return v.ensure(ctx, modelID, false)
}

func (v *Verifier) runBuild(ctx context.Context, modelID string, st *modelState, p *pendingBuild) {
	ctx, cancel := context.WithTimeout(ctx, attestationTimeout)
	defer cancel()

	s, err := v.build(ctx, p.info)
	failure := ""
	if err != nil {
		failure = err.Error()
		v.log.Warnf("NEAR attestation failed for model %s: %s%s", modelID, failure, causeOf(err))
		err = fmt.Errorf("nearai: attestation of model %s failed: %w", modelID, err)
	} else {
		// Stamped here, not by the builder: what a session was built for is
		// decided by the configuration this verification was started with.
		s.upstreamModel, s.apiURL, s.verifiedAt = p.info.UpstreamModel, p.info.APIURL, time.Now()
		v.log.Infof("NEAR attestation passed for model %s: %s model report(s) verified", modelID, s.details["modelCandidates"])
	}

	v.mu.Lock()
	// The result is recorded only while it is still the one being waited for.
	// If the model was forgotten, or reconfigured so that a newer verification
	// took over, the waiters of this one still get it and nothing is stored.
	if v.states[modelID] == st && st.pending == p {
		st.pending = nil
		if st.session != nil {
			st.session.release()
		}
		st.session = s
		st.upstreamModel = p.info.UpstreamModel
		if err != nil {
			// A backend that cannot be verified now is not served on the
			// strength of an earlier pass.
			st.failed(failure)
		} else {
			st.passed(s)
		}
	}
	v.mu.Unlock()

	p.session, p.err = s, err
	close(p.done)
}
