# Companion v1 derived-fixture drift strategy

> **Status:** Phase 1 Validate notes, updated for the Phase 4 read-at-test-time approach — not a second contract

Yeetcraft owns the canonical ingest contract. This repository records how
later tests may use **derived** copies without forking the protocol.

| Item | Location |
| ---- | -------- |
| Canonical files | Yeetcraft [`contracts/companion/v1/schema/`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/tree/dev/contracts/companion/v1/schema), [`examples/`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/tree/dev/contracts/companion/v1/examples) |
| Canonical checksum set | [Yeetcraft `contracts/companion/v1/CHECKSUMS.sha256`](https://github.com/Nikolaj-Hvitfeldt/Yeetcraft/blob/dev/contracts/companion/v1/CHECKSUMS.sha256) |
| Recorded companion copy of that set | [`../testdata/contract/v1/CANONICAL_CHECKSUMS.sha256`](../testdata/contract/v1/CANONICAL_CHECKSUMS.sha256) |
| Verify script | [`../scripts/verify-canonical-checksums.ps1`](../scripts/verify-canonical-checksums.ps1) |
| Producer review | [`CONTRACT_V1_WP1_REVIEW.md`](./CONTRACT_V1_WP1_REVIEW.md) |

Do not copy `CONTRACT.md` or JSON Schema into this repo as an edited source.

## Phase 4: read-at-test-time, no copies

Phase 4 chose to **read** canonical files at test time instead of
materializing derived copies, so nothing under `testdata/contract/v1/derived/`
exists or is committed.

- `internal/contracttest` finds the contract through `YEETCRAFT_CONTRACT_DIR`
  or a sibling `Yeetcraft/` / `yeetcraft/` directory (walking up, so git
  worktrees work), requires the canonical `CHECKSUMS.sha256` to equal the
  recorded file, and verifies every file it reads against its recorded digest.
- A small test-only JSON Schema validator (no new dependency) checks the exact
  keyword subset the canonical schemas use and rejects any other keyword. A
  self-test proves it agrees with ajv on every canonical fixture.
- CI (`.github/workflows/go.yml`) sparse-checks out Yeetcraft
  `contracts/companion/v1/` read-only at a **pinned Yeetcraft commit** and sets
  `YEETCRAFT_CONTRACT_REQUIRED=1` so a missing or drifted contract fails CI.
  Without a checkout and without that variable, contract tests skip. A
  sibling checkout at a different commit fails them; point
  `YEETCRAFT_CONTRACT_DIR` at the pinned commit instead. How to
  bump the pin together with the recorded checksums:
  [`testdata/contract/v1/README.md`](../testdata/contract/v1/README.md).
- The old line-ending mismatch for `examples/error/invalid-json.txt` was fixed
  upstream in Yeetcraft#14 (`contracts/** text eol=lf`). The verifier still
  tolerates a line-ending-only difference; content changes still fail.

Still deferred: running Yeetcraft `validate-contract.ps1` (ajv) from companion
CI.
