package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"ai-inference-mesh/internal/cluster"
)

type workerAssignment struct {
	Model string
	Rank  int
	State string
}

type workerServing struct {
	Paused      bool
	Assignments []workerAssignment
}

type stageControl struct {
	marker string
	mu     sync.Mutex
	view   workerServing
	change chan struct{}
}

func openStageControl(dir string) (*stageControl, error) {
	marker := filepath.Join(dir, "serving-paused")
	_, err := os.Stat(marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return &stageControl{marker: marker, view: workerServing{Paused: err == nil}, change: make(chan struct{}, 1)}, nil
}

func (c *stageControl) snapshot() workerServing {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.view
}

func (c *stageControl) assignments(value []workerAssignment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.view.Assignments = value
}

func (c *stageControl) pause(value bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value == c.view.Paused {
		return nil
	}
	if value {
		if err := cluster.WritePrivate(c.marker, nil); err != nil {
			return err
		}
	} else if err := os.Remove(c.marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	c.view.Paused = value
	select {
	case c.change <- struct{}{}:
	default:
	}
	return nil
}
