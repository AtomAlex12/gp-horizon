package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

type selectionMACs interface {
	PrepareSelection(context.Context, []string) error
	ReplaceSelection(context.Context, []string) error
	ClearSelection(context.Context) error
}

// The API serializes updates. During a transition, only devices selected both
// before and after the change are eligible for DNS and userspace WARP.
type devicePolicyRuntime struct {
	macs             selectionMACs
	checkNFQWS       func(context.Context, string, []string) error
	applyNFQWS       func(context.Context, string, []string) error
	checkNativeNFQWS func(context.Context, string, []string) error
	adoptNFQWS       func(context.Context, string, []string) error
	checkRoutes      func(context.Context) error
	routePolicy      func(context.Context, bool) error
	bindDNS          func(context.Context, bool) error
	dnsClients       func(context.Context, []string) error
	previousDNS      func(context.Context) ([]string, error)
	verifyDNS        func(context.Context) error
	selected         []string
}

func (p *devicePolicyRuntime) Apply(ctx context.Context, selected []string) error {
	return p.apply(ctx, selected, p.checkNFQWS, p.applyNFQWS)
}

func (p *devicePolicyRuntime) Adopt(ctx context.Context, selected []string) error {
	return p.apply(ctx, selected, p.checkNativeNFQWS, p.adoptNFQWS)
}

func (p *devicePolicyRuntime) apply(ctx context.Context, selected []string, checkNFQWS, applyNFQWS func(context.Context, string, []string) error) error {
	if selected == nil {
		// Only a rollback before the initial Horizon save restores legacy mode.
		if err := p.routePolicy(ctx, false); err != nil {
			return err
		}
		if err := applyNFQWS(ctx, "all", nil); err != nil {
			return err
		}
		if err := p.bindDNS(ctx, false); err != nil {
			return err
		}
		p.selected = nil
		return p.macs.ClearSelection(ctx)
	}
	if err := p.checkRoutes(ctx); err != nil {
		return err
	}
	if err := checkNFQWS(ctx, "selected", selected); err != nil {
		return err
	}
	previous := p.selected
	if previous == nil && p.previousDNS != nil {
		// After a restart, the router may still protect the existing
		// selection. Read those assignments before changing any rules.
		var err error
		previous, err = p.previousDNS(ctx)
		if err != nil {
			return fmt.Errorf("чтение действующих назначений DNS Horizon: %w", err)
		}
	}
	retained := slices.DeleteFunc(slices.Clone(selected), func(id string) bool { return !slices.Contains(previous, id) })
	if err := p.macs.PrepareSelection(ctx, retained); err != nil {
		return fmt.Errorf("маршрутизация WARP: %w", err)
	}
	if err := p.bindDNS(ctx, true); err != nil {
		return fmt.Errorf("политика DNS: %w", err)
	}
	if err := p.dnsClients(ctx, retained); err != nil {
		return fmt.Errorf("назначение DNS по устройствам: %w", err)
	}
	if err := applyNFQWS(ctx, "selected", selected); err != nil {
		return err
	}
	if err := p.routePolicy(ctx, true); err != nil {
		return fmt.Errorf("маршрутизация Horizon: %w", err)
	}
	if !slices.Equal(retained, selected) {
		if err := p.dnsClients(ctx, selected); err != nil {
			return fmt.Errorf("назначение DNS по устройствам: %w", err)
		}
	}
	if err := p.waitForDNS(ctx); err != nil {
		return fmt.Errorf("разделение DNS для устройств: %w", err)
	}
	if err := p.macs.ReplaceSelection(ctx, selected); err != nil {
		return err
	}
	p.selected = slices.Clone(selected)
	return nil
}

func (p *devicePolicyRuntime) waitForDNS(ctx context.Context) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if err = p.verifyDNS(ctx); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}
	return err
}
