package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/kuberules"
	"github.com/bealerted/bealerted/internal/rules"
)

const (
	// kubernetesWait is how long a start or a reload waits for the rules of Kubernetes.
	kubernetesWait = 10 * time.Second
	// changesDelay is how long the changes of the objects are gathered, as they often come together.
	changesDelay = 2 * time.Second
)

// kubernetesRules follows the rules that are objects of Kubernetes. Its fields are protected by the
// lock of the reloads, except current, which is protected by the one of the service.
type kubernetesRules struct {
	// current is nil if the configuration has none.
	current *kuberules.Set
	// files are the rules that do not come from Kubernetes.
	files loaded
	// run has the context of Run, once it is called. Stop ends the requests of the current set.
	run  context.Context //nolint:containedctx // The requests of a reload must survive it.
	stop context.CancelFunc
	// replaced receives a value when current changes.
	replaced chan struct{}
}

// openKubernetesRules reads the rules at the start. An API that does not answer is not an error: its
// rules come later, and the others must be evaluated meanwhile.
func (s *Service) openKubernetesRules(files loaded, log *slog.Logger) ([]rules.File, error) {
	s.kubernetes.files, s.kubernetes.replaced = files, make(chan struct{}, 1)
	if len(files.config.KubernetesRules) == 0 {
		return files.rules, nil
	}
	set, err := kuberules.New(files.config.KubernetesRules, log)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubernetesWait)
	defer cancel()
	if err := set.Load(ctx); err != nil {
		log.Error("the rules of Kubernetes are not known yet, the program starts without them", "error", err)
	}
	reading := files.read(set)
	set.Use(reading)
	s.kubernetes.current = set
	return files.with(reading), nil
}

func (l loaded) read(set *kuberules.Set) kuberules.Reading {
	return set.Read(l.config.Resolve, l.templates, func(file rules.File) error { return evaluation.Check(l.config, []rules.File{file}) })
}

// with returns all the rules.
func (l loaded) with(r kuberules.Reading) []rules.File {
	return append(l.rules[:len(l.rules):len(l.rules)], r.Files...)
}

// kubernetesSet returns the current objects, or nil.
func (s *Service) kubernetesSet() *kuberules.Set {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kubernetes.current
}

// updateRules gives the rules of a new configuration to the engine. The rules of Kubernetes are read
// again only if their settings changed. It must be called with the lock of the reloads.
func (s *Service) updateRules(ctx context.Context, files loaded) error {
	set, before := s.kubernetesSet(), s.kubernetesSet()
	if !set.Same(files.config.KubernetesRules) {
		set = nil
		if len(files.config.KubernetesRules) > 0 {
			next, err := kuberules.New(files.config.KubernetesRules, s.log)
			if err != nil {
				return err
			}
			waiting, cancel := context.WithTimeout(ctx, kubernetesWait)
			defer cancel()
			// Without an answer, the rules of the previous settings would disappear.
			if err := next.Load(waiting); err != nil {
				return err
			}
			next.Follow(before)
			set = next
		}
	}
	var reading kuberules.Reading
	if set != nil {
		reading = files.read(set)
	}
	if err := s.engine.Update(ctx, files.config, files.with(reading)); err != nil {
		return err
	}
	s.kubernetes.files = files
	if set != nil {
		set.Use(reading)
	}
	if set == before {
		return nil
	}
	s.mu.Lock()
	s.kubernetes.current = set
	s.mu.Unlock()
	s.startKubernetes()
	return nil
}

// startKubernetes follows the current objects instead of the previous ones. It must be called with the
// lock of the reloads.
func (s *Service) startKubernetes() {
	if s.kubernetes.run == nil {
		return // Run does it.
	}
	if s.kubernetes.stop != nil {
		s.kubernetes.stop()
		s.kubernetes.stop = nil
	}
	if set := s.kubernetesSet(); set != nil {
		ctx, cancel := context.WithCancel(s.kubernetes.run)
		s.kubernetes.stop = cancel
		go set.Run(ctx)
	}
	select {
	case s.kubernetes.replaced <- struct{}{}:
	default:
	}
}

// followKubernetes evaluates the rules as they change, until the context is done.
func (s *Service) followKubernetes(ctx context.Context) {
	for {
		var changed <-chan struct{}
		if set := s.kubernetesSet(); set != nil {
			changed = set.Changed()
		}
		select {
		case <-ctx.Done():
			return
		case <-s.kubernetes.replaced:
			continue
		case <-changed:
		}
		timer := time.NewTimer(changesDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.refreshKubernetes(ctx)
	}
}

func (s *Service) refreshKubernetes(ctx context.Context) {
	s.reloading.Lock()
	defer s.reloading.Unlock()
	set := s.kubernetesSet()
	if set == nil {
		return
	}
	files := s.kubernetes.files
	reading := files.read(set)
	if !reading.Same(set.Last()) {
		if err := s.engine.Update(ctx, files.config, files.with(reading)); err != nil {
			if ctx.Err() == nil {
				s.log.Error("the new rules of Kubernetes cannot be used, the previous ones remain", "error", err)
			}
			return
		}
		s.log.Info("the rules of Kubernetes changed", "groups", len(s.status().Groups))
	}
	set.Use(reading)
}

type uiKubernetes struct {
	Name string `json:"name"`
	// Objects counts the PrometheusRule objects, invalid ones included.
	Objects int               `json:"objects"`
	Invalid []uiInvalidObject `json:"invalid"`
	// LastError is empty if the API of Kubernetes answers.
	LastError string `json:"lastError"`
}

type uiInvalidObject struct {
	// File is the name of the object, as in the rules.
	File  string `json:"file"`
	Error string `json:"error"`
	// Kept tells that its last valid rules are still evaluated.
	Kept bool `json:"kept"`
}

func newUIKubernetes(list []kuberules.Status) []uiKubernetes {
	all := []uiKubernetes{}
	for _, one := range list {
		about := uiKubernetes{one.Name, one.Objects, []uiInvalidObject{}, one.LastError}
		for _, problem := range one.Invalid {
			about.Invalid = append(about.Invalid, uiInvalidObject(problem))
		}
		all = append(all, about)
	}
	return all
}
