# NEAR AI Go SDK, source copy

This is the source of [nearai/inference-sdk](https://github.com/nearai/inference-sdk),
directory `go/`, tag `go/v0.4.0`, commit
`6ab41c91517b6bf595b55c55a09edca877f72cfb`. It is MIT licensed, see
[LICENSE](./LICENSE). `internal/dcap` is adapted by NEAR from Phala Network's
DCAP QVL and has a licence of its own, see
[internal/dcap/LICENSE](./internal/dcap/LICENSE).

Do not edit these files. One line differs from the SDK: the import path of
`internal/dcap` in `quote.go`.

## Why it is a copy

The SDK's `go.mod` requires Go 1.27. Binaries built with Go 1.27 need macOS 13,
and MorpheusUI supports macOS 12, so this module stays on Go 1.26. The source
itself builds on Go 1.26 unchanged. Once this module moves to Go 1.27, delete the
copy and require `github.com/nearai/inference-sdk/go` instead.

## What was left out

Only the files that `internal/nearai` needs, and the ones they need to compile,
are here. Left out are:

- `provenance.go`, `compose_manager_provenance.go`, `systemone.go`, the tests and
  the documentation;
- in `internal/dcap`: the native (cgo) backend, `pck.go`, `doc.go` and the Rust
  source of `dcap.wasm`.

`dcap.wasm` is the SDK's prebuilt quote verifier. Its source and build steps are in
[go/internal/dcap](https://github.com/nearai/inference-sdk/tree/go/v0.4.0/go/internal/dcap)
of the SDK repository.
