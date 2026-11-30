# forgevo output fixture

One golden ForgeSandbox output tree, held as data for tests. Nothing in production code reads
this directory; `pkg/modelforger/forgevo_output_fixture_test.go` validates it with
`ValidateDispatchManifest`, `ValidateSolution`, and `ValidateTrace`, and
`pkg/modelmanager/ingest/ingest_test.go` runs the ingest acceptance rules (`walkForgeOutput`,
`preScanForgeOutput`, the file and byte bounds, and the passing-report requirement) over it.

## Provenance

This tree is **synthetic; produced by no forgevo release**. The forgevo repository has no release
yet, so the fixture was written by hand to the shape its validators demand. When forgevo
publishes a release, the forgevo repository refreshes this fixture from a real run and opens the
pull request that updates it; this synthetic tree is then replaced by that output.

## Schema versions

The fixture targets `gpustack-forge-dispatch/v1` (dispatch-manifest.json) and
`gpustack-forge-verification/v1` (verification-report.json), as defined in
`pkg/modelforger/schema.go`. The solution and trace files follow the FlashInfer Trace Schema
objects (`Solution`, `Trace`) of the same file. One kernel entry is forged:
`rmsnorm` with `hidden_size=4096` for vLLM 0.8.5 on NVIDIA `sm_90a`.

## Layout

The tree splits the way the sandbox volumes split it. In a live ForgeSandbox the runner writes
`forge-output/` and the forge-verifier writes `verification-report.json` into the separate
`forge-verified` volume; the fixture keeps both volumes so the ingest rules run against the
same shape:

- `forge-output/dispatch-manifest.json` — the kernel index at the output root.
- `forge-output/solutions/rmsnorm_v1.json` — the solution metadata.
- `forge-output/traces/rmsnorm_v1.json` — the passing evaluation record.
- `forge-output/kernels/rmsnorm_v1/kernel.py` — the Triton kernel source.
- `forge-verified/verification-report.json` — the passing report; its `dispatchManifestDigest`
  is the SHA-256 of the dispatch-manifest.json bytes above.

## Regenerating

The tree is deterministic; this script rewrites it byte for byte (run it from the repository
root):

```sh
bash pkg/modelforger/testdata/forgevo-output/generate.sh
```

`generate.sh` (beside this README) is that script: it derives the LocalKernelKey signature hash
the same way `pkg/modelkernelkey` does, writes the four output files, and only then computes the
dispatch-manifest digest that the verification report pins.
