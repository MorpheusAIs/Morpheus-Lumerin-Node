package nearai

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/attestation"
	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

// dstackEvent is the type dstack gives every event it writes to RTMR3.
const dstackEvent = 0x08000001

// osImage is a dstack OS image as a TDX quote measures it: the firmware, the
// virtual hardware, the kernel and the initial disk.
type osImage struct{ MRTD, RTMR0, RTMR1, RTMR2 string }

// identity is what a model host runs: an OS image, a dstack app on it, and the
// key service that gives the app its keys.
type identity struct {
	OS  osImage
	App string // app id
	KMS string // id in the key-provider event
}

// checkIdentity requires a model host to be one of the trusted ones. The SDK
// must have verified the report: its quote, and that its event log gives the
// quote's RTMR3.
func checkIdentity(report sdk.Attestation, trusted []identity) error {
	host, err := identityOf(report)
	if err != nil {
		return err
	}
	if !slices.Contains(trusted, host) {
		return errors.New("the host's OS image, app or key service is not a trusted one")
	}
	return nil
}

// identityOf reads the identity of a host from its report.
//
// A guest extends RTMR3 itself, so an event proves something only on a trusted
// OS image, which writes app-id and key-provider before any app starts. An app
// can only add events, so a second one of the same name means a foreign app.
func identityOf(report sdk.Attestation) (identity, error) {
	quote, err := attestation.ParseTdxQuoteFields(report.IntelQuote)
	if err != nil {
		return identity{}, err
	}

	// Decoded as the SDK decodes it, with the same struct, so that both read
	// the same events.
	raw := report.EventLog
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = []byte(encoded)
	}
	var entries []struct {
		IMR     *uint32 `json:"imr"`
		Type    uint32  `json:"event_type"`
		Event   string  `json:"event"`
		Payload string  `json:"event_payload"`
		Digest  *string `json:"digest"`
	}
	if json.Unmarshal(raw, &entries) != nil {
		return identity{}, errors.New("the event log cannot be read")
	}
	var apps, keyProviders []string
	for _, entry := range entries {
		if entry.IMR == nil || *entry.IMR != 3 {
			continue
		}
		// The SDK takes the digest of any other event type as it is, and hashes
		// type:name:payload, which a colon in the name can split differently.
		// Either would let a foreign app rename the OS's own event.
		if entry.Type != dstackEvent || strings.Contains(entry.Event, ":") {
			return identity{}, errors.New("the event log holds an event that dstack does not write")
		}
		switch entry.Event {
		case "app-id":
			apps = append(apps, entry.Payload)
		case "key-provider":
			keyProviders = append(keyProviders, entry.Payload)
		}
	}
	if len(apps) != 1 || len(keyProviders) != 1 {
		return identity{}, errors.New("the event log does not name exactly one app and one key service")
	}

	var keyProvider struct {
		ID string `json:"id"`
	}
	payload, err := hex.DecodeString(keyProviders[0])
	if err != nil || json.Unmarshal(payload, &keyProvider) != nil || keyProvider.ID == "" {
		return identity{}, errors.New("the event log does not name the key service")
	}
	return identity{
		OS:  osImage{quote.MRTD, quote.RTMR0, quote.RTMR1, quote.RTMR2},
		App: apps[0],
		KMS: keyProvider.ID,
	}, nil
}
