package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type Store struct {
	Descriptor Descriptor
	path       string
	wake       chan struct{}
	mu         sync.RWMutex
	current    Catalog
	changed    chan struct{}
}

func OpenStore(dir string) (*Store, error) {
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return nil, err
	}
	store := &Store{Descriptor: desc, path: filepath.Join(dir, cachedCatalog), wake: make(chan struct{}, 1), changed: make(chan struct{})}
	raw, err := readRecord(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	store.current, err = desc.VerifyCatalog(raw)
	if err != nil {
		return nil, fmt.Errorf("read cached catalog: %w", err)
	}
	return store, nil
}

// Changed closes when a new catalog is installed. Subscribe before reading Current.
func (s *Store) Changed() <-chan struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.changed
}

func (s *Store) Current() (Catalog, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cat := s.current
	cat.Body.Models = slices.Clone(cat.Body.Models)
	if round := cat.Body.RoutePlacement; round != nil {
		copy := *round
		copy.Targets = slices.Clone(round.Targets)
		cat.Body.RoutePlacement = &copy
	}
	cat.Signature = slices.Clone(cat.Signature)
	return cat, cat.Body.Revision != 0
}

func (s *Store) apply(raw []byte) (Catalog, error) {
	cat, err := s.Descriptor.VerifyCatalog(raw)
	if err != nil {
		return cat, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cat.Body.Revision < s.current.Body.Revision {
		return cat, errors.New("catalog revision is older than the cached revision")
	}
	if cat.Body.Revision == s.current.Body.Revision {
		if !bytes.Equal(cat.Signature, s.current.Signature) {
			return cat, errors.New("conflicting catalogs have the same revision")
		}
		return cat, nil
	}
	if err := writeFile(s.path, raw); err != nil {
		return cat, err
	}
	s.current = cat
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
	log.Printf("cluster catalog revision %d (%d models)", cat.Body.Revision, len(cat.Body.Models))
	return cat, nil
}

// Refresh wakes the catalog sync after a local edit.
func (s *Store) Refresh() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type CatalogTransport interface {
	PutCatalog(context.Context, string, []byte) error
	FetchCatalog(context.Context, string) ([]byte, error)
}

// Sync refreshes the local catalog while the daemon is running.
func (s *Store) Sync(ctx context.Context, transport CatalogTransport, source string) {
	key := s.Descriptor.CatalogKey()
	var publishedRevision uint64
	var refreshAt time.Time
	var sourceError string
	for ctx.Err() == nil {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		raw, err := transport.FetchCatalog(readCtx, key)
		cancel()
		if err == nil {
			if _, err := s.apply(raw); err != nil {
				log.Printf("ignore fetched catalog: %v", err)
			}
		}

		if source != "" {
			raw, err := readRecord(source)
			var cat Catalog
			if err == nil {
				cat, err = s.apply(raw)
			}
			if err != nil {
				if err.Error() != sourceError {
					log.Printf("ignore catalog source: %v", err)
					sourceError = err.Error()
				}
			} else {
				sourceError = ""
				if cat.Body.Revision != publishedRevision || time.Now().After(refreshAt) {
					writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					err := transport.PutCatalog(writeCtx, key, raw)
					cancel()
					if err == nil {
						publishedRevision = cat.Body.Revision
						refreshAt = time.Now().Add(time.Hour)
					}
				}
			}
		}

		delay := 4*time.Second + time.Duration(rand.IntN(3000))*time.Millisecond
		if source == "" {
			if _, ok := s.Current(); ok {
				delay += 8 * time.Second
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}
