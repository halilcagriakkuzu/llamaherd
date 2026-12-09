package hf

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQuantOf(t *testing.T) {
	for in, want := range map[string]string{
		"Qwen3.8-27B-UD-Q4_K_XL.gguf":               "UD-Q4_K_XL",
		"Ornith-1.5-9B-Q8_0.gguf":                   "Q8_0",
		"gpt-oss-20b-F16.gguf":                      "F16",
		"Qwen3-Coder-Next-UD-IQ1_M.gguf":            "UD-IQ1_M",
		"BF16/Qwen3.8-27B-BF16-00001-of-00002.gguf": "BF16",
		"Model-MXFP4_MOE.gguf":                      "MXFP4_MOE",
		"nothing-here.gguf":                         "",
	} {
		if got := QuantOf(in); got != want {
			t.Errorf("QuantOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClassifyRepo(t *testing.T) {
	tree := []TreeFile{
		{Path: "README.md", Size: 5},
		{Path: "Model-Q4_K_M.gguf", Size: 400},
		{Path: "Model-Q8_0.gguf", Size: 900},
		{Path: "Model-IQ2_M.gguf", Size: 200},
		{Path: "mmproj-F16.gguf", Size: 50},
		{Path: "mmproj-BF16.gguf", Size: 60},
		{Path: "MTP/mtp-Model-Q4_0.gguf", Size: 30},
		{Path: "imatrix_unsloth.gguf", Size: 1},
		{Path: "BF16/Model-BF16-00001-of-00002.gguf", Size: 1000},
		{Path: "BF16/Model-BF16-00002-of-00002.gguf", Size: 500},
	}
	l := classify("o/r", tree)
	if len(l.Models) != 4 {
		t.Fatalf("models = %+v", l.Models)
	}
	if l.Models[0].Quant != "IQ2_M" || l.Models[1].Quant != "Q4_K_M" || l.Models[2].Quant != "Q8_0" {
		t.Errorf("not sorted smallest first: %+v", l.Models)
	}
	shard := l.Models[3]
	if shard.Parts != 2 || shard.Size != 1500 || shard.Name != "Model-BF16.gguf" {
		t.Errorf("shard set = %+v", shard)
	}
	if len(l.MMProjs) != 2 || l.MMProjs[0].Name != "mmproj-F16.gguf" {
		t.Errorf("mmprojs = %+v", l.MMProjs)
	}
	if len(l.MTPDrafts) != 1 || l.MTPDrafts[0].Size != 30 {
		t.Errorf("mtp drafts = %+v", l.MTPDrafts)
	}
}

func TestNoneSentinel(t *testing.T) {
	tree := []TreeFile{{Path: "m.gguf", Size: 1}, {Path: "mmproj-F16.gguf", Size: 1}, {Path: "MTP/mtp-m.gguf", Size: 1}}
	if _, ok := ResolveMMProj(tree, "none"); ok {
		t.Error("none must skip the vision projector")
	}
	if _, ok := ResolveMMProj(tree, ""); !ok {
		t.Error("empty = use the repo's projector")
	}
	if _, ok := ResolveMTPDraft(tree, "None"); ok {
		t.Error("none must skip the MTP draft")
	}
	if !IsModelFile("m.gguf") || IsModelFile("MTP/mtp-m.gguf") {
		t.Error("an MTP sidecar is not a model")
	}
}

func TestListRepoReportsGatedLicence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/acme/gated/tree/main":
			_, _ = w.Write([]byte(`[{"type":"file","path":"m-Q4_K_M.gguf","size":10}]`))
		case "/api/models/acme/gated":
			_, _ = w.Write([]byte(`{"gated":"manual","cardData":{"license":"llama3"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("HF_ENDPOINT", srv.URL)
	l, err := ListRepo(context.Background(), "acme/gated", "")
	if err != nil {
		t.Fatal(err)
	}
	if l.Gated != "manual" || l.License != "llama3" || len(l.Models) != 1 {
		t.Errorf("listing = %+v", l)
	}
}

// Shaped like AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF: a re-upload folder
// repeats some file names and LoRA adapters sit next to the models.
func TestClassifyDuplicateNamesAndAdapters(t *testing.T) {
	tree := []TreeFile{
		{Path: "M-IQ3_S-00001-of-00002.gguf", Size: 10},
		{Path: "M-IQ3_S-00002-of-00002.gguf", Size: 10},
		{Path: "M-Q4_K_M-00001-of-00002.gguf", Size: 30},
		{Path: "M-Q4_K_M-00002-of-00002.gguf", Size: 30},
		{Path: "M-LoRA.gguf", Size: 1},
		{Path: "re/gguf/M-IQ3_S-00001-of-00002.gguf", Size: 11},
		{Path: "re/gguf/M-IQ3_S-00002-of-00002.gguf", Size: 10},
		{Path: "re/gguf/M-Q4_K_M.gguf", Size: 61},
		{Path: "re/M-LoRA.gguf", Size: 1},
		{Path: "M-IQ2_XS-00001-of-00002.gguf", Size: 5},
		{Path: "M-IQ2_XS-00002-of-00002.gguf", Size: 5},
	}
	l := classify("o/r", tree)
	names := map[string]bool{}
	for _, m := range l.Models {
		if names[m.Name] {
			t.Errorf("duplicate row name %q", m.Name)
		}
		names[m.Name] = true
		if IsAdapterFile(m.Path) {
			t.Errorf("LoRA adapter listed as a model: %+v", m)
		}
	}
	for _, want := range []string{"M-IQ2_XS.gguf", "M-IQ3_S.gguf", "re/gguf/M-IQ3_S.gguf", "M-Q4_K_M.gguf", "re/gguf/M-Q4_K_M.gguf"} {
		if !names[want] {
			t.Errorf("missing row %q in %v", want, names)
		}
	}
	if len(l.Models) != 5 {
		t.Errorf("models = %+v", l.Models)
	}
}

func TestIsAdapterFile(t *testing.T) {
	for p, want := range map[string]bool{
		"Qwen4-35B-A3B-Uncensored-LoRA.gguf": true,
		"dir/model_lora_f16.gguf":            true,
		"Flora-7B-Q4_K_M.gguf":               false,
		"Model-Q4_K_M.gguf":                  false,
	} {
		if got := IsAdapterFile(p); got != want {
			t.Errorf("IsAdapterFile(%q) = %v, want %v", p, got, want)
		}
	}
}
