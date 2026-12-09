// vram.go — pre-flight memory estimate for a llama-server launch. It is a
// guard rail, not a promise: we size the model weights placed on the GPU
// (per tensor when the GGUF tensor table is readable, else file size × GPU
// fraction), the KV cache (only the full-attention layers, honouring K/V
// cache quantisation), a small SSM/recurrent term for hybrid models, and a
// compute-buffer allowance. If the total exceeds 90% of the GPU's total VRAM
// the caller refuses to start — that is the failure mode we saw kill the
// whole WSL distro (a runaway allocation spilling to host RAM + swap).
//
// Weights kept on the CPU (partial -ngl, MoE experts via --cpu-moe /
// --n-cpu-moe, -ot ...=CPU) are memory-mapped: what does not fit in RAM is
// paged from disk, which is slow but safe. Pinning them (mlock) or copying
// them (no mmap) beyond RAM is not, so that is refused too.
package control

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"llamaherd/schema"
	"llamaherd/store"
)

// BytesPerElement returns the storage cost of one KV element for a llama.cpp
// cache-type name (--cache-type-k/v). ok=false means "unknown, assume f16".
func BytesPerElement(cacheType string) (float64, bool) {
	switch strings.ToLower(strings.TrimSpace(cacheType)) {
	case "f32", "fp32":
		return 4.0, true
	case "f16", "fp16", "bf16":
		return 2.0, true
	case "q8_0":
		return 34.0 / 32.0, true // 1.0625
	case "q6_k":
		return 210.0 / 256.0, true // 0.8203
	case "q5_1":
		return 24.0 / 32.0, true // 0.75
	case "q5_0", "q5_k":
		return 176.0 / 256.0, true // 0.6875
	case "q4_1":
		return 20.0 / 32.0, true // 0.625
	case "q4_0", "q4_k", "iq4_nl":
		return 18.0 / 32.0, true // 0.5625
	}
	return 0, false
}

const mib = 1024.0 * 1024.0

// vramBudgetFraction is the share of total GPU memory a launch may predict.
// Above this the pre-flight refuses to start (the requested 90% rule).
const vramBudgetFraction = 0.90

// ramBudgetFraction is the share of system RAM that CPU-side weights may use
// before they are expected to page from disk (mmap) or, when pinned or
// copied (mlock / no mmap), before the start is refused.
const ramBudgetFraction = 0.85

// lazyTensorMinBytes mirrors llama.cpp's --lazy-mode auto: per-layer
// embedding tables larger than this are read from disk on demand instead of
// being kept resident (requires mmap).
const lazyTensorMinBytes = 4 << 30

// VramEstimate is the breakdown of a predicted launch footprint (all MiB,
// float so small terms survive rounding).
type VramEstimate struct {
	ModelMB   float64 // weights placed on the GPU
	KVKMB     float64
	KVVMB     float64
	SSMMB     float64 // recurrent/conv state of hybrid layers
	ComputeMB float64 // graph/compute buffer + CUDA context
	MMProjMB  float64 // vision sidecar on the GPU (unless --no-mmproj-offload)
	DraftMB   float64 // separate draft/sidecar model placed on the GPU
	// Host side: weights kept in system RAM (CPUWeightsMB) and weights read
	// from disk on demand (DiskMB, lazily loaded embedding tables).
	CPUWeightsMB float64
	DiskMB       float64
	TotalRAM     int // system RAM in MiB (0 = unknown)
	// ExpertLayersCPU is how many layers keep their MoE experts on the CPU.
	ExpertLayersCPU int
	TotalMB         float64
	TotalVram       int     // GPU total VRAM (0 = unknown)
	BudgetMB        float64 // 90% of TotalVram
	GPUPercent      float64 // TotalMB / TotalVram * 100
	Fits            bool
	Detail          string
	Warn            string // non-empty => do not start
	// RAMNote is a non-blocking warning: CPU-side weights exceed RAM and will
	// be paged from disk (slow generation).
	RAMNote string
}

// EstimateVram predicts the GPU footprint of cfg. path resolution and GGUF
// parsing are best-effort: if metadata cannot be read, only the weight cost
// (file size × GPU fraction) is reported and the result is conservative.
func EstimateVram(cfg schema.Config) VramEstimate {
	var e VramEstimate

	if cfg.Basic.Model == "" {
		e.Detail = "no model selected"
		return e
	}
	st, err := os.Stat(cfg.Basic.Model)
	if err != nil {
		e.Detail = "model file could not be read: " + err.Error()
		return e
	}

	info, metaErr := store.ReadGGUFInfo(cfg.Basic.Model)
	weightsKnown := metaErr == nil && info.KeyLength > 0 && info.FullAttentionLayers() > 0

	var w weightSplit
	var layerNote string
	if metaErr == nil && len(info.Tensors) > 0 {
		w, layerNote = splitByTensor(cfg, info)
	} else {
		modelBytes := float64(st.Size())
		if metaErr == nil && info.TotalSize > 0 {
			modelBytes = float64(info.TotalSize)
		}
		w, layerNote = splitByFraction(cfg, info, metaErr == nil, modelBytes/mib)
	}
	e.ModelMB = w.gpuMB
	e.CPUWeightsMB = w.cpuMB
	e.DiskMB = w.diskMB
	e.ExpertLayersCPU = w.expertLayersCPU

	ctx := cfg.Basic.Context
	if ctx <= 0 {
		ctx = 4096
	}
	if weightsKnown {
		fa := info.FullAttentionLayers()
		kvHeads := info.HeadCountKV
		if kvHeads <= 0 {
			kvHeads = info.HeadCount
		}
		bpeK, okK := BytesPerElement(cfg.Basic.KCache)
		if !okK {
			bpeK = 2.0
		}
		bpeV, okV := BytesPerElement(cfg.Basic.VCache)
		if !okV {
			bpeV = 2.0
		}
		e.KVKMB = float64(ctx) * float64(fa) * float64(kvHeads) * float64(info.KeyLength) * bpeK / mib
		e.KVVMB = float64(ctx) * float64(fa) * float64(kvHeads) * float64(info.ValueLength) * bpeV / mib
		// Recurrent (SSM) layers hold a context-independent state per layer.
		if info.FullAttentionInterval > 1 {
			nSSM := info.BlockCount - fa
			if nSSM > 0 && info.SSMInnerSize > 0 {
				elems := info.SSMConvKernel*info.SSMInnerSize + info.SSMStateSize*info.SSMInnerSize
				e.SSMMB = float64(nSSM) * float64(elems) * 2 / mib
			}
			if e.SSMMB < 32 {
				e.SSMMB = 32 // floor so the term is never misleadingly zero
			}
		}
	}

	// Compute/graph buffer + CUDA context. The graph scales with the batch we
	// feed it, so a flat base plus a small context term is a reasonable
	// stand-in (llama.cpp's compute buffer is not proportional to n_ctx).
	base := 512.0
	if ub := cfg.Advanced.UBatch; ub > 0 && ub < 512 {
		base = 300 + float64(ub)*0.4 // ~512 at ub=512, smaller below
	}
	e.ComputeMB = base + float64(ctx)/1024.0*2 + e.ModelMB*0.01
	// Prompt batches copy CPU-resident expert weights to the GPU one tensor
	// at a time (op offload); reserve room for the largest one.
	e.ComputeMB += w.maxCPUExpertMB

	// Vision sidecar stays on the GPU unless offloaded away.
	if cfg.Advanced.MMProj != "" && !cfg.Advanced.NoMMProjOffload {
		if mmst, err := os.Stat(cfg.Advanced.MMProj); err == nil {
			e.MMProjMB = float64(mmst.Size()) / mib
		}
	}

	// A separate draft model (--spec-draft-model) shares the GPU with the
	// target; its weights and KV are real VRAM the guard must reserve.
	if cfg.Advanced.DraftModel != "" {
		if dst, err := os.Stat(cfg.Advanced.DraftModel); err == nil {
			e.DraftMB = float64(dst.Size()) / mib
		}
	}

	// draft-mtp builds a second context on the target model's MTP (NextN)
	// layers: its weights are already counted, but it allocates its own KV
	// cache and compute buffer.
	if cfg.Advanced.SpecType == "draft-mtp" && metaErr == nil && info.NextNPredictLayers > 0 {
		e.DraftMB += mtpContextMB(cfg, info, ctx)
	}

	e.TotalMB = e.ModelMB + e.KVKMB + e.KVVMB + e.SSMMB + e.ComputeMB + e.MMProjMB + e.DraftMB
	e.TotalRAM = hostRAMMB()

	e.TotalVram = TotalVramMB()
	if e.TotalVram > 0 {
		e.BudgetMB = float64(e.TotalVram) * vramBudgetFraction
		e.GPUPercent = e.TotalMB / float64(e.TotalVram) * 100
		e.Fits = e.TotalMB <= e.BudgetMB
	} else {
		e.Fits = true // no GPU visible: nothing to guard against
	}

	attn := ""
	if weightsKnown && info.FullAttentionInterval > 1 {
		attn = fmt.Sprintf(", %d/%d layers full-attention", info.FullAttentionLayers(), info.BlockCount)
	}
	meta := layerNote + attn
	if metaErr != nil {
		meta += ", architecture could not be read (rough estimate)"
	}
	host := ""
	if e.CPUWeightsMB+e.DiskMB > 0 {
		host = fmt.Sprintf("; host: %.1f GiB weights in RAM", e.CPUWeightsMB/1024)
		if e.DiskMB > 0 {
			host += fmt.Sprintf(" + %.1f GiB read from disk", e.DiskMB/1024)
		}
		if e.TotalRAM > 0 {
			host += fmt.Sprintf(" of %.1f GiB", float64(e.TotalRAM)/1024)
		}
	}
	draft := ""
	if e.DraftMB > 0 {
		draft = fmt.Sprintf(", draft %.2f", e.DraftMB/1024)
	}
	e.Detail = fmt.Sprintf("estimated VRAM %.1f GiB / %.1f GiB (%.0f%%) [model %.1f, KV %.2f+%.2f, SSM %.2f, compute %.2f%s; %s%s]",
		e.TotalMB/1024, float64(e.TotalVram)/1024, e.GPUPercent,
		e.ModelMB/1024, e.KVKMB/1024, e.KVVMB/1024, e.SSMMB/1024, e.ComputeMB/1024, draft, meta, host)

	if !e.Fits {
		fix := "lower the GPU layer count (-ngl)"
		if metaErr == nil && info.IsMoE() {
			fix = "keep more MoE expert layers on the CPU (--n-cpu-moe)"
		}
		e.Warn = fmt.Sprintf("start blocked: estimated VRAM %.1f GiB, card's 90%% budget %.1f GiB (total %.1f GiB). Reduce the context and/or the q4 KV cache, or %s.",
			e.TotalMB/1024, e.BudgetMB/1024, float64(e.TotalVram)/1024, fix)
	}
	if e.TotalRAM > 0 {
		ramBudget := float64(e.TotalRAM) * ramBudgetFraction
		switch {
		case e.CPUWeightsMB <= ramBudget:
		case cfg.Advanced.Mlock || cfg.Advanced.NoMmap:
			if e.Warn == "" {
				e.Warn = fmt.Sprintf("start blocked: %.1f GiB of CPU-side weights would be pinned or copied into RAM (mlock / no mmap), but %.0f%% of system RAM is %.1f GiB. Turn off mlock and no-mmap so they are paged from disk.",
					e.CPUWeightsMB/1024, ramBudgetFraction*100, ramBudget/1024)
			}
		default:
			e.RAMNote = fmt.Sprintf("%.1f GiB of CPU-side weights exceed %.0f%% of system RAM (%.1f GiB); the rest is paged from disk on demand, so generation will be slow.",
				e.CPUWeightsMB/1024, ramBudgetFraction*100, ramBudget/1024)
		}
	}
	return e
}

// mtpContextMB is the VRAM of the draft-mtp context: a KV cache for the
// NextN layers (draft cache types, else the main ones) and a compute buffer.
// The buffer term is fitted to measurements on Qwen4-35B-A3B (+524 MiB at 8k,
// +774 MiB at 51k context) with a little headroom.
func mtpContextMB(cfg schema.Config, info store.GGUFInfo, ctx int) float64 {
	kvHeads := info.HeadCountKV
	if kvHeads <= 0 {
		kvHeads = info.HeadCount
	}
	bpe := func(draft, main string) float64 {
		if b, ok := BytesPerElement(draft); ok {
			return b
		}
		if b, ok := BytesPerElement(main); ok {
			return b
		}
		return 2.0
	}
	perToken := float64(info.NextNPredictLayers*kvHeads) *
		(float64(info.KeyLength)*bpe(cfg.Advanced.DraftTypeK, cfg.Basic.KCache) +
			float64(info.ValueLength)*bpe(cfg.Advanced.DraftTypeV, cfg.Basic.VCache))
	kv := float64(ctx) * perToken / mib
	return kv + 512 + float64(ctx)/1024*5
}

// weightSplit is where a launch places the model weights (MiB).
type weightSplit struct {
	gpuMB, cpuMB, diskMB float64
	maxCPUExpertMB       float64 // largest expert tensor left on the CPU
	expertLayersCPU      int
}

// gpuLayerCount maps the -ngl field to llama.cpp's n_gpu_layers; all=true for
// "all"/"auto"/empty/negative (everything offloaded).
func gpuLayerCount(cfg schema.Config) (n int, all bool) {
	gl := strings.TrimSpace(strings.ToLower(cfg.Basic.GPULayers))
	if gl == "" || gl == "all" || gl == "auto" {
		return 0, true
	}
	v, err := strconv.Atoi(gl)
	if err != nil || v < 0 {
		return 0, true
	}
	return v, false
}

// cpuOverride is one "-ot <regex>=CPU" rule.
type cpuOverride struct{ re *regexp.Regexp }

// cpuOverrides parses the -ot rules whose buffer type is the CPU.
func cpuOverrides(spec string) []cpuOverride {
	var out []cpuOverride
	for _, rule := range strings.Split(spec, ",") {
		i := strings.LastIndex(rule, "=")
		if i < 0 || !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(rule[i+1:])), "CPU") {
			continue
		}
		if re, err := regexp.Compile(rule[:i]); err == nil {
			out = append(out, cpuOverride{re: re})
		}
	}
	return out
}

// splitByTensor places each tensor the way llama.cpp does: the input
// embeddings stay on the CPU; with n = n_gpu_layers, layers il >= n_layer+1-n
// and the output head (when n >= 1) go to the GPU; --cpu-moe, --n-cpu-moe and
// -ot ...=CPU then pull matching tensors back to the CPU.
func splitByTensor(cfg schema.Config, info store.GGUFInfo) (weightSplit, string) {
	var w weightSplit
	nLayer := info.BlockCount
	n, all := gpuLayerCount(cfg)
	if all || n > nLayer+1 {
		n = nLayer + 1
	}
	gpuStart := nLayer + 1 - n
	outputOnGPU := n >= 1
	overrides := cpuOverrides(cfg.Advanced.OverrideTensor)
	lazy := !cfg.Advanced.NoMmap
	adv := cfg.Advanced
	expertCPULayers := map[int]bool{}

	for _, t := range info.Tensors {
		mb := float64(t.Bytes) / mib
		il := store.TensorLayer(t.Name)
		var onGPU bool
		switch {
		case strings.HasSuffix(t.Name, "token_embd.weight"):
			onGPU = false // input layer: always on the CPU
			if lazy && t.Bytes > lazyTensorMinBytes && strings.Contains(t.Name, "per_layer") {
				w.diskMB += mb
				continue
			}
		case il >= 0:
			onGPU = il >= gpuStart
		default:
			onGPU = outputOnGPU
		}
		expert := store.IsExpertTensor(t.Name)
		if onGPU && expert && (adv.CPUMoE || (il >= 0 && il < adv.NCPUMoE)) {
			onGPU = false
		}
		if onGPU {
			for _, o := range overrides {
				if o.re.MatchString(t.Name) {
					onGPU = false
					break
				}
			}
		}
		if onGPU {
			w.gpuMB += mb
			continue
		}
		w.cpuMB += mb
		if expert {
			expertCPULayers[il] = true
			if mb > w.maxCPUExpertMB {
				w.maxCPUExpertMB = mb
			}
		}
	}
	w.expertLayersCPU = len(expertCPULayers)

	note := "all layers on GPU"
	if n < nLayer+1 {
		note = fmt.Sprintf("-ngl=%d/%d", n, nLayer)
	}
	if info.IsMoE() && w.expertLayersCPU > 0 {
		note += fmt.Sprintf(", MoE experts of %d/%d layers on CPU", w.expertLayersCPU, nLayer)
	}
	return w, note
}

// splitByFraction is the fallback when the tensor table is unknown: the GPU
// share follows -ngl, -ot CPU rules subtract dense FFN tensors and the MoE
// flags subtract an expert share of each layer.
func splitByFraction(cfg schema.Config, info store.GGUFInfo, haveInfo bool, modelMB float64) (weightSplit, string) {
	var w weightSplit
	gpuFrac, note := gpuLayerFraction(cfg)
	w.gpuMB = modelMB * gpuFrac
	if haveInfo {
		w.gpuMB -= overrideCPUMB(cfg.Advanced.OverrideTensor, info.BlockCount, modelMB)
		if info.IsMoE() && info.BlockCount > 0 {
			// Routed experts dominate an MoE layer's weights.
			const expertShare = 0.9
			layers := min(cfg.Advanced.NCPUMoE, info.BlockCount)
			if cfg.Advanced.CPUMoE {
				layers = info.BlockCount
			}
			w.gpuMB -= modelMB * expertShare * gpuFrac * float64(layers) / float64(info.BlockCount)
			w.expertLayersCPU = layers
		}
	}
	if w.gpuMB < 0 {
		w.gpuMB = 0
	}
	w.cpuMB = modelMB - w.gpuMB
	return w, note
}

// gpuLayerFraction maps the -ngl field ("all", a number, empty) to the share
// of weights expected on the GPU, plus a short note for the detail line.
func gpuLayerFraction(cfg schema.Config) (float64, string) {
	gl := strings.TrimSpace(strings.ToLower(cfg.Basic.GPULayers))
	if gl == "" || gl == "all" || gl == "auto" {
		return 1.0, "all layers on GPU"
	}
	n, err := strconv.Atoi(gl)
	if err != nil || n < 0 {
		return 1.0, "-ngl=" + gl
	}
	layers := 0
	if info, err := store.ReadGGUFInfo(cfg.Basic.Model); err == nil {
		layers = info.BlockCount
	}
	if layers <= 0 {
		return 1.0, fmt.Sprintf("-ngl=%d", n)
	}
	frac := float64(n) / float64(layers)
	if frac > 1 {
		frac = 1
	}
	return frac, fmt.Sprintf("-ngl=%d/%d", n, layers)
}

// SafeContext returns the largest context (in 1024-token steps) that still
// passes the VRAM guard for cfg with its current -ngl. It never exceeds the
// model's trained context or desired, and returns desired unchanged when no GPU
// is visible (there is nothing to guard).
func SafeContext(cfg schema.Config, desired int) int {
	if desired <= 0 {
		desired = 32768
	}
	if info, err := store.ReadGGUFInfo(cfg.Basic.Model); err == nil && info.ContextLength > 0 && desired > info.ContextLength {
		desired = info.ContextLength
	}
	if TotalVramMB() <= 0 {
		return desired
	}
	for ctx := desired; ctx >= 2048; ctx -= 1024 {
		c := cfg
		c.Basic.Context = ctx
		if EstimateVram(c).Fits {
			return ctx
		}
	}
	return 2048
}

// FitPreset adjusts a preset to the current machine: pick the largest context
// that fits with all layers on the GPU, then use the largest -ngl that still
// fits at that context. This replaces hardcoded "51200 context + all layers"
// presets that force a tiny GPU offload on smaller cards.
//
// A mixture-of-experts model keeps every layer on the GPU instead and moves
// just enough layers' experts to the CPU (--n-cpu-moe): attention and shared
// weights run on the GPU, only the sparse expert matmuls on the CPU.
func FitPreset(cfg schema.Config, desiredContext int) schema.Config {
	c := cfg
	if info, err := store.ReadGGUFInfo(c.Basic.Model); err == nil && info.IsMoE() && TotalVramMB() > 0 {
		m := c
		m.Basic.GPULayers = "all"
		m.Advanced.CPUMoE = false
		m.Basic.Context = desiredContext
		if m.Basic.Context <= 0 {
			m.Basic.Context = 32768
		}
		if info.ContextLength > 0 && m.Basic.Context > info.ContextLength {
			m.Basic.Context = info.ContextLength
		}
		if n := SafeNCPUMoE(m); n >= 0 {
			m.Advanced.NCPUMoE = n
			return m
		}
		// Even with every expert on the CPU the context does not fit:
		// shrink it first, then bring back as many experts as fit.
		m.Advanced.NCPUMoE = info.BlockCount
		m.Basic.Context = SafeContext(m, m.Basic.Context)
		if n := SafeNCPUMoE(m); n >= 0 {
			m.Advanced.NCPUMoE = n
			return m
		}
	}
	c.Basic.Context = SafeContext(c, desiredContext)
	if ngl := SafeGpuLayers(c); ngl >= 0 {
		c.Basic.GPULayers = strconv.Itoa(ngl)
	}
	return c
}

// SafeGpuLayers returns the largest -ngl (0..layers) whose launch estimate
// stays within the budget, or -1 when it cannot be determined (no GPU, or the
// model metadata is unreadable). A value equal to the model's layer count
// means "everything fits on the GPU".
func SafeGpuLayers(cfg schema.Config) int {
	if TotalVramMB() <= 0 {
		return -1
	}
	info, err := store.ReadGGUFInfo(cfg.Basic.Model)
	if err != nil || info.BlockCount <= 0 {
		return -1
	}
	for ngl := info.BlockCount; ngl >= 0; ngl-- {
		c := cfg
		c.Basic.GPULayers = strconv.Itoa(ngl)
		if EstimateVram(c).Fits {
			return ngl
		}
	}
	return -1
}

// SafeNCPUMoE returns the smallest --n-cpu-moe (0..layers) whose launch
// estimate stays within the budget at cfg's context and -ngl, or -1 when even
// all experts on the CPU do not fit (or it cannot be determined).
func SafeNCPUMoE(cfg schema.Config) int {
	if TotalVramMB() <= 0 {
		return -1
	}
	info, err := store.ReadGGUFInfo(cfg.Basic.Model)
	if err != nil || info.BlockCount <= 0 || !info.IsMoE() {
		return -1
	}
	for n := 0; n <= info.BlockCount; n++ {
		c := cfg
		c.Advanced.CPUMoE = false
		c.Advanced.NCPUMoE = n
		if EstimateVram(c).Fits {
			return n
		}
	}
	return -1
}

// vramProbe, when non-nil, replaces the provider query (tests only).
var vramProbe func() int

// TotalVramMB reports the active provider's total GPU memory in MiB (0 when no
// provider is available). Cached by ActiveGPU so a UI keystroke storm cannot
// fork a process per key.
func TotalVramMB() int {
	if f := vramProbe; f != nil {
		return f()
	}
	return ActiveGPU().TotalVRAMMB()
}

// ramProbe, when non-nil, replaces the system RAM query (tests only).
var ramProbe func() int

// hostRAMMB is TotalRAMMB, overridable in tests.
func hostRAMMB() int {
	if f := ramProbe; f != nil {
		return f()
	}
	return TotalRAMMB()
}

// overrideCPUMB estimates the weight MiB moved to the CPU by -ot rules whose
// target is CPU. Each layer's FFN is ~65% of its bytes, split over 3 tensors.
func overrideCPUMB(spec string, layers int, modelMB float64) float64 {
	if spec == "" || layers <= 0 {
		return 0
	}
	perTensor := modelMB * 0.65 / float64(layers) / 3
	var total float64
	for _, rule := range strings.Split(spec, ",") {
		i := strings.LastIndex(rule, "=")
		if i < 0 || !strings.EqualFold(strings.TrimSpace(rule[i+1:]), "CPU") {
			continue
		}
		re, err := regexp.Compile(rule[:i])
		if err != nil {
			continue
		}
		for l := 0; l < layers; l++ {
			for _, t := range []string{"ffn_up", "ffn_gate", "ffn_down"} {
				if re.MatchString(fmt.Sprintf("blk.%d.%s.weight", l, t)) {
					total += perTensor
				}
			}
		}
	}
	return total
}
