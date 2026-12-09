// gguf.go — a tiny GGUF metadata reader (stdlib only). The VRAM estimator
// (control/vram.go) needs just a handful of architecture fields: how many
// layers, how many KV heads, the K/V head dimensions and — for hybrid models
// like qwen35 — how often a full-attention layer occurs. Reading only those
// lets us size the KV cache correctly instead of guessing from the file size.
package store

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// GGUF metadata value types (spec v3).
const (
	ggufUint8   = 0
	ggufInt8    = 1
	ggufUint16  = 2
	ggufInt16   = 3
	ggufUint32  = 4
	ggufInt32   = 5
	ggufFloat32 = 6
	ggufBool    = 7
	ggufString  = 8
	ggufArray   = 9
	ggufUint64  = 10
	ggufInt64   = 11
	ggufFloat64 = 12
)

// GGUFInfo is the slice of model metadata the VRAM estimator needs.
type GGUFInfo struct {
	Arch            string
	BlockCount      int // number of layers
	HeadCount       int
	HeadCountKV     int
	KeyLength       int // per-head K dimension
	ValueLength     int // per-head V dimension
	EmbeddingLength int
	// FullAttentionInterval: hybrid models (qwen35/Qwen3-Next-style) run full
	// attention only every Nth layer; the rest are SSM/recurrent. 0 or 1 means
	// every layer keeps a KV cache.
	FullAttentionInterval int
	// KVLayers > 0: per-layer head_count_kv array (LFM2-style hybrid) had this
	// many non-zero entries; only those layers keep a KV cache.
	KVLayers      int
	ContextLength int // trained context (upper bound)
	// NextNPredictLayers > 0 means the file carries an embedded MTP (NextN)
	// head, usable with --spec-type draft-mtp.
	NextNPredictLayers int
	// SSM (recurrent) state, context-independent; only used to add a small
	// fixed amount for hybrid models.
	SSMInnerSize  int
	SSMStateSize  int
	SSMConvKernel int
	// ExpertCount > 0 marks a mixture-of-experts model; ExpertUsedCount
	// experts run per token.
	ExpertCount     int
	ExpertUsedCount int
	// FileSize is the size of the named file; TotalSize adds the other parts
	// of a multi-part set (model-00001-of-0000N.gguf), Shards counts them.
	FileSize  int64
	TotalSize int64
	Shards    int
	// Tensors lists every weight tensor with its size in bytes, across all
	// parts. Empty when the tensor table could not be read (a truncated
	// header, a missing part): callers then fall back to the file size.
	Tensors   []TensorInfo
	alignment int
}

// TensorInfo is one weight tensor of a GGUF model.
type TensorInfo struct {
	Name  string
	Bytes int64
}

// IsMoE reports whether the model has mixture-of-experts tensors.
func (g GGUFInfo) IsMoE() bool {
	if g.ExpertCount > 1 {
		return true
	}
	for _, t := range g.Tensors {
		if IsExpertTensor(t.Name) {
			return true
		}
	}
	return false
}

// expertTensorRe matches the routed-expert weights that --cpu-moe and
// --n-cpu-moe keep on the CPU (same pattern as llama.cpp's common args).
var expertTensorRe = regexp.MustCompile(`\.ffn_(up|down|gate|gate_up)_(ch)?exps`)

// IsExpertTensor reports whether name is a routed-expert weight.
func IsExpertTensor(name string) bool { return expertTensorRe.MatchString(name) }

// TensorLayer returns the block index of a "blk.N." tensor, or -1.
func TensorLayer(name string) int {
	if !strings.HasPrefix(name, "blk.") {
		return -1
	}
	rest := name[4:]
	i := strings.IndexByte(rest, '.')
	if i <= 0 {
		return -1
	}
	n, err := strconv.Atoi(rest[:i])
	if err != nil {
		return -1
	}
	return n
}

// FullAttentionLayers returns how many layers keep a KV cache. For hybrid
// models this is block_count/full_attention_interval; otherwise every layer.
func (g GGUFInfo) FullAttentionLayers() int {
	if g.BlockCount <= 0 {
		return 0
	}
	if g.KVLayers > 0 {
		return g.KVLayers
	}
	iv := g.FullAttentionInterval
	if iv <= 1 {
		return g.BlockCount
	}
	n := g.BlockCount / iv
	if n < 1 {
		n = 1
	}
	return n
}

var ggufCache sync.Map // path -> GGUFInfo (immutable model metadata)

// ReadGGUFInfo parses a model's GGUF header/metadata (cached per path).
// Missing optional fields are derived from what is present. For the first
// part of a multi-part set the other parts' tensor tables and sizes are added.
func ReadGGUFInfo(path string) (GGUFInfo, error) {
	if v, ok := ggufCache.Load(path); ok {
		return v.(GGUFInfo), nil
	}
	info, err := readGGUFFile(path)
	if err != nil {
		return GGUFInfo{}, err
	}
	if info.HeadCountKV == 0 {
		info.HeadCountKV = info.HeadCount
	}
	if (info.KeyLength == 0 || info.ValueLength == 0) && info.HeadCount > 0 && info.EmbeddingLength > 0 {
		hd := info.EmbeddingLength / info.HeadCount
		if info.KeyLength == 0 {
			info.KeyLength = hd
		}
		if info.ValueLength == 0 {
			info.ValueLength = hd
		}
	}
	info.TotalSize = info.FileSize
	info.Shards = 1
	if rest, ok := ShardSiblings(path); ok {
		info.Shards += len(rest)
		for _, p := range rest {
			part, err := readGGUFFile(p)
			if err != nil {
				// A missing part: the size is unknown, so drop the tensor
				// table rather than under-report the model.
				info.Tensors = nil
				if st, serr := os.Stat(p); serr == nil {
					info.TotalSize += st.Size()
				}
				continue
			}
			info.TotalSize += part.FileSize
			if info.Tensors != nil {
				if part.Tensors == nil {
					info.Tensors = nil
				} else {
					info.Tensors = append(info.Tensors, part.Tensors...)
				}
			}
		}
	}
	ggufCache.Store(path, info)
	return info, nil
}

// shardFileRe matches a multi-part GGUF name ("name-00001-of-00003.gguf").
var shardFileRe = regexp.MustCompile(`(?i)^(.*)-(\d{5})-of-(\d{5})\.gguf$`)

// ShardIndex returns the 1-based part number and part count of a multi-part
// GGUF file name; ok=false for a single-file model.
func ShardIndex(path string) (index, total int, ok bool) {
	m := shardFileRe.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return 0, 0, false
	}
	index, _ = strconv.Atoi(m[2])
	total, _ = strconv.Atoi(m[3])
	return index, total, total > 1 && index >= 1 && index <= total
}

// ShardSiblings returns the paths of parts 2..N for the first part of a
// multi-part set; ok=false when path is not a first part.
func ShardSiblings(path string) ([]string, bool) {
	idx, total, ok := ShardIndex(path)
	if !ok || idx != 1 {
		return nil, false
	}
	m := shardFileRe.FindStringSubmatch(filepath.Base(path))
	dir := filepath.Dir(path)
	out := make([]string, 0, total-1)
	for i := 2; i <= total; i++ {
		out = append(out, filepath.Join(dir, fmt.Sprintf("%s-%05d-of-%s.gguf", m[1], i, m[3])))
	}
	return out, true
}

// ShardDisplayBase strips the "-0000k-of-0000N" part suffix from a base name.
func ShardDisplayBase(base string) string {
	if m := shardFileRe.FindStringSubmatch(base + ".gguf"); m != nil {
		return m[1]
	}
	return base
}

// readGGUFFile parses one GGUF file: metadata, then (best effort) the tensor
// table with each tensor's byte size.
func readGGUFFile(path string) (GGUFInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return GGUFInfo{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return GGUFInfo{}, err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	info, tensors, err := parseGGUF(r)
	if err != nil {
		return GGUFInfo{}, err
	}
	info.FileSize = st.Size()
	if tensors != nil {
		if pos, err := f.Seek(0, io.SeekCurrent); err == nil {
			info.Tensors = tensorSizes(tensors, pos-int64(r.Buffered()), info.alignment, info.FileSize)
		}
	}
	return info, nil
}

// rawTensor is a tensor-table entry before sizes are known.
type rawTensor struct {
	name   string
	offset int64
}

// tensorSizes turns data-section offsets into byte sizes: each tensor runs up
// to the next one, the last one to the end of the file. Returns nil when the
// table does not fit the file (a truncated or inconsistent header).
func tensorSizes(raw []rawTensor, headerEnd int64, alignment int, fileSize int64) []TensorInfo {
	if alignment <= 0 {
		alignment = 32
	}
	a := int64(alignment)
	dataStart := (headerEnd + a - 1) / a * a
	sorted := append([]rawTensor(nil), raw...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].offset < sorted[j].offset })
	out := make([]TensorInfo, 0, len(sorted))
	for i, t := range sorted {
		end := fileSize - dataStart
		if i+1 < len(sorted) {
			end = sorted[i+1].offset
		}
		if t.offset < 0 || end < t.offset {
			return nil
		}
		out = append(out, TensorInfo{Name: t.name, Bytes: end - t.offset})
	}
	return out
}

// parseGGUF reads the metadata and then the tensor table. A tensor table that
// cannot be read (e.g. a truncated header) yields nil tensors, not an error.
func parseGGUF(r *bufio.Reader) (GGUFInfo, []rawTensor, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return GGUFInfo{}, nil, err
	}
	if string(magic[:]) != "GGUF" {
		return GGUFInfo{}, nil, fmt.Errorf("not a GGUF file")
	}
	var version uint32
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil {
		return GGUFInfo{}, nil, err
	}
	var tensorCount, kvCount uint64
	if err := binary.Read(r, binary.LittleEndian, &tensorCount); err != nil {
		return GGUFInfo{}, nil, err
	}
	if err := binary.Read(r, binary.LittleEndian, &kvCount); err != nil {
		return GGUFInfo{}, nil, err
	}
	if kvCount > 1<<20 {
		return GGUFInfo{}, nil, fmt.Errorf("gguf: implausible metadata count %d", kvCount)
	}

	var info GGUFInfo
	for i := uint64(0); i < kvCount; i++ {
		key, err := ggufStringVal(r)
		if err != nil {
			return GGUFInfo{}, nil, err
		}
		var typ uint32
		if err := binary.Read(r, binary.LittleEndian, &typ); err != nil {
			return GGUFInfo{}, nil, err
		}
		if typ == ggufString && key == "general.architecture" {
			s, err := ggufStringVal(r)
			if err != nil {
				return GGUFInfo{}, nil, err
			}
			info.Arch = s
			continue
		}
		if typ == ggufArray && hasSuffix(key, ".attention.head_count_kv") {
			if err := readKVHeadArray(r, &info); err != nil {
				return GGUFInfo{}, nil, err
			}
			continue
		}
		// Numeric metadata we care about (arch prefix is stripped via suffix).
		if n, ok := ggufIntVal(r, typ); ok {
			applyGGUFKey(&info, key, int(n))
			continue
		}
		if err := ggufSkip(r, typ); err != nil {
			return GGUFInfo{}, nil, err
		}
	}
	return info, readTensorTable(r, tensorCount), nil
}

// readTensorTable reads the tensor-info entries (name, dims, type, offset).
// It returns nil on any read error so a truncated header still yields the
// metadata.
func readTensorTable(r *bufio.Reader, count uint64) []rawTensor {
	if count > 1<<20 {
		return nil
	}
	out := make([]rawTensor, 0, min(count, 4096))
	for i := uint64(0); i < count; i++ {
		name, err := ggufStringVal(r)
		if err != nil {
			return nil
		}
		var nDims uint32
		if binary.Read(r, binary.LittleEndian, &nDims) != nil || nDims > 8 {
			return nil
		}
		if skipN(r, int64(nDims)*8+4) != nil { // dims (u64 each) + ggml type (u32)
			return nil
		}
		var off uint64
		if binary.Read(r, binary.LittleEndian, &off) != nil || off > 1<<50 {
			return nil
		}
		out = append(out, rawTensor{name: name, offset: int64(off)})
	}
	return out
}

// applyGGUFKey records a recognised numeric metadata key (matched by suffix so
// the architecture prefix — qwen35./llama./etc. — does not matter).
func applyGGUFKey(info *GGUFInfo, key string, n int) {
	switch {
	case hasSuffix(key, ".block_count"):
		info.BlockCount = n
	case hasSuffix(key, ".attention.head_count_kv"):
		info.HeadCountKV = n
	case hasSuffix(key, ".attention.head_count"):
		info.HeadCount = n
	case hasSuffix(key, ".attention.key_length"):
		info.KeyLength = n
	case hasSuffix(key, ".attention.value_length"):
		info.ValueLength = n
	case hasSuffix(key, ".embedding_length"):
		info.EmbeddingLength = n
	case hasSuffix(key, ".full_attention_interval"):
		info.FullAttentionInterval = n
	case hasSuffix(key, ".nextn_predict_layers"):
		info.NextNPredictLayers = n
	case hasSuffix(key, ".context_length"):
		info.ContextLength = n
	case hasSuffix(key, ".ssm.inner_size"):
		info.SSMInnerSize = n
	case hasSuffix(key, ".ssm.state_size"):
		info.SSMStateSize = n
	case hasSuffix(key, ".ssm.conv_kernel"):
		info.SSMConvKernel = n
	case hasSuffix(key, ".expert_count"):
		info.ExpertCount = n
	case hasSuffix(key, ".expert_used_count"):
		info.ExpertUsedCount = n
	case key == "general.alignment":
		info.alignment = n
	}
}

func hasSuffix(s, suf string) bool {
	return len(s) >= len(suf) && s[len(s)-len(suf):] == suf
}

// ggufIntVal reads a metadata value when its type is an integer width, and
// reports ok=false for any other type (the caller then skips it).
func ggufIntVal(r *bufio.Reader, typ uint32) (int64, bool) {
	switch typ {
	case ggufUint8:
		b, err := r.ReadByte()
		if err != nil {
			return 0, false
		}
		return int64(b), true
	case ggufInt8:
		b, err := r.ReadByte()
		if err != nil {
			return 0, false
		}
		return int64(int8(b)), true
	case ggufUint16:
		var v uint16
		if binary.Read(r, binary.LittleEndian, &v) != nil {
			return 0, true
		}
		return int64(v), true
	case ggufInt16:
		var v int16
		if binary.Read(r, binary.LittleEndian, &v) != nil {
			return 0, true
		}
		return int64(v), true
	case ggufUint32:
		var v uint32
		if binary.Read(r, binary.LittleEndian, &v) != nil {
			return 0, true
		}
		return int64(v), true
	case ggufInt32:
		var v int32
		if binary.Read(r, binary.LittleEndian, &v) != nil {
			return 0, true
		}
		return int64(v), true
	case ggufUint64:
		var v uint64
		if binary.Read(r, binary.LittleEndian, &v) != nil {
			return 0, true
		}
		return int64(v), true
	case ggufInt64:
		var v int64
		if binary.Read(r, binary.LittleEndian, &v) != nil {
			return 0, true
		}
		return v, true
	}
	return 0, false
}

func ggufStringVal(r *bufio.Reader) (string, error) {
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if n > 1<<26 {
		return "", fmt.Errorf("gguf: string of %d bytes is implausible", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

// ggufSkip consumes a metadata value of the given type without materialising
// it (the tokenizer token/merge arrays are hundreds of thousands of entries).
func ggufSkip(r *bufio.Reader, typ uint32) error {
	switch typ {
	case ggufUint8, ggufInt8, ggufBool:
		return skipN(r, 1)
	case ggufUint16, ggufInt16:
		return skipN(r, 2)
	case ggufUint32, ggufInt32, ggufFloat32:
		return skipN(r, 4)
	case ggufUint64, ggufInt64, ggufFloat64:
		return skipN(r, 8)
	case ggufString:
		_, err := ggufStringVal(r)
		return err
	case ggufArray:
		var elemType uint32
		if err := binary.Read(r, binary.LittleEndian, &elemType); err != nil {
			return err
		}
		var n uint64
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return err
		}
		if n > 1<<32 {
			return fmt.Errorf("gguf: array of %d elements is implausible", n)
		}
		if sz, ok := fixedSize(elemType); ok {
			return skipN(r, int64(sz)*int64(n))
		}
		if elemType == ggufString {
			for i := uint64(0); i < n; i++ {
				if _, err := ggufStringVal(r); err != nil {
					return err
				}
			}
			return nil
		}
		if elemType == ggufArray {
			for i := uint64(0); i < n; i++ {
				if err := ggufSkip(r, ggufArray); err != nil {
					return err
				}
			}
			return nil
		}
		return fmt.Errorf("gguf: unknown array element type %d", elemType)
	}
	return fmt.Errorf("gguf: unknown value type %d", typ)
}

func fixedSize(typ uint32) (int, bool) {
	switch typ {
	case ggufUint8, ggufInt8, ggufBool:
		return 1, true
	case ggufUint16, ggufInt16:
		return 2, true
	case ggufUint32, ggufInt32, ggufFloat32:
		return 4, true
	case ggufUint64, ggufInt64, ggufFloat64:
		return 8, true
	}
	return 0, false
}

func skipN(r *bufio.Reader, n int64) error {
	if n < 0 {
		return fmt.Errorf("gguf: negative skip")
	}
	for n > 0 {
		chunk := n
		if chunk > 1<<20 {
			chunk = 1 << 20
		}
		if _, err := io.CopyN(io.Discard, r, chunk); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

// readKVHeadArray parses a per-layer head_count_kv array: layers with a zero
// entry (conv/SSM) carry no KV cache.
func readKVHeadArray(r *bufio.Reader, info *GGUFInfo) error {
	var elemType uint32
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &elemType); err != nil {
		return err
	}
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return err
	}
	if n > 1<<16 {
		return fmt.Errorf("gguf: head_count_kv array of %d elements is implausible", n)
	}
	for i := uint64(0); i < n; i++ {
		v, ok := ggufIntVal(r, elemType)
		if !ok {
			return fmt.Errorf("gguf: head_count_kv element type %d unsupported", elemType)
		}
		if v > 0 {
			info.KVLayers++
			if int(v) > info.HeadCountKV {
				info.HeadCountKV = int(v)
			}
		}
	}
	return nil
}
