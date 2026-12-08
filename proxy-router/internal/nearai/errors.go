package nearai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"

	sdk "github.com/nearai/inference-sdk/go"
)

// stepError names the verification step that failed. An SDK error prints its
// code only, so the two details that explain a refusal (the HTTP status and
// the TCB status that was not accepted) are added to the text.
func stepError(step string, err error) error {
	var sdkErr *sdk.Error
	if errors.As(err, &sdkErr) {
		for _, key := range []string{"status", "actual"} {
			if value, ok := sdkErr.Details[key]; ok {
				return fmt.Errorf("%s: %w (%s %v)", step, err, key, value)
			}
		}
	}
	return fmt.Errorf("%s: %w", step, err)
}

// causeOf returns what lies under an SDK error code, for the operator's log.
// It is kept out of returned errors, which travel to the consumer. It is for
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
// cancellation, a network error, or the stream limit of this package.
func bodyError(doing string, err error) error {
	var sdkErr *sdk.Error
	var netErr net.Error
	switch {
	case errors.As(err, &sdkErr):
		return fmt.Errorf("nearai: %s: %s", doing, sdkErr.Code)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, errStreamWire), errors.As(err, &netErr):
		return fmt.Errorf("nearai: %s: %w", doing, err)
	default:
		return fmt.Errorf("nearai: %s failed", doing)
	}
}
