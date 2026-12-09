package store

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"llamaherd/internal/ggufgen"
)

func TestReadGGUFInfoDense(t *testing.T) {
	p, err := ggufgen.Write(filepath.Join(t.TempDir(), "dense.gguf"),
		ggufgen.Spec{Arch: "llama", Layers: 32, Heads: 32, KVHeads: 8, Embedding: 4096})
	if err != nil {
		t.Fatal(err)
	}
	info, err := ReadGGUFInfo(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Arch != "llama" || info.BlockCount != 32 || info.HeadCountKV != 8 {
		t.Fatalf("unexpected info: %+v", info)
	}
	// key/value length are derived from embedding/heads when absent.
	if info.KeyLength != 128 || info.ValueLength != 128 {
		t.Errorf("derived head dim = %d/%d, want 128/128", info.KeyLength, info.ValueLength)
	}
	if got := info.FullAttentionLayers(); got != 32 {
		t.Errorf("dense model should keep KV on all layers, got %d", got)
	}
}

func TestReadGGUFInfoHybridAndMTP(t *testing.T) {
	p, _ := ggufgen.Write(filepath.Join(t.TempDir(), "hyb.gguf"), ggufgen.Spec{
		Arch: "qwen35", Layers: 64, Heads: 24, KVHeads: 4, KeyLen: 256, ValueLen: 256,
		FullAttentionInterval: 4, NextNPredictLayers: 1,
	})
	info, err := ReadGGUFInfo(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.FullAttentionLayers(); got != 16 {
		t.Errorf("hybrid attention layers = %d, want 16", got)
	}
	if info.NextNPredictLayers != 1 {
		t.Errorf("MTP head not detected: %+v", info)
	}
}

func TestReadGGUFInfoErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadGGUFInfo(filepath.Join(dir, "missing.gguf")); err == nil {
		t.Error("missing file should error")
	}
	bad := filepath.Join(dir, "bad.gguf")
	os.WriteFile(bad, []byte("this is not a gguf file at all"), 0o644)
	if _, err := ReadGGUFInfo(bad); err == nil {
		t.Error("non-GGUF file should error")
	}
	trunc := filepath.Join(dir, "trunc.gguf")
	os.WriteFile(trunc, ggufgen.Bytes(ggufgen.Spec{Layers: 8, Heads: 8, Embedding: 64})[:20], 0o644)
	if _, err := ReadGGUFInfo(trunc); err == nil {
		t.Error("truncated GGUF should error")
	}
}

// FuzzParseGGUF makes sure untrusted GGUF headers can never panic the reader.
// The seed corpus contains a valid header plus a few truncated/mutated shapes.
func FuzzParseGGUF(f *testing.F) {
	valid := ggufgen.Bytes(ggufgen.Spec{Arch: "llama", Layers: 32, Heads: 8, KVHeads: 8, Embedding: 512, ContextLength: 32768})
	f.Add(valid)
	f.Add([]byte("GGUF"))
	f.Add(append([]byte("GGUF"), valid[4:20]...))
	f.Add(append([]byte("GGUF"), bytes.Repeat([]byte{0xff}, 64)...))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = parseGGUF(bufio.NewReader(bytes.NewReader(data)))
	})
}

func TestReadGGUFInfoTensorsAndShards(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "moe-00001-of-00002.gguf")
	if _, err := ggufgen.Write(first, ggufgen.Spec{
		Arch: "qwen3moe", Layers: 2, Heads: 8, KVHeads: 2, Embedding: 512,
		ExpertCount: 64, ExpertUsedCount: 8,
		Tensors: []ggufgen.Tensor{
			{Name: "token_embd.weight", Bytes: 1000},
			{Name: "blk.0.attn_q.weight", Bytes: 64},
			{Name: "blk.0.ffn_up_exps.weight", Bytes: 5 << 20},
			{Name: "blk.1.ffn_down_exps.weight", Bytes: 7 << 20},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ggufgen.Write(filepath.Join(dir, "moe-00002-of-00002.gguf"), ggufgen.Spec{
		Tensors: []ggufgen.Tensor{{Name: "per_layer_token_embd.weight", Bytes: 3 << 20}},
	}); err != nil {
		t.Fatal(err)
	}
	info, err := ReadGGUFInfo(first)
	if err != nil {
		t.Fatal(err)
	}
	if info.ExpertCount != 64 || info.ExpertUsedCount != 8 || !info.IsMoE() {
		t.Errorf("experts not read: %+v", info)
	}
	if info.Shards != 2 || info.TotalSize <= info.FileSize {
		t.Errorf("shards=%d total=%d file=%d", info.Shards, info.TotalSize, info.FileSize)
	}
	want := map[string]int64{
		"token_embd.weight": 1024, "blk.0.attn_q.weight": 64,
		"blk.0.ffn_up_exps.weight": 5 << 20, "blk.1.ffn_down_exps.weight": 7 << 20,
		"per_layer_token_embd.weight": 3 << 20,
	}
	if len(info.Tensors) != len(want) {
		t.Fatalf("tensors = %+v", info.Tensors)
	}
	for _, tn := range info.Tensors {
		if want[tn.Name] != tn.Bytes {
			t.Errorf("%s = %d bytes, want %d", tn.Name, tn.Bytes, want[tn.Name])
		}
	}
}

func TestReadGGUFInfoMissingShardDropsTensors(t *testing.T) {
	first := filepath.Join(t.TempDir(), "m-00001-of-00003.gguf")
	ggufgen.Write(first, ggufgen.Spec{Layers: 1, Heads: 1, Embedding: 8,
		Tensors: []ggufgen.Tensor{{Name: "blk.0.ffn_up_exps.weight", Bytes: 1 << 20}}})
	info, err := ReadGGUFInfo(first)
	if err != nil {
		t.Fatal(err)
	}
	if info.Tensors != nil || info.Shards != 3 {
		t.Errorf("incomplete set must not report a tensor table: %+v", info)
	}
}

func TestShardHelpers(t *testing.T) {
	if i, n, ok := ShardIndex("/m/x-00002-of-00003.gguf"); !ok || i != 2 || n != 3 {
		t.Errorf("ShardIndex = %d/%d %v", i, n, ok)
	}
	if _, _, ok := ShardIndex("/m/x.gguf"); ok {
		t.Error("single file is not a shard")
	}
	if got := ShardDisplayBase("Qwen-IQ2_M-00001-of-00002"); got != "Qwen-IQ2_M" {
		t.Errorf("ShardDisplayBase = %q", got)
	}
	if got := TensorLayer("blk.17.ffn_up_exps.weight"); got != 17 {
		t.Errorf("TensorLayer = %d", got)
	}
	if TensorLayer("output.weight") != -1 || !IsExpertTensor("blk.3.ffn_gate_exps.weight") || IsExpertTensor("blk.3.ffn_up_shexp.weight") {
		t.Error("tensor name helpers")
	}
}
