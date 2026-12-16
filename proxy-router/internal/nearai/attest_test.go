package nearai

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"slices"
	"testing"

	sdk "github.com/MorpheusAIs/Morpheus-Lumerin-Node/proxy-router/internal/nearsdk"
)

// The consumer takes NEAR's gateway key from a report that it fetched itself.
// That report must bind the TLS key of the connection it came on, and the key
// config that everything sent to NEAR is encrypted to counts only if the
// attested gateway key signed it.
func TestGatewayTrust(t *testing.T) {
	gatewayKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	keyConfig := []byte("the OHTTP key config of NEAR's gateway")
	nearTLS, otherTLS := sha256.Sum256([]byte("NEAR's TLS key")), sha256.Sum256([]byte("another TLS key"))
	cases := []struct {
		name       string
		connection [32]byte           // fingerprint of the TLS key the report came on
		signer     ed25519.PrivateKey // of the key config
		accepted   bool
	}{
		{"on the attested connection, config signed by the gateway key", nearTLS, gatewayKey, true},
		{"on a connection with another TLS key", otherTLS, gatewayKey, false},
		{"config signed by another key", nearTLS, testModelKey, false},
	}

	// A report that binds NEAR's TLS key, of a gateway with an empty app
	// compose and one RTMR3 event with a zero digest. Its quote is what a TDX
	// quote of it would carry: the report data, MRCONFIGID and RTMR3.
	nonce := make([]byte, 32)
	binding := sha256.Sum256(slices.Concat(gatewayKey.Public().(ed25519.PublicKey), nearTLS[:]))
	compose, rtmr3 := sha256.Sum256(nil), sha512.Sum384(make([]byte, 96))
	report := sdk.Attestation{
		Nonce: hex.EncodeToString(nonce), Signer: signerOf(gatewayKey), SPKIFingerprint: hex.EncodeToString(nearTLS[:]),
		IntelQuote: hex.EncodeToString(slices.Concat(binding[:], nonce, []byte{1}, compose[:], make([]byte, 15), rtmr3[:])),
		EventLog:   json.RawMessage(`[{"imr": 3, "event_type": 1, "digest": "` + hex.EncodeToString(make([]byte, 48)) + `"}]`),
	}
	options := sdk.VerificationOptions{QuoteVerifier: func(_ context.Context, quote string) (sdk.QuoteVerificationResult, error) {
		raw, _ := hex.DecodeString(quote)
		return sdk.QuoteVerificationResult{TCBStatus: "UpToDate", ReportData: raw[:64], MRConfigID: raw[64:112], RTMR3: raw[112:]}, nil
	}}

	for _, tc := range cases {
		config, err := checkGateway(context.Background(), sdk.FetchedGatewayAttestation{
			Attestation:   report,
			ClientBinding: sdk.ClientBinding{Nonce: report.Nonce, SPKIFingerprint: hex.EncodeToString(tc.connection[:])},
			OHTTPAttestation: &sdk.OHTTPAttestation{
				SigningAlgo: sdk.Ed25519, SigningKey: signerOf(tc.signer).SigningAddress,
				KeyConfig: hex.EncodeToString(keyConfig), Signature: hex.EncodeToString(ed25519.Sign(tc.signer, keyConfig)),
			},
		}, options)
		if (err == nil) != tc.accepted || (tc.accepted && !bytes.Equal(config, keyConfig)) {
			t.Errorf("%s: config %q, %v; want accepted=%t", tc.name, config, err, tc.accepted)
		}
	}
}
