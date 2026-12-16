package nearai

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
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

// Content goes only to a trusted app on a trusted OS image. A foreign app on such
// an image can add events that name the trusted app, but not remove or hide the
// OS's own event that names the foreign one.
func TestCheckIdentity(t *testing.T) {
	type event struct {
		IMR     int    `json:"imr"`
		Type    uint32 `json:"event_type"`
		Event   string `json:"event"`
		Payload string `json:"event_payload"`
		Digest  string `json:"digest"`
	}
	measured := func(digit string) string { return strings.Repeat(digit, 96) }
	image := osImage{measured("1"), measured("2"), measured("3"), measured("4")}
	foreignImage := image
	foreignImage.RTMR2 = measured("5")
	trusted := []identity{{OS: foreignImage, App: "aa", KMS: "other"}, {OS: image, App: "aa", KMS: "near"}}
	app := func(id string) event { return event{3, dstackEvent, "app-id", id, ""} }
	kms := func(id string) event {
		return event{3, dstackEvent, "key-provider", hex.EncodeToString([]byte(`{"name":"kms","id":"` + id + `"}`)), ""}
	}
	nearApp, nearKMS, foreignApp := app("aa"), kms("near"), app("00112233")
	boot := event{0, 0x80000001, "", "", ""} // firmware events are not dstack's

	cases := []struct {
		name   string
		image  osImage
		events []event
		passes bool
	}{
		{"trusted app on a trusted image", image, []event{boot, nearApp, nearKMS}, true},
		{"OS image of another trusted host", foreignImage, []event{nearApp, nearKMS}, false},
		{"foreign app", image, []event{foreignApp, nearKMS}, false},
		{"foreign KMS", image, []event{nearApp, kms("00")}, false},
		{"foreign app that adds the trusted app-id", image, []event{foreignApp, nearKMS, nearApp}, false},
		{"foreign KMS whose app adds the trusted key-provider", image, []event{nearApp, kms("00"), nearKMS}, false},
		{"its own event hidden by another type", image, []event{{3, 1, "any", "", "the digest of the foreign app-id"}, nearKMS, nearApp}, false},
		{"its own event hidden by a colon", image, []event{{3, dstackEvent, "app-id:\x00", "112233", ""}, nearKMS, nearApp}, false},
	}
	for _, tc := range cases {
		log, _ := json.Marshal(tc.events)
		if err := checkIdentity(sdk.Attestation{IntelQuote: quoteOf(tc.image), EventLog: log}, trusted); (err == nil) != tc.passes {
			t.Errorf("%s: %v; want passes=%t", tc.name, err, tc.passes)
		}
	}
}
