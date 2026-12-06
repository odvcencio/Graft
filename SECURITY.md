# Security Policy

## Supported Versions

Security fixes are backported to the latest minor release line of Graft:

| Version | Supported |
| ------- | --------- |
| 0.11.x  | Yes       |
| < 0.11  | No        |

## Reporting a Vulnerability

Please report security vulnerabilities privately via GitHub Security Advisories
for `odvcencio/Graft` rather than opening a public issue. Include:

- Affected command, package, or MCP tool
- Minimal reproduction steps or fixture
- Impact assessment (e.g., sandbox escape, path traversal, DoS, credential leak)

We aim to acknowledge reports within 48 hours and provide a remediation plan or
patch promptly.

## Security Architecture Invariants

Graft enforces several structural security invariants in automated tests:

1. **Layer 1 / Layer 2 Isolation**: Pure VCS packages (`pkg/object`, `pkg/entity`,
   `pkg/merge`, `pkg/codegraph`, `pkg/tqindex`, `pkg/remote`, `pkg/repo`, etc.)
   never import `pkg/coord` or `pkg/coordd` (`TestLayer1NeverImportsLayer2Coord`).
2. **Process Execution Boundary**: Direct external process execution is confined
   to approved runtime launchers (`TestDirectExecIsConfinedToRuntimeLaunchers`).
3. **Fail-Closed Sandbox Containment**: `coordd` ephemeral overlay sandboxes
   validate `overlay_id`, `sandbox_root`, and leased paths against traversal and
   symlink escapes (`os.OpenRoot`, non-symlink directory checks, `O_NOFOLLOW` on
   Unix, `os.SameFile` identity verification).
4. **Untrusted Binary & Wire Validation**: `GTQV` vector indexes, `.gtqv` pack
   sidecars, `GCBI` chunk blob indexes, `GIDX v2` staging indexes, and MCP stdio
   frames enforce strict checksum, dimension, NaN/Inf, and size bounds before
   allocation or persistence.
5. **Release Provenance**: Tag releases publish SHA-256 checksum manifests,
   SPDX SBOMs, and GitHub SLSA build provenance attestations.
