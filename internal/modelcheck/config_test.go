package modelcheck

import (
	"strings"
	"testing"
)

// A hybrid model's KV cache is counted only on its full-attention layers, and
// its linear-attention layers keep a fixed state per request; without the
// linear layers' sizes every layer counts as full attention, the larger
// estimate.
func TestHybridAttentionCountsOnlyFullAttentionLayers(t *testing.T) {
	hybrid := `{"architectures":["Qwen3_5ForConditionalGeneration"],"model_type":"qwen3_5","text_config":{"num_hidden_layers":8,"hidden_size":1024,"num_attention_heads":8,"num_key_value_heads":2,"head_dim":128,"max_position_embeddings":4096,
		"layer_types":["linear_attention","linear_attention","linear_attention","full_attention","linear_attention","linear_attention","linear_attention","full_attention"],
		"linear_num_key_heads":4,"linear_num_value_heads":8,"linear_key_head_dim":64,"linear_value_head_dim":64,"linear_conv_kernel_dim":4,"mamba_ssm_dtype":"float32"}}`
	config, err := ParseConfig([]byte(hybrid))
	if err != nil {
		t.Fatal(err)
	}
	// 6 linear layers × (8 × 64 × 64 × 4 bytes of state + (2×4×64 + 8×64) × 3 × 2 bytes of convolution window).
	if config.FullAttentionLayers != 2 || config.RecurrentStateBytes != 6*(8*64*64*4+(2*4*64+8*64)*3*2) || config.KVCacheBytesPerToken() != 2*2*2*128*2 {
		t.Fatalf("hybrid config: full=%d state=%d kv=%d", config.FullAttentionLayers, config.RecurrentStateBytes, config.KVCacheBytesPerToken())
	}
	interval := strings.Replace(hybrid, `"layer_types":["linear_attention","linear_attention","linear_attention","full_attention","linear_attention","linear_attention","linear_attention","full_attention"],`, `"full_attention_interval":4,`, 1)
	if config, err = ParseConfig([]byte(interval)); err != nil || config.FullAttentionLayers != 2 || config.RecurrentStateBytes == 0 {
		t.Fatalf("full_attention_interval: %+v %v", config, err)
	}
	unsized := strings.Replace(hybrid, `"linear_num_value_heads":8,`, ``, 1)
	if config, err = ParseConfig([]byte(unsized)); err != nil || config.FullAttentionLayers != 0 || config.RecurrentStateBytes != 0 || config.KVCacheBytesPerToken() != 2*8*2*128*2 {
		t.Fatalf("unsized linear layers must count as full attention: %+v %v", config, err)
	}
	unknownKind := strings.Replace(hybrid, `"full_attention"]`, `"sliding_attention"]`, 1)
	if config, err = ParseConfig([]byte(unknownKind)); err != nil || config.FullAttentionLayers != 0 {
		t.Fatalf("an unknown layer kind must count as full attention: %+v %v", config, err)
	}
	config, _ = ParseConfig([]byte(hybrid))
	report := Evaluate(Model{Repository: "acme/hybrid", Commit: strings.Repeat("a", 40), Architectures: config.Architectures, Config: &config, ConfigState: ConfigRead, Weights: &Weights{Parameters: 1 << 30, ByDType: map[string]int64{"BF16": 1 << 30}}}, EvaluateOptions{ContextTokens: 4096, Concurrency: 2, GPUs: []GPU{{Name: "L4", MemoryGiB: 24}}})
	if want := config.KVCacheBytesPerToken()*4096*2 + config.RecurrentStateBytes*2; report.Memory.KVCacheBytes == nil || *report.Memory.KVCacheBytes != want || !strings.Contains(strings.Join(report.Memory.Assumptions, " "), "2 of 8 layers keep a full-length KV cache") {
		t.Fatalf("hybrid memory fit: %+v, want KV %d", report.Memory, want)
	}
}
