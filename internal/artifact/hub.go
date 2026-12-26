package artifact

import (
	"ai-inference-mesh/internal/placement"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Settable at build time for integration tests against a Hub-compatible origin.
var hubOrigin = "https://huggingface.co"

var hubName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

const hubPlanFile = "mesh-hub-plan.json"
const maxHubMetadata = 16 << 20
const HubRangeVersion = 2

type HubStage struct {
	Rank    int                  `json:"stage"`
	Start   int                  `json:"start_layer"`
	End     int                  `json:"end_layer"`
	Role    string               `json:"role"`
	Tensors map[string]string    `json:"tensors"`
	Weights int64                `json:"weight_bytes"`
	Ranges  map[string]hubTensor `json:"ranges,omitempty"`
}

type HubPlan struct {
	native                          bool
	hosts                           []placement.Offer
	previewContext, previewSessions int
	Hybrid                          *HybridLayout `json:"hybrid_text_v1,omitempty"`
	QwenMoE                         bool          `json:"qwen3_moe_v1,omitempty"`
	// Adaptive is local worker policy and never part of the signed plan.
	Adaptive        bool       `json:"-"`
	Version         int        `json:"version"`
	Repo            string     `json:"repo"`
	Revision        string     `json:"revision"`
	Layers          int        `json:"layers"`
	KVBytesPerLayer int64      `json:"-"`
	Assets          []File     `json:"assets"`
	Shards          []File     `json:"shards"`
	Stages          []HubStage `json:"stages"`
}

func ValidHubRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && hubName.MatchString(owner) && hubName.MatchString(name)
}

func ValidHubRevision(revision string) bool {
	raw, err := hex.DecodeString(revision)
	return err == nil && len(raw) == 20 && revision == strings.ToLower(revision)
}

func hashBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (p HubPlan) Bundle() ([]byte, string, error) {
	plan, err := json.Marshal(p)
	if err != nil {
		return nil, "", err
	}
	manifest := struct {
		Format     string     `json:"format"`
		LayerCount int        `json:"layer_count"`
		StageCount int        `json:"stage_count"`
		SourceHash string     `json:"source_sha256"`
		Stages     []HubStage `json:"stages"`
	}{Format: "safetensors", LayerCount: p.Layers, StageCount: len(p.Stages), SourceHash: hashBytes(plan)}
	for _, stage := range p.Stages {
		stage.Tensors, stage.Ranges = nil, nil
		manifest.Stages = append(manifest.Stages, stage)
	}
	raw, err := json.Marshal(manifest)
	return raw, hashBytes(raw), err
}

func (p HubPlan) sourceFiles(rank int) []File {
	names := make(map[string]bool)
	for _, name := range p.Stages[rank].Tensors {
		names[name] = true
	}
	files := slices.Clone(p.Assets)
	for _, shard := range p.Shards {
		if names[shard.Name] {
			files = append(files, shard)
		}
	}
	return files
}

func (p HubPlan) Sizes(rank int) (disk, weights, download int64) {
	files := p.sourceFiles(rank)
	for _, file := range files {
		if plan, ok := p.rangesForShard(rank, file); ok {
			disk += plan.size
			download += plan.download
		} else {
			disk += file.Size
			download += file.Size
		}
	}
	plan, _ := json.Marshal(p)
	bundle, _, _ := p.Bundle()
	partition, index := p.stageMetadata(rank, files)
	return disk + int64(len(plan)+len(bundle)+len(partition)+len(index)), p.Stages[rank].Weights, download
}

func (p HubPlan) stageMetadata(rank int, files []File) (partition, index []byte) {
	stage := p.Stages[rank]
	names := make([]string, 0, len(stage.Tensors))
	for name := range stage.Tensors {
		names = append(names, name)
	}
	slices.Sort(names)
	index, _ = json.Marshal(struct {
		WeightMap map[string]string `json:"weight_map"`
	}{stage.Tensors})
	stage.Tensors, stage.Ranges = nil, nil
	partition, _ = json.Marshal(struct {
		HubStage
		Count   int      `json:"stage_count"`
		Runtime []string `json:"runtime_tensor_names"`
		Files   []File   `json:"files"`
	}{stage, len(p.Stages), names, files})
	return partition, index
}

type hubInfo struct {
	SHA      string `json:"sha"`
	Siblings []struct {
		Name string `json:"rfilename"`
		Size int64  `json:"size"`
		LFS  struct {
			Hash string `json:"sha256"`
		} `json:"lfs"`
	} `json:"siblings"`
}

type hubTensor struct {
	DType   string  `json:"dtype"`
	Shape   []int64 `json:"shape"`
	Offsets []int64 `json:"data_offsets"`
}

type hubConfig struct {
	Hidden           int             `json:"hidden_size"`
	KeyHeads         int64           `json:"linear_num_key_heads"`
	ValueHeads       int64           `json:"linear_num_value_heads"`
	KeyDim           int64           `json:"linear_key_head_dim"`
	ValueDim         int64           `json:"linear_value_head_dim"`
	Conv             int64           `json:"linear_conv_kernel_dim"`
	Experts          int             `json:"num_experts"`
	ExpertsPerToken  int             `json:"num_experts_per_tok"`
	MoEInterval      int             `json:"decoder_sparse_step"`
	DenseLayers      []int           `json:"mlp_only_layers"`
	RopeScaling      json.RawMessage `json:"rope_scaling"`
	Interval         int             `json:"full_attention_interval"`
	Text             *hubConfig      `json:"text_config"`
	UseSlidingWindow bool            `json:"use_sliding_window"`
	Architecture     string          `json:"model_type"`
	Layers           int             `json:"num_hidden_layers"`
	Context          int             `json:"max_position_embeddings"`
	Tied             *bool           `json:"tie_word_embeddings"`
	ModelFile        json.RawMessage `json:"model_file"`
	SlidingWindow    *int            `json:"sliding_window"`
	LayerTypes       []string        `json:"layer_types"`
}

var hubAssets = []string{"config.json", "generation_config.json", "tokenizer.json", "tokenizer_config.json", "tokenizer.model",
	"special_tokens_map.json", "added_tokens.json", "vocab.json", "merges.txt", "chat_template.jinja"}

func hubURL(parts ...string) string {
	joined, _ := url.JoinPath(hubOrigin, parts...)
	return joined
}

func readHubMetadata(ctx context.Context, address string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body, err := fetch(ctx, address)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, maxHubMetadata+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxHubMetadata {
		return nil, errors.New("Hub metadata exceeds its size limit")
	}
	return raw, nil
}

// Tokenizer vocabularies can exceed the parsed metadata limit. Hash them
// incrementally without allocating a buffer proportional to their size.
func tokenizerAsset(ctx context.Context, address string) (File, error) {
	const limit = 64 << 20
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	body, err := fetch(ctx, address)
	if err != nil {
		return File{}, err
	}
	defer body.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(body, limit+1))
	if err != nil {
		return File{}, err
	}
	if n == 0 || n > limit {
		return File{}, errors.New("tokenizer.json is empty or exceeds 64 MiB")
	}
	return File{Name: "tokenizer.json", Size: n, Hash: hex.EncodeToString(h.Sum(nil))}, nil
}

func readHubRange(ctx context.Context, address string, from, to, total int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	body, err := openHubRange(ctx, address, from, to, total)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	size := to - from + 1
	data, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, errors.New("truncated Safetensors header range")
	}
	return data, nil
}

func readHubHeader(ctx context.Context, address string, file File) (map[string]hubTensor, int64, error) {
	prefix, err := readHubRange(ctx, address, 0, 7, file.Size)
	if err != nil {
		return nil, 0, err
	}
	width := binary.LittleEndian.Uint64(prefix)
	if width == 0 || width > maxHubMetadata || width > uint64(file.Size-8) {
		return nil, 0, errors.New("invalid Safetensors header size")
	}
	raw, err := readHubRange(ctx, address, 8, 7+int64(width), file.Size)
	if err != nil {
		return nil, 0, err
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, 0, err
	}
	dataBytes := file.Size - 8 - int64(width)
	tensors := make(map[string]hubTensor, len(entries))
	for name, entry := range entries {
		if name == "__metadata__" {
			continue
		}
		var tensor hubTensor
		if err := json.Unmarshal(entry, &tensor); err != nil || tensor.DType == "" || len(tensor.Offsets) != 2 ||
			tensor.Offsets[0] < 0 || tensor.Offsets[1] < tensor.Offsets[0] || tensor.Offsets[1] > dataBytes {
			return nil, 0, fmt.Errorf("invalid Safetensors metadata for %q", name)
		}
		tensors[name] = tensor
	}
	return tensors, dataBytes, nil
}

// PlanHub reads only revision metadata, tokenizer/config files and Safetensors headers.
func PlanHub(ctx context.Context, repo, revision string, count int) (HubPlan, error) {
	return PlanHubVersion(ctx, repo, revision, count, HubRangeVersion)
}

// PlanHubVersion can reconstruct catalog plans published before range support.
func PlanHubVersion(ctx context.Context, repo, revision string, count, version int) (HubPlan, error) {
	return PlanHubLayout(ctx, repo, revision, count, version, nil)
}

// PlanHubLayout reconstructs either the original equal-layer plan or signed cuts.
func PlanHubLayout(ctx context.Context, repo, revision string, count, version int, cuts []int) (HubPlan, error) {
	return planHubLayout(ctx, repo, revision, count, version, cuts, &HubInspection{allowHybrid: len(cuts) > 0 && version == HubRangeVersion})
}

func planHubLayout(ctx context.Context, repo, revision string, count, version int, cuts []int, report *HubInspection) (HubPlan, error) {
	var p HubPlan
	if version == 0 {
		version = 1
	}
	if version != 1 && version != HubRangeVersion {
		return p, errors.New("unsupported Hub plan version")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if !ValidHubRepo(repo) || count < 2 || count > maxStages {
		return p, errors.New("provide owner/repo and a stage count between 2 and 256")
	}
	if revision == "" {
		revision = "main"
	}
	if !hubName.MatchString(revision) {
		return p, errors.New("use a commit hash or a simple Hub revision name")
	}
	raw, err := readHubMetadata(ctx, hubURL("api/models", repo, "revision", revision)+"?blobs=true")
	if err != nil {
		return p, fmt.Errorf("read model revision: %w", err)
	}
	var info hubInfo
	if err := json.Unmarshal(raw, &info); err != nil || !ValidHubRevision(info.SHA) ||
		(ValidHubRevision(revision) && info.SHA != revision) {
		return p, errors.New("Hub returned an invalid or unexpected revision")
	}
	p = HubPlan{Version: version, Repo: repo, Revision: info.SHA}
	report.Revision = info.SHA
	if err := report.format(info); err != nil {
		return p, err
	}
	base := hubURL(repo, "resolve", info.SHA)
	files := make(map[string]File, len(info.Siblings))
	for _, f := range info.Siblings {
		if validFileName(f.Name) {
			files[f.Name] = File{Name: f.Name, Size: f.Size, Hash: f.LFS.Hash}
		}
	}

	if files["config.json"].Name == "" {
		return p, incompatible("missing config.json")
	}
	var config hubConfig
	var configRaw []byte
	for _, name := range hubAssets {
		if _, ok := files[name]; !ok {
			continue
		}
		if name == "tokenizer.json" {
			file, err := tokenizerAsset(ctx, base+"/"+name)
			if err != nil {
				return p, fmt.Errorf("read tokenizer.json: %w", err)
			}
			p.Assets = append(p.Assets, file)
			continue
		}
		data, err := readHubMetadata(ctx, base+"/"+url.PathEscape(name))
		if err != nil {
			return p, fmt.Errorf("read %s: %w", name, err)
		}
		p.Assets = append(p.Assets, File{Name: name, Hash: hashBytes(data), Size: int64(len(data))})
		if name == "chat_template.jinja" && len(data) > 0 {
			report.TemplateSources = append(report.TemplateSources, name)
		}
		if name == "tokenizer_config.json" {
			var cfg struct {
				Template json.RawMessage `json:"chat_template"`
			}
			if json.Unmarshal(data, &cfg) == nil && len(cfg.Template) > 0 && string(cfg.Template) != "null" && string(cfg.Template) != `""` {
				report.TemplateSources = append(report.TemplateSources, name)
			}
		}
		if name == "config.json" {
			configRaw = data
			p.KVBytesPerLayer, _ = placement.KVPerLayer(data)
			if err := json.Unmarshal(data, &config); err != nil {
				return p, err
			}
			report.describe(config, data)
			if report.allowHybrid || config.Architecture == "qwen3_moe" {
				if err := publishedQuantization(data); err != nil {
					return p, err
				}
			}
			if report.allowHybrid && config.hybridText(count) {
				p.Hybrid, err = HybridConfig(data, count)
				if err != nil {
					return p, err
				}
				config = *config.Text
				p.KVBytesPerLayer = p.Hybrid.KVPerToken * int64(min(config.Context, placement.ContextTokens))
			} else if err := config.check(count); err != nil {
				return p, err
			}
		}
	}
	if files["tokenizer.json"].Name == "" && files["tokenizer.model"].Name == "" {
		return p, errors.New("checkpoint is missing tokenizer assets")
	}
	p.Layers = config.Layers
	p.QwenMoE = config.Architecture == "qwen3_moe"
	if p.QwenMoE && p.Version != HubRangeVersion {
		return p, incompatible("Qwen3 MoE stages require a verified range plan")
	}
	if len(cuts) != 0 && (len(cuts) != count-1 || cuts[0] <= 0 || cuts[len(cuts)-1] >= p.Layers) {
		return p, errors.New("invalid stage boundaries")
	}
	for rank := range count {
		role := "middle"
		if rank == 0 {
			role = "ingress"
		} else if rank == count-1 {
			role = "egress"
		}
		start, end := rank*p.Layers/count, (rank+1)*p.Layers/count
		if len(cuts) != 0 {
			start, end = 0, p.Layers
			if rank > 0 {
				start = cuts[rank-1]
			}
			if rank < count-1 {
				end = cuts[rank]
			}
			if start >= end {
				return p, errors.New("stage boundaries must increase")
			}
		}
		p.Stages = append(p.Stages, HubStage{Rank: rank, Start: start, End: end,
			Role: role, Tensors: make(map[string]string)})
	}
	indexed := files["model.safetensors.index.json"].Name != ""
	mapping := make(map[string]string)
	if indexed {
		var index struct {
			WeightMap map[string]string `json:"weight_map"`
		}
		raw, err := readHubMetadata(ctx, base+"/model.safetensors.index.json")
		if err != nil {
			return p, err
		}
		if err := json.Unmarshal(raw, &index); err != nil || len(index.WeightMap) == 0 {
			return p, errors.New("invalid Hub Safetensors index")
		}
		mapping = index.WeightMap
	}
	shards := make(map[string]bool)
	if indexed {
		for _, name := range mapping {
			shards[name] = true
		}
	} else {
		for name := range files {
			if isWeight(name) {
				shards[name] = true
			}
		}
		if len(shards) != 1 {
			return p, errors.New("expected a single Safetensors file or a sharded checkpoint index")
		}
	}
	if len(shards) > 1024 {
		return p, errors.New("too many model weight shards")
	}
	for name := range shards {
		file := files[name]
		if !isWeight(name) || !validateFile(file) || file.Size < 9 {
			return p, fmt.Errorf("missing SHA-256 or size for Hub weight shard %q", name)
		}
		p.Shards = append(p.Shards, file)
	}
	slices.SortFunc(p.Shards, func(a, b File) int { return strings.Compare(a.Name, b.Name) })
	covered := make([]bool, p.Layers)
	totalTensors := 0
	for _, file := range p.Shards {
		tensors, dataBytes, err := readHubHeader(ctx, base+"/"+url.PathEscape(file.Name), file)
		if err != nil {
			return p, fmt.Errorf("read %s metadata: %w", file.Name, err)
		}
		for name, tensor := range tensors {
			if indexed && mapping[name] != file.Name {
				return p, fmt.Errorf("Safetensors header disagrees with index for %s", name)
			}
			totalTensors++
			if p.Version == HubRangeVersion && tensor.Shape == nil {
				return p, fmt.Errorf("tensor %s is missing its Safetensors shape", name)
			}
			dataStart := file.Size - dataBytes
			tensor.Offsets = []int64{dataStart + tensor.Offsets[0], dataStart + tensor.Offsets[1]}
			key := name
			if p.Hybrid != nil {
				if strings.HasPrefix(name, "vision_tower.") {
					continue
				}
				var ok bool
				key, ok = strings.CutPrefix(name, "language_model.")
				if !ok {
					return p, fmt.Errorf("unexpected hybrid tensor %q", name)
				}
			}
			if err := p.assignKey(key, name, file.Name, tensor, covered, config.Tied != nil && *config.Tied); err != nil {
				return p, err
			}
		}
	}
	if (indexed && totalTensors != len(mapping)) || slices.Contains(covered, false) {
		return p, errors.New("checkpoint is missing indexed tensors or model layers")
	}
	if p.QwenMoE {
		if err := p.validateMoETensors(config.Experts); err != nil {
			return p, err
		}
	}
	p.checkNative(configRaw)
	if raw, _ := json.Marshal(p); len(raw) > maxHubMetadata {
		return p, errors.New("model placement plan exceeds its size limit")
	}
	return p, nil
}

func (p *HubPlan) assign(name, file string, tensor hubTensor, covered []bool, tied bool) error {
	return p.assignKey(name, name, file, tensor, covered, tied)
}

func (p *HubPlan) assignKey(key, name, file string, tensor hubTensor, covered []bool, tied bool) error {
	first, last := 0, len(p.Stages)-1
	switch {
	case strings.HasPrefix(key, "model.layers."):
		layerName, _, ok := strings.Cut(strings.TrimPrefix(key, "model.layers."), ".")
		layer, err := strconv.Atoi(layerName)
		if err != nil || !ok || layer < 0 || layer >= p.Layers {
			return fmt.Errorf("invalid layer tensor %q", name)
		}
		covered[layer] = true
		rank := slices.IndexFunc(p.Stages, func(s HubStage) bool { return layer < s.End })
		p.addTensor(rank, name, file, tensor)
	case strings.HasPrefix(key, "model.embed_tokens."):
		p.addTensor(first, name, file, tensor)
		if tied {
			p.addTensor(last, name, file, tensor)
		}
	case strings.HasPrefix(key, "model.norm."), strings.HasPrefix(key, "lm_head.") && !tied:
		p.addTensor(last, name, file, tensor)
	case strings.HasPrefix(key, "lm_head.") && tied:
		// MLX drops this alias when embeddings are tied.
	default:
		return fmt.Errorf("unsupported tensor layout for %q", name)
	}
	return nil
}

func (p *HubPlan) addTensor(rank int, name, file string, tensor hubTensor) {
	stage := &p.Stages[rank]
	stage.Tensors[name] = file
	stage.Weights += tensor.Offsets[1] - tensor.Offsets[0]
	if p.Version == HubRangeVersion {
		if stage.Ranges == nil {
			stage.Ranges = make(map[string]hubTensor)
		}
		stage.Ranges[name] = tensor
	}
}

func (p HubPlan) verifyIdentity(repo, revision, digest string, stages int) error {
	if (p.Version != 1 && p.Version != HubRangeVersion) || p.Repo != repo || p.Revision != revision || len(p.Stages) != stages {
		return errors.New("Hub plan does not match the signed model")
	}
	_, hash, err := p.Bundle()
	if err != nil || hash != digest {
		return errors.New("Hub plan digest does not match the signed model")
	}
	return nil
}

func CachedHubPlan(cache, repo, revision, digest string, stages int) (HubPlan, error) {
	var p HubPlan
	for rank := range stages {
		path := filepath.Join(cache, digest+"-"+stageDir(rank), hubPlanFile)
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(file, maxHubMetadata+1))
		file.Close()
		p = HubPlan{}
		if err == nil && len(raw) <= maxHubMetadata && json.Unmarshal(raw, &p) == nil && p.verifyIdentity(repo, revision, digest, stages) == nil {
			for _, asset := range p.Assets {
				if asset.Name != "config.json" || asset.Size > maxHubMetadata {
					continue
				}
				f, err := os.Open(filepath.Join(filepath.Dir(path), stageDir(rank), asset.Name))
				if err != nil {
					continue
				}
				config, err := io.ReadAll(io.LimitReader(f, maxHubMetadata+1))
				f.Close()
				if err == nil && hashBytes(config) == asset.Hash {
					p.checkNative(config)
					p.KVBytesPerLayer, _ = placement.KVPerLayer(config)
				}
			}
			return p, nil
		}
	}
	return HubPlan{}, errors.New("no verified cached Hub plan")
}
