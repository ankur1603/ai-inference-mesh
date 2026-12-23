package placement

import (
	"encoding/json"
	"errors"
)

type modelMemory struct {
	HeadDim int64 `json:"head_dim"`
	Hidden  int64 `json:"hidden_size"`
	Heads   int64 `json:"num_attention_heads"`
	KVHeads int64 `json:"num_key_value_heads"`
	Context int64 `json:"max_position_embeddings"`
}

// KVPerLayer conservatively allows four bytes per key/value element.
func KVPerLayer(raw []byte) (int64, error) {
	return KVAtContext(raw, ContextTokens)
}

func KVAtContext(raw []byte, tokens int) (int64, error) {
	if tokens < 1 || tokens > MaxContextTokens {
		return 0, errors.New("invalid context for KV sizing")
	}
	var c modelMemory
	if err := json.Unmarshal(raw, &c); err != nil {
		return 0, err
	}
	if c.HeadDim == 0 && c.Heads > 0 {
		c.HeadDim = c.Hidden / c.Heads
	}
	if c.KVHeads == 0 {
		c.KVHeads = c.Heads
	}
	if c.HeadDim < 1 || c.HeadDim > 16384 || c.KVHeads < 1 || c.KVHeads > 1024 || c.Context < 1 {
		return 0, errors.New("invalid model configuration for KV sizing")
	}
	return c.HeadDim * c.KVHeads * 8 * min(c.Context, int64(tokens)), nil
}
