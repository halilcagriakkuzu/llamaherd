package control

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"llamaherd/internal/ggufgen"
	"llamaherd/schema"
)

const (
	moeLayers   = 40
	moeAttnMB   = 50
	moeExpertMB = 90 // per expert tensor; three per layer
	moeEmbdMB   = 300
	moeOutMB    = 300
	moePLEMB    = 10 << 10 // per-layer embedding table in part 2, lazily read
)

// synthMoE writes a two-part MoE model shaped like Qwen4-35B-A3B: attention
// and routed experts per layer, token embeddings, an output head and a huge
// per-layer embedding table in the second part.
func synthMoE(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	var ts []ggufgen.Tensor
	ts = append(ts, ggufgen.Tensor{Name: "token_embd.weight", Bytes: moeEmbdMB << 20})
	for l := 0; l < moeLayers; l++ {
		ts = append(ts, ggufgen.Tensor{Name: fmt.Sprintf("blk.%d.attn_q.weight", l), Bytes: moeAttnMB << 20})
		for _, e := range []string{"gate", "up", "down"} {
			ts = append(ts, ggufgen.Tensor{Name: fmt.Sprintf("blk.%d.ffn_%s_exps.weight", l, e), Bytes: moeExpertMB << 20})
		}
	}
	ts = append(ts, ggufgen.Tensor{Name: "output.weight", Bytes: moeOutMB << 20})
	first, err := ggufgen.Write(filepath.Join(dir, "moe-00001-of-00002.gguf"), ggufgen.Spec{
		Arch: "qwen4exp", Layers: moeLayers, Heads: 16, KVHeads: 2, KeyLen: 256, ValueLen: 256,
		FullAttentionInterval: 4, ContextLength: 262144, ExpertCount: 256, ExpertUsedCount: 8,
		Tensors: ts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ggufgen.Write(filepath.Join(dir, "moe-00002-of-00002.gguf"), ggufgen.Spec{
		Tensors: []ggufgen.Tensor{{Name: "per_layer_token_embd.weight", Bytes: moePLEMB << 20}},
	}); err != nil {
		t.Fatal(err)
	}
	return first
}

func fakeRAM(t *testing.T, mb int) {
	t.Helper()
	t.Cleanup(SetTotalRAMForTesting(mb))
}

func near(got, want float64) bool { return got > want-1 && got < want+1 }

func TestEstimateMoEPlacement(t *testing.T) {
	model := synthMoE(t)
	fakeGPU(t, 65536)
	fakeRAM(t, 65536)
	layer := float64(moeAttnMB + 3*moeExpertMB)

	cases := []struct {
		name          string
		mod           func(*schema.Config)
		gpuMB, cpuMB  float64
		expertLayers  int
		wantDiskMB    float64
		wantNoteMatch string
	}{
		{"all on GPU", func(*schema.Config) {}, moeLayers*layer + moeOutMB, moeEmbdMB, 0, moePLEMB, "all layers on GPU"},
		{"cpu-moe", func(c *schema.Config) { c.Advanced.CPUMoE = true },
			moeLayers*moeAttnMB + moeOutMB, moeEmbdMB + moeLayers*3*moeExpertMB, moeLayers, moePLEMB, "MoE experts of 40/40"},
		{"n-cpu-moe 10", func(c *schema.Config) { c.Advanced.NCPUMoE = 10 },
			moeLayers*layer + moeOutMB - 10*3*moeExpertMB, moeEmbdMB + 10*3*moeExpertMB, 10, moePLEMB, "MoE experts of 10/40"},
		{"-ot exps=CPU", func(c *schema.Config) { c.Advanced.OverrideTensor = `\.ffn_.*_exps\.=CPU` },
			moeLayers*moeAttnMB + moeOutMB, moeEmbdMB + moeLayers*3*moeExpertMB, moeLayers, moePLEMB, ""},
		// n_gpu_layers=20 offloads the output head plus layers 21..39.
		{"-ngl 20", func(c *schema.Config) { c.Basic.GPULayers = "20" },
			19*layer + moeOutMB, moeEmbdMB + 21*layer, 21, moePLEMB, "-ngl=20/40"},
		// Without mmap the lazy per-layer table is loaded into RAM.
		{"no mmap", func(c *schema.Config) { c.Advanced.NoMmap = true },
			moeLayers*layer + moeOutMB, moeEmbdMB + moePLEMB, 0, 0, ""},
	}
	for _, tc := range cases {
		cfg := baseCfg(model)
		tc.mod(&cfg)
		e := EstimateVram(cfg)
		if !near(e.ModelMB, tc.gpuMB) || !near(e.CPUWeightsMB, tc.cpuMB) || !near(e.DiskMB, tc.wantDiskMB) {
			t.Errorf("%s: gpu %.0f cpu %.0f disk %.0f, want %.0f / %.0f / %.0f",
				tc.name, e.ModelMB, e.CPUWeightsMB, e.DiskMB, tc.gpuMB, tc.cpuMB, tc.wantDiskMB)
		}
		if e.ExpertLayersCPU != tc.expertLayers {
			t.Errorf("%s: expert layers on CPU = %d, want %d", tc.name, e.ExpertLayersCPU, tc.expertLayers)
		}
		if tc.wantNoteMatch != "" && !strings.Contains(e.Detail, tc.wantNoteMatch) {
			t.Errorf("%s: detail %q lacks %q", tc.name, e.Detail, tc.wantNoteMatch)
		}
	}
}

func TestEstimateMoEReservesExpertStaging(t *testing.T) {
	model := synthMoE(t)
	fakeGPU(t, 65536)
	fakeRAM(t, 65536)
	cfg := baseCfg(model)
	gpuOnly := EstimateVram(cfg).ComputeMB
	cfg.Advanced.NCPUMoE = 1
	// The 1%-of-GPU-weights term shrinks by the three moved tensors.
	if got := EstimateVram(cfg).ComputeMB; got < gpuOnly+moeExpertMB-3*moeExpertMB*0.01-1 {
		t.Errorf("compute buffer %.0f should reserve one %d MiB expert tensor over %.0f", got, moeExpertMB, gpuOnly)
	}
}

func TestFitPresetMoE(t *testing.T) {
	model := synthMoE(t)
	fakeRAM(t, 65536)
	fakeGPU(t, 12288) // ~12.9 GiB of GPU weights do not fit a 12 GiB card
	cfg := baseCfg(model)
	if EstimateVram(cfg).Fits {
		t.Fatal("test setup: the whole model must not fit")
	}
	fitted := FitPreset(cfg, 32768)
	if fitted.Basic.GPULayers != "all" || fitted.Basic.Context != 32768 {
		t.Errorf("MoE fit should keep all layers and the context: ngl %s ctx %d", fitted.Basic.GPULayers, fitted.Basic.Context)
	}
	n := fitted.Advanced.NCPUMoE
	if n <= 0 || n >= moeLayers || !EstimateVram(fitted).Fits {
		t.Fatalf("n-cpu-moe = %d (fits=%v)", n, EstimateVram(fitted).Fits)
	}
	fitted.Advanced.NCPUMoE = n - 1
	if EstimateVram(fitted).Fits {
		t.Errorf("n-cpu-moe %d is not the smallest that fits", n)
	}

	// A card too small even for the non-expert weights at 32k: the context
	// shrinks and the experts go to the CPU.
	fakeGPU(t, 4096)
	small := FitPreset(cfg, 32768)
	if !EstimateVram(small).Fits && SafeNCPUMoE(small) >= 0 {
		t.Errorf("small card fit does not fit: %+v", small)
	}
}

func TestEstimateMoERAM(t *testing.T) {
	model := synthMoE(t)
	fakeGPU(t, 65536)
	fakeRAM(t, 8192) // experts (~10.5 GiB) exceed 85% of 8 GiB
	cfg := baseCfg(model)
	cfg.Advanced.CPUMoE = true
	e := EstimateVram(cfg)
	if e.Warn != "" || e.RAMNote == "" {
		t.Errorf("mmap'd experts beyond RAM page from disk (note, no block): warn=%q note=%q", e.Warn, e.RAMNote)
	}
	cfg.Advanced.Mlock = true
	if e := EstimateVram(cfg); !strings.Contains(e.Warn, "mlock") {
		t.Errorf("pinning more weights than RAM must be refused: %q", e.Warn)
	}
	cfg.Advanced.Mlock = false
	cfg.Advanced.NoMmap = true
	if e := EstimateVram(cfg); e.Warn == "" {
		t.Error("copying more weights than RAM (no mmap) must be refused")
	}
}

func TestCheckConfigMoE(t *testing.T) {
	fakeGPU(t, 65536)
	fakeRAM(t, 65536)
	dense := synthModel(t, 1024)
	cfg := baseCfg(dense)
	cfg.Basic.Port, cfg.Basic.Host = 8090, "127.0.0.1"
	cfg.Advanced.NCPUMoE = 4
	issues, _ := CheckConfig(cfg)
	if !hasIssue(issues, "nCpuMoe", "not a mixture-of-experts") {
		t.Errorf("dense model with --n-cpu-moe should warn: %+v", issues)
	}

	moe := synthMoE(t)
	cfg = baseCfg(moe)
	cfg.Basic.Port, cfg.Basic.Host = 8090, "127.0.0.1"
	issues, _ = CheckConfig(cfg)
	if hasIssue(issues, "model", "missing") {
		t.Errorf("complete set reported missing: %+v", issues)
	}
}

func TestCheckConfigMissingShard(t *testing.T) {
	fakeGPU(t, 65536)
	first := filepath.Join(t.TempDir(), "x-00001-of-00002.gguf")
	ggufgen.Write(first, ggufgen.Spec{Layers: 4, Heads: 4, Embedding: 64})
	cfg := baseCfg(first)
	cfg.Basic.Port, cfg.Basic.Host = 8090, "127.0.0.1"
	issues, _ := CheckConfig(cfg)
	if !hasIssue(issues, "model", "x-00002-of-00002.gguf") {
		t.Errorf("missing part not reported: %+v", issues)
	}
}

func hasIssue(issues []schema.Issue, field, text string) bool {
	return slices.ContainsFunc(issues, func(i schema.Issue) bool {
		return i.Field == field && strings.Contains(i.Message, text)
	})
}

func TestBuildArgsMoEAndLoadMode(t *testing.T) {
	cfg := schema.Config{Basic: schema.Basic{Model: "m.gguf", GPULayers: "all"}}
	cfg.Advanced.NCPUMoE = 6
	if got := strings.Join(BuildArgs(cfg), " "); !strings.Contains(got, "-ngl all --n-cpu-moe 6") {
		t.Errorf("args = %q", got)
	}
	cfg.Advanced.CPUMoE = true
	if got := strings.Join(BuildArgs(cfg), " "); !strings.Contains(got, "--cpu-moe") || strings.Contains(got, "--n-cpu-moe") {
		t.Errorf("--cpu-moe should supersede --n-cpu-moe: %q", got)
	}

	for _, tc := range []struct {
		mlock, nommap bool
		legacy        bool
		want          string
	}{
		{true, false, false, "--load-mode mmap+mlock"},
		{false, true, false, "--load-mode none"},
		{true, true, false, "--load-mode mlock"},
		{true, true, true, "--mlock --no-mmap"},
		{false, false, false, ""},
	} {
		c := schema.Config{}
		c.Advanced.Mlock, c.Advanced.NoMmap = tc.mlock, tc.nommap
		got := strings.Join(BuildArgsFor(c, ServerCaps{LegacyLoadFlags: tc.legacy}), " ")
		if got != tc.want {
			t.Errorf("mlock=%v nommap=%v legacy=%v: %q, want %q", tc.mlock, tc.nommap, tc.legacy, got, tc.want)
		}
	}
}

func TestCapsFromHelp(t *testing.T) {
	if capsFromHelp("-lm,   --load-mode MODE  model loading mode").LegacyLoadFlags {
		t.Error("--load-mode build is current")
	}
	if !capsFromHelp("--mlock  force system to keep model in RAM\n--no-mmap  do not memory-map").LegacyLoadFlags {
		t.Error("--mlock/--no-mmap build is legacy")
	}
	if capsFromHelp("").LegacyLoadFlags {
		t.Error("unknown help text must default to a current build")
	}
}

func TestEstimateCountsMTPDraftContext(t *testing.T) {
	fakeGPU(t, 65536)
	p, err := ggufgen.Write(filepath.Join(t.TempDir(), "mtp.gguf"), ggufgen.Spec{
		Arch: "qwen35", Layers: 64, Heads: 24, KVHeads: 4, KeyLen: 256, ValueLen: 256,
		FullAttentionInterval: 4, NextNPredictLayers: 1, PadBytes: 4 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseCfg(p)
	cfg.Basic.Context = 8192
	plain := EstimateVram(cfg)
	cfg.Advanced.SpecType = "draft-mtp"
	mtp := EstimateVram(cfg)
	// Measured: +540 MiB (Qwen3.8-27B) and +524 MiB (Qwen4-35B-A3B) at 8k.
	if d := mtp.TotalMB - plain.TotalMB; d < 540 || d > 700 {
		t.Errorf("draft-mtp adds %.0f MiB at 8k, want ~540-700", d)
	}
	cfg.Advanced.SpecType = "draft-simple"
	if d := EstimateVram(cfg).TotalMB - plain.TotalMB; d != 0 {
		t.Errorf("only draft-mtp builds an MTP context, got +%.0f MiB", d)
	}
}
