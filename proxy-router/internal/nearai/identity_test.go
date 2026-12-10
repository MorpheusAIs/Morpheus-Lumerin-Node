package nearai

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"testing"

	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

// quoteOf is a TDX quote, up to where its measurements end, of a host on image.
func quoteOf(image osImage) string {
	quote := make([]byte, 632)
	binary.LittleEndian.PutUint16(quote, 4)
	binary.LittleEndian.PutUint32(quote[4:], 0x81)
	for offset, measurement := range map[int]string{184: image.MRTD, 376: image.RTMR0, 424: image.RTMR1, 472: image.RTMR2} {
		_, _ = hex.Decode(quote[offset:], []byte(measurement))
	}
	return hex.EncodeToString(quote)
}

// Content goes only to NEAR's app on an OS image of NEAR's model hosts. A
// foreign app on such an image can add events that name NEAR's app, but not
// remove or hide the OS's own event that names the foreign one.
func TestCheckIdentity(t *testing.T) {
	type event struct {
		IMR     int    `json:"imr"`
		Type    uint32 `json:"event_type"`
		Event   string `json:"event"`
		Payload string `json:"event_payload"`
		Digest  string `json:"digest"`
	}
	known := trusted()
	image, foreignImage := known.OSImages[1], known.OSImages[1]
	foreignImage.RTMR2 = known.OSImages[0].RTMR2
	app := func(id string) event { return event{3, dstackEvent, "app-id", id, ""} }
	kms := func(id string) event {
		return event{3, dstackEvent, "key-provider", hex.EncodeToString([]byte(`{"name":"kms","id":"` + id + `"}`)), ""}
	}
	nearApp, nearKMS, foreignApp := app(known.Apps[0]), kms(known.KMS[0]), app("00112233")
	boot := event{0, 0x80000001, "", "", ""} // firmware events are not dstack's

	cases := []struct {
		name   string
		image  osImage
		events []event
		passes bool
	}{
		{"NEAR's app on a known image", image, []event{boot, nearApp, nearKMS}, true},
		{"unknown OS image", foreignImage, []event{nearApp, nearKMS}, false},
		{"foreign app", image, []event{foreignApp, nearKMS}, false},
		{"foreign KMS", image, []event{nearApp, kms("00")}, false},
		{"foreign app that adds NEAR's app-id", image, []event{foreignApp, nearKMS, nearApp}, false},
		{"its own event hidden by another type", image, []event{{3, 1, "any", "", "the digest of the foreign app-id"}, nearKMS, nearApp}, false},
		{"its own event hidden by a colon", image, []event{{3, dstackEvent, "app-id:\x00", "112233", ""}, nearKMS, nearApp}, false},
	}
	for _, tc := range cases {
		log, _ := json.Marshal(tc.events)
		if err := checkIdentity(sdk.Attestation{IntelQuote: quoteOf(tc.image), EventLog: log}); (err == nil) != tc.passes {
			t.Errorf("%s: %v; want passes=%t", tc.name, err, tc.passes)
		}
	}
}
