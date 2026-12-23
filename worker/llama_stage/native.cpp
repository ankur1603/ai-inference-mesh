#include "mesh_stage.h"

#include <ggml-backend.h>
#include <llama.h>

#include <cstdio>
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
          width(llama_model_n_embd(model)), context(nullptr, llama_free) {}

    std::string layer;
    int width;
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
    auto *loaded = static_cast<llama_model *>(model);
    char name[64] = {};
    char architecture[16] = {};
    return llama_model_meta_val_str(loaded, "general.name", name, sizeof(name)) >= 0 &&
        llama_model_meta_val_str(loaded, "general.architecture", architecture, sizeof(architecture)) >= 0 &&
        std::strcmp(name, "Qwen3 Mesh middle stage") == 0 && std::strcmp(architecture, "qwen3") == 0;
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
    try {
        if (count < 1 || count > 2048 ||
            uint64_t(session->position) + count > llama_n_ctx(session->context.get())) {
            return -1;
        }
        std::vector<llama_pos> positions(count);
        std::vector<int8_t> outputs(count, 1);
        for (int index = 0; index < count; index++) {
            positions[index] = session->position + index;
        }
        llama_batch batch{};
        batch.n_tokens = count;
        batch.embd = const_cast<float *>(input);
        batch.pos = positions.data();
        batch.logits = outputs.data();
        session->output = output;
        session->expected = size_t(count) * session->width * sizeof(float);
        session->captured = 0;
        const int rc = llama_decode(session->context.get(), batch);
        llama_synchronize(session->context.get());
        session->output = nullptr;
        if (rc != 0 || session->captured != session->expected) {
            return -2;
        }
        session->position += count;
        return 0;
    } catch (...) {
        session->output = nullptr;
        return -3;
    }
}
}
