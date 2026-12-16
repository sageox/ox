# Attest publish action

Publish a frozen Attest run to SageOx from GitHub Actions. The action installs the ox release you pin, verifies it against that release's checksums, and runs `ox attest publish`.

## Usage

The job that runs your suite holds no token. A separate `publish` job, in an environment limited to `main`, downloads the export and publishes it.

```yaml
jobs:
  acceptance:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - run: ./run-acceptance.sh --export attest-export
      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: attest-export
          path: attest-export

  publish:
    needs: acceptance
    if: github.ref == 'refs/heads/main'
    runs-on: ubuntu-latest
    environment: attest-publish
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: attest-export
          path: attest-export
      - uses: sageox/ox/actions/attest-publish@<commit-sha> # pin a full commit SHA
        with:
          export: attest-export
          token: ${{ secrets.SAGEOX_TOKEN }}
          ox-version: 0.29.0
```

The checkout gives ox the committed `.sageox/config.json`, which names your repository.

## Inputs and outputs

| Input | Default | Meaning |
|---|---|---|
| `export` | required | Frozen Attest export directory |
| `token` | `''` | SageOx token. Empty skips with a notice and exits 0 |
| `ox-version` | required | Exact ox release, such as `0.29.0` |
| `out` | `$RUNNER_TEMP/attest-publication-<hash of export path>` | ZIP and resume journal. The default is per export **path**: a new export written to a path already published in this job needs its own `out` |
| `timeout` | `10m` | Bound on the whole publish |
| `working-directory` | `.` | Checkout root holding `.sageox/config.json` |

Outputs: `status`, `run-id` and `url`. `status` is `skipped` when no token was given.

## Exit codes

| Code | Meaning | Retry? |
|---|---|---|
| 0 | Published, or skipped for want of a token | No need |
| 1 | Not published: network, sign-in, timeout, or install failure | Yes |
| 1 | The run ended `deleted` (`status` output) | No: the same `out` returns the same deleted run |
| 2 | An input is invalid | Fix the input |
| 3 | SageOx rejected the run; diagnostics are in the step summary | No: same bytes, same answer |

To keep publishing advisory, set `continue-on-error: true` on the step.

<details>
<summary>Security notes and non-production endpoints</summary>

- The token reaches ox only as `SAGEOX_TOKEN`, never on a command line or in the summary.
- Inputs reach the script through environment variables, never interpolated into it.
- A checksum mismatch stops the install before anything is extracted.
- `SAGEOX_TOKEN` is bound to production unless `SAGEOX_ENDPOINT` is set. For another endpoint, set `SAGEOX_ENDPOINT` in the step's `env`.
- Requires ox 0.29.0 or later, the first release with `--timeout`.

</details>
