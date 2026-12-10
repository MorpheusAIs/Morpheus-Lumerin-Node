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

// checkIdentity requires a model host to run NEAR's app on a known OS image.
// The SDK must have verified the report: its quote, and that its event log
// gives the quote's RTMR3.
//
// A guest extends RTMR3 itself, so an event proves something only on a known OS
// image, which writes app-id and key-provider before any app starts. An app can
// only add events, so a second one of the same name means a foreign app.
func checkIdentity(report sdk.Attestation) error {
	known := trusted()

	quote, err := attestation.ParseTdxQuoteFields(report.IntelQuote)
	if err != nil {
		return err
	}
	if !slices.Contains(known.OSImages, osImage{quote.MRTD, quote.RTMR0, quote.RTMR1, quote.RTMR2}) {
		return errors.New("the host runs an unknown OS image")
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
		return errors.New("the event log cannot be read")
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
			return errors.New("the event log holds an event that dstack does not write")
		}
		switch entry.Event {
		case "app-id":
			apps = append(apps, entry.Payload)
		case "key-provider":
			keyProviders = append(keyProviders, entry.Payload)
		}
	}

	if len(apps) != 1 || !slices.Contains(known.Apps, apps[0]) {
		return errors.New("the host does not run NEAR's app")
	}
	if len(keyProviders) != 1 || !slices.Contains(known.KMS, keyProviderID(keyProviders[0])) {
		return errors.New("the host does not get its keys from NEAR's KMS")
	}
	return nil
}

// keyProviderID returns the id in the payload of a key-provider event, "" if
// there is none.
func keyProviderID(payload string) string {
	var provider struct {
		ID string `json:"id"`
	}
	raw, err := hex.DecodeString(payload)
	if err != nil || json.Unmarshal(raw, &provider) != nil {
		return ""
	}
	return provider.ID
}
