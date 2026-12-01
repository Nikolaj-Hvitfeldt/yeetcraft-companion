# Release note template (desktop app)

Copy into the GitHub release. Fill every `<…>`; delete sections that do not
apply. Build with `scripts/build-desktop.ps1` from a clean tree at the tagged
commit and attach the installer, the executable, and `SHA256SUMS.txt`.

```markdown
## Yeetcraft Companion <version>

Windows 10/11, 64-bit. Built from <commit SHA> (`git tag v<version>`).

### Compatibility
- Ingest schema: v1 (`POST /api/companion/v1/deaths/batch`).
- Requires a Yeetcraft backend with companion ingest enabled
  (`COMPANION_API_KEY` set, ingest migration applied). Tested against
  Yeetcraft <commit or release>.
- Local database schema: v<N> (migrates automatically; downgrading to an older
  companion is not supported).

### What changed
- <user-visible change>
- <fix>

### Install / upgrade
- Run `yeetcraft-companion-desktop-amd64-installer.exe`. It installs for the
  current user only (no administrator prompt) and closes a running companion
  first. Upgrades keep settings, the stored key, and every captured death,
  including ones not uploaded yet.
- The installer is not code-signed: Windows SmartScreen shows "Windows
  protected your PC" → More info → Run anyway.
- Check the download: `Get-FileHash <file>` must match `SHA256SUMS.txt`.

### Known issues
- <issue, or "None known.">

### Checksums (SHA-256)
<paste SHA256SUMS.txt>
```

Checklist before publishing:

- [ ] `wails.json` `info.productVersion` bumped; tag matches it.
- [ ] `scripts/verify.ps1` and the Desktop build workflow are green on the tag.
- [ ] Upgrade from the previous release tested with pending uploads and an
      active or abandoned run (plan §13).
- [ ] Clean-machine install checked, once the installer is shared beyond the
      owner's PC ([PHASE_6_DESKTOP.md](PHASE_6_DESKTOP.md#clean-machine-test-waived-for-now)).
