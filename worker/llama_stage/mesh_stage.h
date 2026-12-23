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
void *mesh_stage_open(void *model, uint32_t context, int threads);
void mesh_stage_close(void *session);
int mesh_stage_forward(void *session, const float *input, int count, float *output);

#ifdef __cplusplus
}
#endif

#endif
