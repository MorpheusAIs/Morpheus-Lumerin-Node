package nearai

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"testing"
)

// The provider states the key config that everything sent to NEAR is encrypted
// to, so only one signed by a compiled gateway key may be used.
func TestAcceptKeyConfig(t *testing.T) {
	const (
		nearKey    = "40599fb284f43953bb356b09080fd803c960fc10285ad90eca462ca711ad4acb"
		nearConfig = "010020e4e354364111f2295e2d2ed97ce1103c9fdcb261459ec626d9bd8a6e15f0d11600080001000100010003"
		nearSig    = "823086655feb1660e7975d8dfdbfd728af36cc7776f69f7b5f713753306d5a8a96b1bc49298800ef36c06ccccfeed13e1fbc4b48233496af3a3a514b6d61680b"
	)
	foreignConfig := []byte("a key config of the relay")
	foreignSig := hex.EncodeToString(ed25519.Sign(testModelKey, foreignConfig))

	cases := []struct {
		name, key, config, signature string
		accepted                     bool
	}{
		{"NEAR's own, as captured", nearKey, nearConfig, nearSig, true},
		{"signed by another key", signerOf(testModelKey).SigningAddress, hex.EncodeToString(foreignConfig), foreignSig, false},
		{"under NEAR's key, signed by another", nearKey, hex.EncodeToString(foreignConfig), foreignSig, false},
	}
	for _, tc := range cases {
		raw, _ := json.Marshal(map[string]string{"signing_algo": "ed25519", "signing_key": tc.key, "key_config": tc.config, "signature": tc.signature})
		config, err := acceptKeyConfig(raw)
		if (err == nil) != tc.accepted || (tc.accepted && hex.EncodeToString(config) != tc.config) {
			t.Errorf("%s: config %x, %v; want accepted=%t", tc.name, config, err, tc.accepted)
		}
	}
}
