package main

import "ai-inference-mesh/internal/artifact"

func markStageCacheAffinity(cache string, choices []assignment) {
	for i := range choices {
		choice := &choices[i]
		key := choice.model.ArtifactHash
		if choice.hub != nil {
			key = choice.model.Bundle
		}
		choice.cachePresent = artifact.StageCachePresent(cache, key, choice.rank)
	}
}
