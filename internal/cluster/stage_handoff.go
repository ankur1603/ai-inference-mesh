package cluster

import (
	"encoding/json"
	"errors"
)

// StageHandoff authorizes retiring one old rank after the named replacement
// is ready. The worker independently verifies that readiness before applying it.
type StageHandoff struct {
	Revision    uint64 `json:"revision"`
	Model       string `json:"model"`
	Bundle      string `json:"bundle"`
	Rank        int    `json:"rank"`
	Replacement string `json:"replacement"`
}

func (h StageHandoff) signingDomain() (string, error) {
	if h.Revision == 0 || h.Model == "" || len(h.Model) > 128 || len(h.Bundle) != 64 ||
		h.Rank < 0 || h.Rank >= 256 || h.Replacement == "" || len(h.Replacement) > 128 {
		return "", errors.New("invalid stage handoff")
	}
	raw, err := json.Marshal(h)
	return "mesh-stage-handoff-v1/" + string(raw), err
}

func SignStageHandoff(dir string, desc Descriptor, peer string, challenge []byte, handoff StageHandoff) ([]byte, error) {
	domain, err := handoff.signingDomain()
	if err != nil {
		return nil, err
	}
	return signNodeChallenge(dir, desc, domain, peer, challenge)
}

func (desc Descriptor) VerifyStageHandoff(peer string, challenge, signature []byte, handoff StageHandoff) bool {
	domain, err := handoff.signingDomain()
	return err == nil && desc.verifyNodeChallenge(domain, peer, challenge, signature)
}
