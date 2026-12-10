package nearai

// osImage is a dstack OS image as a TDX quote measures it: the firmware, the
// virtual hardware, the kernel and the initial disk.
type osImage struct{ MRTD, RTMR0, RTMR1, RTMR2 string }

// trust is every NEAR value the consumer relies on, in lower-case hex.
type trust struct {
	GatewayKeys []string  // Ed25519 signing keys
	OSImages    []osImage // model hosts
	Apps        []string  // dstack app ids of the model hosts
	KMS         []string  // ids in the key-provider event
}

// trusted returns the compiled-in values. Nothing else in the package holds
// one, and no environment variable or config field reaches them.
func trusted() trust {
	return trust{
		GatewayKeys: []string{"40599fb284f43953bb356b09080fd803c960fc10285ad90eca462ca711ad4acb"},
		OSImages: []osImage{
			{ // hosts with 8 GPUs
				MRTD:  "e107136c99ae1745ab299e9462927890b7b1c984d5ef53fa5830584ad4246db663fdf96563b913e9e2471906b26f7aae",
				RTMR0: "bc122d143ab768565ba5c3774ff5f03a63c89a4df7c1f5ea38d3bd173409d14f8cbdcc36d40e703cccb996a9d9687590",
				RTMR1: "786417fa26b5d90d1289025506055e511ff09fd608f4727bb3cf159279a52af23117b6248024d0b186aceabebf6f86ec",
				RTMR2: "41800152afda682372d33b484e357002e2b179f64b7882e0f0529ad2373ad93898a3b4d3ffb9a433f406b986d4f4f291",
			},
			{ // hosts with 1 GPU
				MRTD:  "df4d77c857de652bd0fafa343a2026b51071ee03773d076d283abf1a7d36ff91ffa279ee4a617ac664f7e2a2c8d5891b",
				RTMR0: "f0f303d15fb7619b87ec60daf0db241e937b30a4e1f2c405b5420f14b27c6e301735094feea9693a33b868d00eeb07f9",
				RTMR1: "4ae609807c765916a31d724786ed74bcb97e168a9d937b04936aeef2015c907eba5ac352c6bcd749c246fd62ffb659ec",
				RTMR2: "bd67ab7554dc27ab03a077bc1447a1a67d0624ff547c4c809a8626f12d6a89712f8ec60e781e99b98208574065d21a71",
			},
		},
		Apps: []string{"2c0a0c96cb6dbd659bf1446e2f3fce58172ff91b"},
		KMS:  []string{"3059301306072a8648ce3d020106082a8648ce3d03010703420004394aaed2c745e6a457cb835f7f47423f57ff3ead71b92abff6bdc14d905b319f2e13961b42c50740dae4498d9c51dd7a2e227660c9e5c504083cda06b6c11682"},
	}
}
