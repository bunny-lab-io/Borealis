# Agent utilities

Use existing tools before creating a reusable utility. Prefer a standard-library implementation for recurring work. Keep each utility independent of installation, packaging and production runtime. Document its inputs, output, exit status and limits. Include focused tests. Keep generated files, caches, credentials, logs and evidence outside tracked source.

## Validate instruction routing

From the repository root, run these read-only checks.

```sh
python3 -B .agents/tools/check-instructions.py
python3 -B .agents/tools/test-check-instructions.py
```

The checker reports raw root bytes, verifies relative inline Markdown file links and requires direct root references to instruction modules. Use simple inline links with percent-encoded spaces. It skips external URLs, heading fragments and future native skills. It does not test network availability or emulate Codex. The default ceiling is 32768 bytes. Use `--max-bytes` for the project budget available to the root. Status 0 means valid, 1 means invalid files, routes or size and 2 means invalid CLI usage. Tests use temporary fixtures in the selected temporary directory.
