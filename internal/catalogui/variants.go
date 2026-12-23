package catalogui

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/placement"
)

func gib(n int64) string { return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30)) }

type comparison struct {
	artifact.RoutePreview
	Failure string
}

func (e editor) variants(r *http.Request, v *catalogView) error {
	v.Query = hubRepository(strings.TrimSpace(r.PostForm.Get("query")))
	switch r.PostForm.Get("action") {
	case "discover":
		v.Searched = true
		var err error
		v.Variants, err = artifact.PublishedVariants(r.Context(), v.Query)
		return err
	case "preview":
		if v.StageCount != "" && v.StageCount != "auto" {
			return errors.New("clear the stage count to preview automatic placement")
		}
	}
	picks := r.PostForm["pick"]
	if r.PostForm.Get("action") == "preview" {
		picks = []string{hubRepository(v.Path) + "@" + v.RevisionName}
	} else {
		if len(picks) == 0 || len(picks) > 4 {
			return errors.New("choose between one and four variants to compare")
		}
		for _, pick := range picks {
			repo, rev, _ := strings.Cut(pick, "@")
			if !artifact.ValidHubRepo(repo) || !artifact.ValidHubRevision(rev) {
				return errors.New("invalid published revision")
			}
		}
	}
	var offers []placement.Offer
	if e.offers != nil {
		offers = e.offers(r.Context())
	}
	v.Previews = make([]comparison, len(picks))
	var group sync.WaitGroup
	for i, pick := range picks {
		group.Go(func() {
			repo, rev, _ := strings.Cut(pick, "@")
			result, err := artifact.PreviewHub(r.Context(), repo, rev, offers)
			v.Previews[i].RoutePreview = result
			if err != nil {
				v.Previews[i].Failure = err.Error()
			}
		})
	}
	group.Wait()
	return nil
}
