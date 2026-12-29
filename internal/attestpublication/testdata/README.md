# Attest publication fixtures

`attest-export/` is a frozen export written by Attest's own exporter, not by
hand: run.json, screens.json, the report, screenshots, and the OAuth sign-in logs
Attest's subprocess recorder writes (metadata, client registration, token
response), for one scenario on two devices. `TestPublishesTheExportAttestWrites` publishes it end to end.

- **Written by:** `@sageox/attest` 0.5.1 (main at the ADR-009 merge).
- **Refresh it** whenever Attest changes what it exports. In the Attest repo:
  `ATTEST_GOLDEN_EXPORT_OUT=<dir> pnpm vitest run tests/publication/golden-export.test.ts`,
  then replace `attest-export/` with `<dir>`.

Why it exists: ox's publish checks once refused every real export, for its
screens.json and for OAuth's own field names, while passing on a hand-written
export that had neither.
