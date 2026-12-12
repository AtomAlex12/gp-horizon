package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"nuxk.dev/horizon/core/internal/config"
)

const routingScopeTransitionState = "horizon-routing-scope-transition"

type routingScopeTransition struct {
	To     config.HorizonScope `json:"to,omitempty"`
	Before savedHorizonPolicy  `json:"before"`
}

func (s *DeviceScopes) ConfigureRoutingScope(mode config.HorizonScope, apply func(context.Context, bool, func() error) error) {
	s.routingScope = mode
	s.withRoutingScope = apply
}

func (s *DeviceScopes) effectiveScope() (config.HorizonScope, error) {
	if s.routingScope.Valid() {
		return s.routingScope, nil
	}
	policy, err := s.loadHorizon()
	if err != nil {
		return "", err
	}
	if policy.members() != nil {
		return config.ScopePolicy, nil
	}
	return config.ScopeGlobal, nil
}

// globalRouting is read under mu, like the settings and scope transitions.
// Agents where the scope switch is unavailable keep their legacy device API.
func (s *DeviceScopes) globalRouting() (bool, error) {
	if s.withRoutingScope == nil {
		return false, nil
	}
	mode, err := s.effectiveScope()
	return mode == config.ScopeGlobal, err
}

func (s *DeviceScopes) startPolicy(ctx context.Context, legacy deviceScopePolicy) error {
	clients, err := s.clients(ctx)
	if err != nil {
		return err
	}
	members := s.desiredMembers(proposedExclusions(deviceScopeView{deviceScopePolicy: legacy, Devices: clients}), clients)
	if err := s.horizon(ctx, members); err != nil {
		return err
	}
	_, err = s.saveHorizon(members)
	return err
}

func (s *DeviceScopes) applyRoutingScope(ctx context.Context, mode config.HorizonScope, legacy, recovering bool) error {
	return s.withRoutingScope(ctx, mode == config.ScopeGlobal, func() error {
		if mode == config.ScopePolicy {
			if recovering {
				return s.restoreInterruptedPolicy(ctx)
			}
			return s.restorePolicy(ctx)
		}
		if err := s.horizon(ctx, nil); err != nil {
			return err
		}
		if legacy {
			return s.restorePolicy(ctx)
		}
		return nil
	})
}

func (s *DeviceScopes) restoreInterruptedPolicy(ctx context.Context) error {
	saved, err := s.loadHorizon()
	if err != nil {
		return err
	}
	if saved.members() == nil || s.nativeHorizon == nil || s.horizonSelected && saved.Selected == nil {
		return s.restorePolicy(ctx)
	}
	actual, err := s.nativeHorizon(ctx)
	if err != nil {
		return err
	}
	if actual != nil {
		// Synchronize the shim with a partially removed native selection.
		// The journal still holds the selection to restore after that.
		if err := s.adoptHorizon(ctx, actual); err != nil {
			return err
		}
	}
	return s.horizon(ctx, saved.members())
}

func (s *DeviceScopes) recoverRoutingScope(ctx context.Context) (bool, error) {
	var pending routingScopeTransition
	if err := s.store.LoadJSON(routingScopeTransitionState, &pending); err != nil {
		return true, err
	}
	if !pending.To.Valid() {
		return false, nil
	}
	if pending.To != s.routingScope {
		if err := s.store.SaveJSON(horizonDeviceState, pending.Before); err != nil {
			return true, err
		}
	}
	mode, err := s.effectiveScope()
	if err == nil {
		err = s.applyRoutingScope(ctx, mode, s.routingScope == "" && mode == config.ScopeGlobal, true)
	}
	if err != nil {
		return true, err
	}
	return true, s.store.SaveJSON(routingScopeTransitionState, routingScopeTransition{})
}

func (s *DeviceScopes) saveRoutingScope(ctx context.Context, path string, next config.HorizonScope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	if _, err := s.recoverRoutingScope(ctx); err != nil {
		s.warning = err.Error()
		s.scopeUnknown = true
		return err
	}
	previous, err := s.effectiveScope()
	if err != nil {
		return err
	}
	if s.routingScope == next && s.warning == "" {
		return nil
	}
	oldMode := s.routingScope
	saved, err := s.loadHorizon()
	if err != nil {
		return err
	}
	if previous == config.ScopePolicy && next == config.ScopeGlobal && saved.members() != nil {
		saved, err = s.acceptNativeHorizon(ctx, saved)
		if err != nil && !errors.Is(err, errNativePolicyMissing) {
			return err
		}
	}
	if err := s.store.SaveJSON(routingScopeTransitionState, routingScopeTransition{To: next, Before: saved}); err != nil {
		return err
	}
	s.routingScope = next
	if err = s.applyRoutingScope(ctx, next, false, false); err == nil {
		err = config.SaveHorizonScope(path, next)
	}
	if err == nil {
		s.warning, s.nativeWarning, s.nativeDirty = "", "", false
		s.scopeUnknown = false
		// If cleanup fails, the saved config lets startup recognize a committed transition.
		_ = s.store.SaveJSON(routingScopeTransitionState, routingScopeTransition{})
		return nil
	}
	s.routingScope = oldMode
	rollback, stop := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer stop()
	saveErr := s.store.SaveJSON(horizonDeviceState, saved)
	restoreErr := s.applyRoutingScope(rollback, previous, oldMode == "" && previous == config.ScopeGlobal, true)
	if rollbackErr := errors.Join(saveErr, restoreErr); rollbackErr != nil {
		err = errors.Join(err, fmt.Errorf("не удалось восстановить прежний режим: %w", rollbackErr))
		s.scopeUnknown = true
	} else {
		_ = s.store.SaveJSON(routingScopeTransitionState, routingScopeTransition{})
		s.scopeUnknown = false
	}
	s.warning = err.Error()
	return err
}
