# VRAM pre-flight guard

A runaway GPU allocation can take down a WSL distro or the whole desktop, so every start
(GUI, `open`, `POST /open`) is checked first: if the predicted GPU footprint exceeds
**90 % of total VRAM** (`vramBudgetFraction` in `control/vram.go`) the server is **not
started**. The log gets the full breakdown and the UI shows a banner; the CLI/API return
the same error.

## The estimate

`control/vram.go` adds up:

- **weights** on the GPU, per tensor from the GGUF tensor table (all parts of a multi-part
  model): the input embeddings stay on the CPU, `-ngl n` offloads the output head and the
  last `n-1` layers, and `--cpu-moe`, `--n-cpu-moe N` (routed experts of the first `N`
  layers) and `-ot <regex>=CPU` pull matching tensors back to the CPU. Per-layer embedding
  tables over 4 GiB are read from disk on demand (`--lazy-mode auto`, needs mmap). If the
  tensor table cannot be read the estimate falls back to file size × `-ngl` share,
- **KV cache**: context × full-attention layers × KV heads × head dim × bytes/element of
  `kCache`/`vCache`. Hybrid models (`full_attention_interval`) only cache a fraction of layers,
- **recurrent (SSM) state** of hybrid layers,
- a **compute buffer** allowance (grows with `ubatch` and context, plus the largest expert
  tensor left on the CPU: prompt batches copy it to the GPU),
- the **mmproj** sidecar (unless `--no-mmproj-offload`) and a separate **draft model**,
- the **MTP draft context** of `--spec-type draft-mtp`: KV for the NextN layers plus a
  compute buffer (~512 MiB + 5 MiB per 1k context; fitted to measurements).

Layer and head counts are read from the GGUF header (`store/gguf.go`); if that fails the
result falls back to a conservative file-size estimate. With no NVIDIA GPU visible nothing
is blocked. It is a safety net, not an exact prediction.

When a model has no preset, `SafeGpuLayers` picks the largest `-ngl` that fits, so
synthesized defaults start without tuning. For mixture-of-experts models `SafeNCPUMoE`
keeps every layer on the GPU and picks the smallest `--n-cpu-moe` that fits instead.

## Host RAM

Weights left on the CPU are memory-mapped. If they exceed 85 % of system RAM the form shows
a warning: the rest is paged from disk, which works but makes generation slow. With
`mlock` or `no mmap` (pinned or copied into RAM) the same case **blocks** the start.

## If a start is refused

Lower `basic.context`, set the KV cache to `q8_0`/`q4_0`, or reduce `basic.gpuLayers`.
For a mixture-of-experts model raise `advanced.nCpuMoe` instead (or press auto-fit).

## Testing without a GPU

`internal/ggufgen` writes tiny synthetic GGUF headers (with sparse padding for realistic
sizes) and `control.SetTotalVramForTesting` fakes the card size — see `control/vram_test.go`.
