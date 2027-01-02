package catalogui

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/placement"
)

func gib(n int64) string { return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30)) }

type comparison struct {
	artifact.RoutePreview
	Failure string
	Live    []LivePlacementModel
}

func matchingPlacement(checkpoint artifact.HubInspection, models []LivePlacementModel) []LivePlacementModel {
	var matches []LivePlacementModel
	if !artifact.ValidHubRevision(checkpoint.Revision) {
		return matches
	}
	for _, model := range models {
		if model.Repo == checkpoint.Repo && model.Revision == checkpoint.Revision {
			matches = append(matches, model)
		}
	}
	return matches
}

func fitWorkload(v *catalogView) (artifact.FitWorkload, error) {
	var workload artifact.FitWorkload
	for _, field := range []struct {
		label, input string
		dest         *int
	}{
		{"Context per session", v.FitContext, &workload.Context},
		{"Concurrent sessions", v.FitSessions, &workload.Sessions},
	} {
		if field.input == "" {
			continue
		}
		n, err := strconv.Atoi(field.input)
		if err != nil || n < 1 {
			return workload, fmt.Errorf("%s must be a positive whole number", field.label)
		}
		*field.dest = n
	}
	return workload, workload.Validate()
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
	workload, err := fitWorkload(v)
	if err != nil {
		return err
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
			if r.PostForm.Get("action") == "compare" {
				result, err := artifact.CheckFullContext(r.Context(), repo, rev, offers, max(1, workload.Sessions), 0, 16)
				v.Previews[i].RoutePreview = result.RoutePreview
				if err != nil {
					v.Previews[i].Failure = err.Error()
				}
				return
			}
			result, err := artifact.PreviewHubWorkload(r.Context(), repo, rev, offers, workload)
			v.Previews[i].RoutePreview = result
			if err != nil {
				v.Previews[i].Failure = err.Error()
			}
		})
	}
	group.Wait()
	return nil
}
