#ifndef MESH_STAGE_H
#define MESH_STAGE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

void *mesh_stage_load(const char *path);
void mesh_stage_unload(void *model);
int mesh_stage_hidden(void *model);
int mesh_stage_is_middle(void *model);
enum mesh_stage_role_id { MESH_STAGE_INGRESS = 0, MESH_STAGE_MIDDLE = 1, MESH_STAGE_EGRESS = 2 };
int mesh_stage_role(void *model);
void *mesh_stage_open(void *model, uint32_t context, int threads);
void mesh_stage_close(void *session);
int mesh_stage_forward(void *session, const float *input, int count, float *output);
int mesh_stage_ingress(void *session, const int32_t *tokens, int count, float *output);
int mesh_stage_egress(void *session, const float *input, int count, int sample,
                     float temperature, float top_p, uint32_t seed, int32_t *token);

#ifdef __cplusplus
}
#endif

#endif
