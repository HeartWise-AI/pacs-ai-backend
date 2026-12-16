package service

import (
	"context"
	"errors"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/modelmanager"
)

type manualDrainer interface {
	WithManualDrain(context.Context, string, func() error) error
}

func (service *InferenceCommandService) withDrainedContainer(ctx context.Context, id string, action func(context.Context, string) error) error {
	if err := service.refuseLifecycleDuringDeployment(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	run := func() error {
		// A deployment could have started while the last prediction finished.
		if err := service.refuseLifecycleDuringDeployment(ctx); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return errors.New(apiError.InferenceUpgradeUnavailable)
		}
		if err := action(ctx, id); err != nil {
			return errors.New(apiError.DockerError)
		}
		return nil
	}
	if service.ModelManager == nil {
		return directPredictions.drain(ctx, id, run)
	}
	manager, ok := service.ModelManager.(manualDrainer)
	if !ok {
		return errors.New(apiError.InferenceUpgradeUnavailable)
	}
	err := manager.WithManualDrain(ctx, id, run)
	if errors.Is(err, modelmanager.ErrModelBusy) {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	return err
}

// Services are constructed per controller. Share the direct-mode gate across
// them, and discard each entry as soon as its last user leaves.
var directPredictions = directGate{entries: make(map[string]*directEntry)}

type directGate struct {
	mu      sync.Mutex
	entries map[string]*directEntry
}

type directEntry struct {
	active   int
	draining bool
	idle     chan struct{}
}

func (g *directGate) begin(id string) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.entries[id]
	if e == nil {
		e = &directEntry{}
		g.entries[id] = e
	}
	if e.draining {
		return nil, &modelmanager.AdmissionBlocked{}
	}
	e.active++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		e.active--
		if e.active == 0 {
			if e.draining {
				close(e.idle)
			} else {
				delete(g.entries, id)
			}
		}
	}, nil
}

func (g *directGate) drain(ctx context.Context, id string, action func() error) error {
	g.mu.Lock()
	e := g.entries[id]
	if e == nil {
		e = &directEntry{}
		g.entries[id] = e
	}
	if e.draining {
		g.mu.Unlock()
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	e.draining = true
	e.idle = make(chan struct{})
	if e.active == 0 {
		close(e.idle)
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		e.draining = false
		if e.active == 0 {
			delete(g.entries, id)
		}
		g.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return errors.New(apiError.InferenceUpgradeUnavailable)
	case <-e.idle:
		return action()
	}
}
