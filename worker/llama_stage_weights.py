"""Create a native llama.cpp model containing only the approved Qwen3 blocks."""

import gguf
import numpy as np

from qwen_stage_weights import pop_weight, read_weights, validate_qwen_stage


# llama.cpp uses local block numbers. The stage's Mesh identity keeps global ranks.
TENSORS = {
    "input_layernorm": "attn_norm",
    "post_attention_layernorm": "ffn_norm",
    "self_attn.q_proj": "attn_q",
    "self_attn.k_proj": "attn_k",
    "self_attn.v_proj": "attn_v",
    "self_attn.o_proj": "attn_output",
    "self_attn.q_norm": "attn_q_norm",
    "self_attn.k_norm": "attn_k_norm",
    "mlp.gate_proj": "ffn_gate",
    "mlp.up_proj": "ffn_up",
    "mlp.down_proj": "ffn_down",
}


def add_stage_metadata(writer, config, start, end, role):
    hidden = config["hidden_size"]
    writer.add_name(f"Qwen3 Mesh {role} stage")
    writer.add_context_length(config["max_position_embeddings"])
    writer.add_embedding_length(hidden)
    writer.add_block_count(end - start)
    writer.add_feed_forward_length(config["intermediate_size"])
    writer.add_head_count(config["num_attention_heads"])
    writer.add_head_count_kv(config["num_key_value_heads"])
    head_dim = config["head_dim"]
    writer.add_key_length(head_dim)
    writer.add_value_length(head_dim)
    writer.add_rope_dimension_count(head_dim)
    writer.add_rope_freq_base(config.get("rope_theta", 10000))
    writer.add_layer_norm_rms_eps(config["rms_norm_eps"])
    # Token IDs on the wire come from the signed Hugging Face tokenizer.
    # llama.cpp only uses this vocabulary to size the embedding and logits.
    vocab = config["vocab_size"] if role != "middle" else 3
    writer.add_tokenizer_model("llama")
    writer.add_token_list(["<unk>", "<s>", "</s>"] + [f"mesh_{i}" for i in range(3, vocab)])
    writer.add_token_types([2, 3, 3] + [1] * (vocab - 3))
    writer.add_unk_token_id(0)
    writer.add_bos_token_id(1)
    writer.add_eos_token_id(2)


def write_stage_gguf(path, directory, index, config, start, end, *, role="middle"):
    validate_qwen_stage(config)
    if role not in ("ingress", "middle", "egress"):
        raise ValueError("unsupported native stage role")
    weights = read_weights(directory, index)
    hidden = config["hidden_size"]
    quantization = config.get("quantization", {})
    writer = gguf.GGUFWriter(path, "qwen3", use_temp_file=True)
    try:
        add_stage_metadata(writer, config, start, end, role)
        vocab = config["vocab_size"] if role != "middle" else 3
        if role == "middle":
            embedding = np.zeros((3, hidden), dtype=np.float16)
        else:
            # Egress runs from activations. The loader aliases its output to
            # token_embd when no separate output tensor is provided.
            prefix = "model.embed_tokens"
            if role == "egress" and not config["tie_word_embeddings"]:
                prefix = "lm_head"
            embedding = pop_weight(weights, prefix, quantization)
            if embedding.shape != (vocab, hidden):
                raise ValueError("invalid Qwen3 endpoint projection size")
        writer.add_tensor("token_embd.weight", embedding.astype(np.float16, copy=False))
        norm = pop_weight(weights, "model.norm", quantization) if role == "egress" else np.ones(hidden)
        writer.add_tensor("output_norm.weight", norm.astype(np.float32, copy=False))
        for layer in range(start, end):
            for source, destination in TENSORS.items():
                prefix = f"model.layers.{layer}.{source}"
                tensor = pop_weight(weights, prefix, quantization)
                tensor = tensor.astype(np.float16 if tensor.ndim == 2 else np.float32, copy=False)
                writer.add_tensor(f"blk.{layer - start}.{destination}.weight", tensor)
        if weights:
            raise ValueError("unrecognized tensors in Qwen3 native stage")
        writer.write_header_to_file()
        writer.write_kv_data_to_file()
        writer.write_tensors_to_file()
    finally:
        writer.close()
