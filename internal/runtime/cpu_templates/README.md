Custom CPU templates for Firecracker, used by `../cpu_config.go`.

- `SPR_TO_T2_*.json` and `GNR_TO_T2_*.json` are Firecracker's, unchanged:
  `tests/data/custom_cpu_templates` of v1.19.0. Copyright Amazon.com, Inc. or its
  affiliates, Apache License 2.0.
- `AMD_TO_ZEN3.json` is Safepit's. It keeps, of each register with CPU features,
  the bits that a guest has on Milan in Firecracker's
  `tests/data/cpu_template_helper/fingerprint_AMD_MILAN_{6.1,6.18}host.json`,
  and sets the signature of Milan. Applied to `fingerprint_AMD_GENOA_*`, what is
  left that differs from Milan is the caches, the TLBs and the physical address
  size (and `IBRS` in leaf 7 on a 6.18 host, which Milan has on 6.1).
