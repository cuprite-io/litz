# Security Policy

## Supported Versions

We currently support and provide security updates for the following versions:

| Version | Supported          |
| ------- | ------------------ |
| v0.x.x  | :white_check_mark: |

## Reporting a Vulnerability

We take the security of Litz seriously. If you believe you have found a security vulnerability, please do not open a public issue or Pull Request. Doing so exposes all active systems using Litz to zero-day exploits.

Instead, please report vulnerabilities privately:
1. Navigate to the **Security** tab of this repository on GitHub.
2. Click **Advisories**, then **New draft security advisory**.
3. Provide a detailed description, proof of concept, and impact details.

We follow coordinated disclosure and will work with you to patch the issue privately before releasing a public security advisory.

## Built-in Security Features

Litz is designed to safely handle untrusted binary payloads directly in low-latency hot-paths:
- **Memory Safety & Alignment Protection**: Enforces 8-byte pointer alignment checks (`EnsureAligned`, `ErrUnalignedBuffer`) and guarantees 8-byte boundary alignment and zeroed padding between variable-length segments, eliminating `SIGBUS` faults on strict alignment architectures.
- **Overflow-Safe Bounds Checks**: Utilizes multiplication-free, overflow-immune bounds checking in generated unmarshalers and HIBI dynamic lookups. Payloads and element offsets are clamped to 4 GiB (`math.MaxUint32`), returning `ErrSizeOverflow` to prevent silent 32-bit offset wrapping on 64-bit platforms.
- **Recursion & Call-Stack Protection**: Recursive pointer hierarchies, maps, slices, and `Clone`/`CloneAny` traversals strictly enforce depth checks (`DefaultMaxDepth = 64`, `ErrMaxDepthExceeded`), object-cycle tracking, and type-copyability guards (`ErrNotDeepCopyable`), neutralizing stack-exhaustion DoS vectors.
- **Strict AST Type Environment**: Compile-time code generator validates struct AST models, rejecting unsafe pointer-bearing types, embedded fields, maps, or unbounded interfaces to maintain wire format safety.
- **Deterministic Field Defaults & Strict Unmarshaling**: Unmarshalers deterministically reset destination structs on decode. The default unmarshalers (`Unmarshal*`, same as `Unmarshal*Strict`) guarantee zero-tolerance validation of payload extents without silent field truncation; the explicitly lenient `Unmarshal*Lenient` variant instead defaults fields missing from shorter (e.g. older-schema) payloads to their zero values.
- **Target Architecture Quarantine**: SBC-IPR requires 64-bit word size and little-endian register ordering (`amd64`, `arm64`, `riscv64`, `ppc64le`, `loong64`, `mips64le`). 32-bit and big-endian architectures are safely rejected at compile time via Go build constraints.
- **Layout Fingerprint**: Format v2 headers carry a per-struct layout fingerprint (bytes 5–7) validated by strict unmarshalers, so payloads written for a different schema/layout fail cleanly with `ErrInvalidHeader` instead of decoding to plausible garbage. The fingerprint is an accidental-mismatch check, not a cryptographic integrity mechanism.
- **Integrity Boundary**: Litz guarantees memory safety against malformed payloads (no crashes, panics, or out-of-bounds reads) but provides **no integrity or authenticity protection** — payloads must be authenticated by the transport or envelope (e.g. TLS, a MAC, or signed framing). Format v1 payloads written before this version are rejected by strict unmarshalers and must be re-encoded or decoded via `Unmarshal*Lenient`.
