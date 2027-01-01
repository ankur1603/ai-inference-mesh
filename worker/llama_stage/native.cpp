#include "mesh_stage.h"

#include <ggml-backend.h>
#include <llama.h>

#include <cstdio>
#include <cmath>
#include <cstdint>
#include <cstring>
#include <memory>
#include <string>
#include <vector>

namespace {
using Model = std::unique_ptr<llama_model, decltype(&llama_model_free)>;
using Context = std::unique_ptr<llama_context, decltype(&llama_free)>;

struct Session {
    explicit Session(const llama_model *model)
        : layer("l_out-" + std::to_string(llama_model_n_layer(model) - 1)),
          width(llama_model_n_embd(model)), role(mesh_stage_role(const_cast<llama_model *>(model))),
          vocab(llama_model_get_vocab(model)), context(nullptr, llama_free) {}

    std::string layer;
    int width;
    int role;
    const llama_vocab *vocab;
    int position = 0;
    float *output = nullptr;
    size_t expected = 0;
    size_t captured = 0;
    Context context;
};

// Capture the residual stream before llama.cpp applies its final normalization.
bool capture(ggml_tensor *tensor, bool ask, void *user) {
    auto &session = *static_cast<Session *>(user);
    if (session.output == nullptr || session.layer != ggml_get_name(tensor)) {
        return !ask;
    }
    if (ask) {
        return true;
    }
    const size_t size = ggml_nbytes(tensor);
    if (tensor->type != GGML_TYPE_F32 || tensor->ne[0] != session.width ||
        !ggml_is_contiguous(tensor) || size > session.expected - session.captured) {
        return false;
    }
    auto *bytes = reinterpret_cast<char *>(session.output);
    ggml_backend_tensor_get(tensor, bytes + session.captured, 0, size);
    session.captured += size;
    return true;
}

int decode(Session &session, const float *input, const int32_t *tokens, int count, float *output, bool logits) {
    try {
        if (count < 1 || count > 2048 ||
            uint64_t(session.position) + count > llama_n_ctx(session.context.get())) {
            return -1;
        }
        std::vector<llama_pos> positions(count);
        std::vector<int8_t> outputs(count, output != nullptr ? 1 : 0);
        if (logits) {
            outputs.back() = 1;
        }
        for (int index = 0; index < count; index++) {
            positions[index] = session.position + index;
        }
        llama_batch batch{};
        batch.n_tokens = count;
        batch.token = const_cast<int32_t *>(tokens);
        batch.embd = const_cast<float *>(input);
        batch.pos = positions.data();
        batch.logits = outputs.data();
        session.output = output;
        session.expected = output == nullptr ? 0 : size_t(count) * session.width * sizeof(float);
        session.captured = 0;
        const int rc = llama_decode(session.context.get(), batch);
        llama_synchronize(session.context.get());
        session.output = nullptr;
        if (rc != 0 || session.captured != session.expected) {
            return -2;
        }
        session.position += count;
        return 0;
    } catch (...) {
        session.output = nullptr;
        return -3;
    }
}
} // namespace

extern "C" {
void *mesh_stage_load(const char *path) {
    llama_backend_init();
    llama_log_set([](ggml_log_level level, const char *message, void *) {
        if (level >= GGML_LOG_LEVEL_WARN) {
            std::fputs(message, stderr);
        }
    }, nullptr);
    auto params = llama_model_default_params();
    params.n_gpu_layers = 0;
    return llama_model_load_from_file(path, params);
}

void mesh_stage_unload(void *model) {
    llama_model_free(static_cast<llama_model *>(model));
}

int mesh_stage_hidden(void *model) {
    return llama_model_n_embd(static_cast<llama_model *>(model));
}

int mesh_stage_is_middle(void *model) {
    return mesh_stage_role(model) == MESH_STAGE_MIDDLE;
}

int mesh_stage_role(void *model) {
    auto *loaded = static_cast<llama_model *>(model);
    char name[64] = {};
    char architecture[16] = {};
    if (llama_model_meta_val_str(loaded, "general.name", name, sizeof(name)) < 0 ||
        llama_model_meta_val_str(loaded, "general.architecture", architecture, sizeof(architecture)) < 0 ||
        std::strcmp(architecture, "qwen3") != 0) {
        return -1;
    }
    if (std::strcmp(name, "Qwen3 Mesh ingress stage") == 0) return MESH_STAGE_INGRESS;
    if (std::strcmp(name, "Qwen3 Mesh middle stage") == 0) return MESH_STAGE_MIDDLE;
    if (std::strcmp(name, "Qwen3 Mesh egress stage") == 0) return MESH_STAGE_EGRESS;
    return -1;
}

void *mesh_stage_open(void *loaded_model, uint32_t context, int threads) {
    auto *model = static_cast<llama_model *>(loaded_model);
    try {
        auto session = std::make_unique<Session>(model);
        auto params = llama_context_default_params();
        params.n_ctx = context;
        params.n_batch = 2048;
        params.n_ubatch = 512;
        params.n_threads = threads;
        params.n_threads_batch = threads;
        params.cb_eval = capture;
        params.cb_eval_user_data = session.get();
        session->context.reset(llama_init_from_model(model, params));
        return session->context ? session.release() : nullptr;
    } catch (...) {
        return nullptr;
    }
}

void mesh_stage_close(void *session) {
    delete static_cast<Session *>(session);
}

int mesh_stage_forward(void *handle, const float *input, int count, float *output) {
    auto *session = static_cast<Session *>(handle);
    if (session->role != MESH_STAGE_MIDDLE || !input || !output) return -1;
    return decode(*session, input, nullptr, count, output, false);
}

int mesh_stage_ingress(void *handle, const int32_t *tokens, int count, float *output) {
    auto *session = static_cast<Session *>(handle);
    if (session->role != MESH_STAGE_INGRESS || !tokens || !output || count < 1 || count > 2048) return -1;
    const int vocabulary = llama_vocab_n_tokens(session->vocab);
    for (int i = 0; i < count; ++i) {
        if (tokens[i] < 0 || tokens[i] >= vocabulary) return -1;
    }
    return decode(*session, nullptr, tokens, count, output, false);
}

int mesh_stage_egress(void *handle, const float *input, int count, int sample,
                     float temperature, float top_p, uint32_t seed, int32_t *token) {
    auto *session = static_cast<Session *>(handle);
    if (session->role != MESH_STAGE_EGRESS || !input || (sample && !token) ||
        !std::isfinite(temperature) || temperature < 0 || temperature > 2 ||
        !std::isfinite(top_p) || top_p <= 0 || top_p > 1) return -1;
    const int status = decode(*session, input, nullptr, count, nullptr, sample != 0);
    if (status != 0 || !sample) return status;
    using Sampler = std::unique_ptr<llama_sampler, decltype(&llama_sampler_free)>;
    Sampler sampler(temperature == 0 ? llama_sampler_init_greedy() :
                    llama_sampler_chain_init(llama_sampler_chain_default_params()), llama_sampler_free);
    if (!sampler) return -3;
    if (temperature != 0) {
        llama_sampler_chain_add(sampler.get(), llama_sampler_init_temp(temperature));
        llama_sampler_chain_add(sampler.get(), llama_sampler_init_top_p(top_p, 1));
        llama_sampler_chain_add(sampler.get(), llama_sampler_init_dist(seed));
    }
    *token = llama_sampler_sample(sampler.get(), session->context.get(), -1);
    return *token >= 0 && *token < llama_vocab_n_tokens(session->vocab) ? 0 : -3;
}
}
