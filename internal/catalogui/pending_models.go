package catalogui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
)

type modelIntent struct {
	Alias, Repo, Revision, Waiting          string
	Context, Sessions, Stages, ReferenceGiB int
	ReferenceWorkers                        int
}

type pendingModelStore struct {
	sync.Mutex
	path string
}

func (p *pendingModelStore) read() (map[string]modelIntent, error) {
	values := make(map[string]modelIntent)
	raw, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return values, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, errors.New("invalid saved model approvals")
	}
	return values, nil
}

func (p *pendingModelStore) write(values map[string]modelIntent) error {
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p.path), ".model-approvals-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p.path)
}

func (p *pendingModelStore) save(intent modelIntent) error {
	p.Lock()
	defer p.Unlock()
	values, err := p.read()
	if err != nil {
		return err
	}
	if len(values) >= 128 && values[intent.Alias].Alias == "" {
		return errors.New("too many models waiting for capacity")
	}
	values[intent.Alias] = intent
	return p.write(values)
}

func (p *pendingModelStore) list() ([]modelIntent, error) {
	p.Lock()
	defer p.Unlock()
	values, err := p.read()
	list := make([]modelIntent, 0, len(values))
	for _, entry := range values {
		list = append(list, entry)
	}
	slices.SortFunc(list, func(a, b modelIntent) int { return strings.Compare(a.Alias, b.Alias) })
	return list, err
}

func (p *pendingModelStore) cancel(alias string) error {
	p.Lock()
	defer p.Unlock()
	values, err := p.read()
	if err != nil || values[alias].Alias == "" {
		return err
	}
	delete(values, alias)
	return p.write(values)
}

func (p *pendingModelStore) setWaiting(intent modelIntent, waiting string) error {
	p.Lock()
	defer p.Unlock()
	values, err := p.read()
	if err != nil || values[intent.Alias] != intent || waiting == intent.Waiting {
		return err
	}
	intent.Waiting = waiting
	values[intent.Alias] = intent
	return p.write(values)
}

func (e editor) publishIntent(intent modelIntent, fit artifact.FullContextFit) (bool, error) {
	e.pending.Lock()
	defer e.pending.Unlock()
	values, err := e.pending.read()
	if err != nil || values[intent.Alias] != intent {
		return false, err
	}
	if fit.Model.Repo != intent.Repo || fit.Model.Revision != intent.Revision || fit.Model.Context != intent.Context {
		return false, errors.New("the checkpoint differs from the saved approval")
	}
	if _, err := cluster.PublishFullContextModel(e.dir, intent.Alias, fit); err != nil {
		return false, err
	}
	e.store.Refresh()
	delete(values, intent.Alias)
	return true, e.pending.write(values)
}

func (e editor) retryPending(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		e.reconcilePending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e editor) reconcilePending(ctx context.Context) {
	list, err := e.pending.list()
	if err != nil {
		log.Printf("read pending model approvals: %v", err)
		return
	}
	if len(list) == 0 || e.offers == nil {
		return
	}
	query, cancel := context.WithTimeout(ctx, 10*time.Second)
	offers := e.offers(query)
	cancel()
	for _, intent := range list {
		hosts := make(map[string]bool)
		for _, offer := range offers {
			if offer.Valid() && offer.Runtime == "mlx" && offer.FullContextSessions >= intent.Sessions {
				hosts[offer.Host] = true
			}
		}
		if ctx.Err() != nil {
			return
		}
		if len(hosts) < 2 {
			if err := e.pending.setWaiting(intent, fmt.Sprintf("%d devices have a compatible runtime and enough session slots. At least two are needed.", len(hosts))); err != nil {
				log.Printf("update approval status for %s: %v", intent.Alias, err)
			}
			continue
		}
		attempt, stop := context.WithTimeout(ctx, 90*time.Second)
		fit, err := artifact.CheckFullContext(attempt, intent.Repo, intent.Revision, offers, intent.Sessions, intent.Stages, intent.ReferenceGiB)
		stop()
		if err == nil && ctx.Err() == nil {
			if len(fit.Route) > 0 {
				published, publishErr := e.publishIntent(intent, fit)
				err = publishErr
				if published && err == nil {
					// Let placement start before spending this capacity again.
					return
				}
			} else {
				waiting := fit.Waiting
				if fit.Model.Reason != "" {
					waiting = fit.Model.Reason
				}
				err = e.pending.setWaiting(intent, waiting)
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("retry approval for %s: %v", intent.Alias, err)
		}
	}
}

func positiveForm(value string, fallback, maximum int) (int, error) {
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > maximum {
		return 0, fmt.Errorf("Enter a whole number between 1 and %d.", maximum)
	}
	return n, nil
}

func (e editor) fullContext(w http.ResponseWriter, r *http.Request, view catalogView, approve bool) {
	fail := func(err error) {
		view.Error = err.Error()
		e.render(w, r, http.StatusUnprocessableEntity, view)
	}
	view.Path = hubRepository(view.Path)
	sessions, err := positiveForm(view.FitSessions, 1, artifact.MaxFitPreviewSessions)
	if err != nil {
		fail(fmt.Errorf("Concurrent sessions: %w", err))
		return
	}
	stages := 0
	if view.StageCount != "" && view.StageCount != "auto" {
		stages, err = positiveForm(view.StageCount, 0, 256)
		if err != nil || stages < 2 {
			fail(errors.New("Enter a stage count between 2 and 256, or use Auto."))
			return
		}
	}
	reference, err := positiveForm(view.ReferenceGiB, 16, 1024)
	if err != nil {
		fail(fmt.Errorf("Reference worker memory: %w", err))
		return
	}
	query, stop := context.WithTimeout(r.Context(), 90*time.Second)
	defer stop()
	offers := e.capacityOffers(query)
	fit, err := artifact.CheckFullContext(query, view.Path, view.RevisionName, offers, sessions, stages, reference)
	if err != nil {
		fail(err)
		return
	}
	view.FullFit = &fit
	if !approve || !fit.Model.Compatible {
		e.render(w, r, http.StatusOK, view)
		return
	}
	// Approval targets the immutable revision shown in the preview.
	if !artifact.ValidHubRevision(view.RevisionName) || view.RevisionName != fit.Model.Revision {
		fail(errors.New("Review the pinned checkpoint and use the approval button in the capacity estimate."))
		return
	}
	if view.Alias == "" {
		_, name, _ := strings.Cut(view.Path, "/")
		view.Alias = strings.ToLower(name)
	}
	intent := modelIntent{Alias: view.Alias, Repo: fit.Model.Repo, Revision: fit.Model.Revision,
		Context: fit.Model.Context, Sessions: sessions, Stages: stages, ReferenceGiB: reference,
		Waiting: fit.Waiting, ReferenceWorkers: fit.ReferenceWorkers}
	if err := e.pending.save(intent); err != nil {
		fail(err)
		return
	}
	if len(fit.Route) != 0 {
		published, err := e.publishIntent(intent, fit)
		if err != nil {
			fail(err)
			return
		}
		if published {
			http.Redirect(w, r, "/catalog?saved=1", http.StatusSeeOther)
			return
		}
	}
	http.Redirect(w, r, "/catalog#waiting-models", http.StatusSeeOther)
}
