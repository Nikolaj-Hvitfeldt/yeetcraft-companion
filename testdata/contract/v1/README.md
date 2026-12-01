# Companion v1 derived fixtures

> **Status:** checksum record used by Phase 4 contract tests; not a contract fork

Canonical schemas and examples live only in Yeetcraft:

`../yeetcraft/contracts/companion/v1/`

This repository **must not** independently edit those files. Tests read them
at test time through `internal/contracttest` from a sibling checkout
(developer machines) or a read-only CI checkout of Yeetcraft, and verify each
file against [`CANONICAL_CHECKSUMS.sha256`](./CANONICAL_CHECKSUMS.sha256),
which is a recorded snapshot of Yeetcraft
[`CHECKSUMS.sha256`](../../../../Yeetcraft/contracts/companion/v1/CHECKSUMS.sha256).

## Drift strategy

| Event | Action |
| ----- | ------ |
| Yeetcraft fixture/schema change | Re-run Yeetcraft `scripts/validate-contract.ps1 -WriteChecksums`, then, in one companion PR, copy the new `CHECKSUMS.sha256` over this file **and** bump the contract checkout `ref:` in `.github/workflows/go.yml` to the Yeetcraft commit that holds that contract. Do not hand-edit hashes. |
| Companion test needs JSON bytes | Read it through `internal/contracttest` (checksum-verified). Never commit a copied schema or example tree. |
| Sibling Yeetcraft missing | Contract tests skip locally (or point `YEETCRAFT_CONTRACT_DIR` at a checkout's `contracts/companion/v1`). CI checks out Yeetcraft `contracts/companion/v1/` read-only at the pinned commit and sets `YEETCRAFT_CONTRACT_REQUIRED=1`, so they always run there. |
| Hash mismatch | Fail the test. Do not “fix” companion copies to match local experiments. |

## What is in this directory now

- [`CANONICAL_CHECKSUMS.sha256`](./CANONICAL_CHECKSUMS.sha256) — recorded SHA-256 of canonical schemas and examples.
- This README.

There is **no** copied `schema/` or `examples/` tree here.

Verify (needs the canonical contract: a sibling Yeetcraft checkout or
`YEETCRAFT_CONTRACT_DIR`; exits 2 when neither is found unless
`-AllowMissingSibling` is passed):

```powershell
powershell -NoProfile -File scripts/verify-canonical-checksums.ps1
```

Pinned Yeetcraft validator (reported, not a companion Go/npm dependency):
`ajv-cli@5.0.0` / `ajv@8.17.1`.
