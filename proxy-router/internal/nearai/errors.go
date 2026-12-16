package nearai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"

	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

// stepError names the verification step that failed. An SDK error prints its
// code only, so the two details that explain a refusal (the HTTP status and
// the TCB status that was not accepted) are added to the text. NVIDIA refuses
// some networks, so a failed request to it says where this network must reach.
func stepError(step string, err error) error {
	var sdkErr *sdk.Error
	if errors.As(err, &sdkErr) {
		if sdkErr.Code == "gpu.nras_request_failed" {
			err = fmt.Errorf("NVIDIA's attestation service refused or did not answer: this network must reach nras.attestation.nvidia.com: %w", err)
		}
		for _, key := range []string{"status", "actual"} {
			if value, ok := sdkErr.Details[key]; ok {
				return fmt.Errorf("%s: %w (%s %v)", step, err, key, value)
			}
		}
	}
	return fmt.Errorf("%s: %w", step, err)
}

// gatewayError names a failed step of asking NEAR's gateway directly, not
// through a provider. So a failed connection says where this network must
// reach, and a TLS key that the gateway's report does not bind says that
// something on the way may have replaced NEAR's certificate.
func gatewayError(step string, err error) error {
	var sdkErr *sdk.Error
	if errors.As(err, &sdkErr) {
		switch sdkErr.Code {
		case "api.transport_failed":
			if !errors.Is(err, context.Canceled) { // a caller that left says nothing about the network
				err = fmt.Errorf("NEAR's gateway cannot be reached from this network: this node must reach cloud-api.near.ai directly: %w", err)
			}
		case "binding.spki_fingerprint_mismatch":
			err = fmt.Errorf("cloud-api.near.ai answered with a TLS certificate that NEAR's gateway did not attest, so something on this network may intercept TLS: %w", err)
		}
	}
	return stepError(step, err)
}

// causeOf returns what lies under an SDK error code, for the log. It is for
// attestation errors only: nothing in them comes from a request or a response.
func causeOf(err error) string {
	var sdkErr *sdk.Error
	if errors.As(err, &sdkErr) && sdkErr.Cause != nil {
		return fmt.Sprintf(" (cause: %s)", sdkErr.Cause)
	}
	return ""
}

// bodyError reports a failure met while a request or response body was being
// handled. The JSON and crypto layers can quote the bytes they stopped at, so
// only what is known to carry no content is kept: an SDK error code, a
// cancellation or a network error.
func bodyError(doing string, err error) error {
	var sdkErr *sdk.Error
	var netErr net.Error
	switch {
	case errors.As(err, &sdkErr):
		return fmt.Errorf("nearai: %s: %s", doing, sdkErr.Code)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &netErr):
		return fmt.Errorf("nearai: %s: %w", doing, err)
	default:
		return fmt.Errorf("nearai: %s failed", doing)
	}
}
