package keenetic

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"nuxk.dev/horizon/core/internal/plane"
)

const (
	legacyDNSGroupDescription  = "nuxk Horizon — managed, do not edit"
	warpDNSGroup               = plane.GroupPrefix + string(plane.ModeWarp)
	vlessDNSGroup              = plane.GroupPrefix + string(plane.ModeVless)
	dnsGroupNameMigrationState = "dns-group-name-migration"
)

func dnsGroupDescription(group string) string {
	switch group {
	case warpDNSGroup:
		return "Horizon WARP / USQUE"
	case vlessDNSGroup:
		return "Horizon VLESS"
	default:
		return legacyDNSGroupDescription
	}
}

func legacyDNSGroupName(group, description string) bool {
	return description == "" || description == legacyDNSGroupDescription ||
		group == warpDNSGroup && description == "Horizon WARP"
}

type dnsGroupNameMigration struct {
	Done    bool     `json:"done,omitempty"`
	Pending []string `json:"pending,omitempty"`
}

// MigrateDNSGroupNames upgrades the labels of existing built-in DNS groups.
// The group keys are referenced by DNS routes and are never changed here.
func (b *Backend) MigrateDNSGroupNames(ctx context.Context, store plane.Store) error {
	var migration dnsGroupNameMigration
	if err := store.LoadJSON(dnsGroupNameMigrationState, &migration); err != nil {
		return err
	}
	if migration.Done {
		return nil
	}

	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	var current map[string]rciGroup
	if err := b.get(ctx, "object-group/fqdn", &current); err != nil {
		return err
	}
	if current == nil {
		return errors.New("KeeneticOS не вернул список доменных групп")
	}
	changed := false
	for _, name := range []string{warpDNSGroup, vlessDNSGroup} {
		group, exists := current[name]
		if !exists || !legacyDNSGroupName(name, group.Description) {
			continue
		}
		if !slices.Contains(migration.Pending, name) {
			// A later pass must be able to verify the result even if the
			// POST or the firmware save was interrupted.
			migration.Pending = append(migration.Pending, name)
			if err := store.SaveJSON(dnsGroupNameMigrationState, migration); err != nil {
				return err
			}
		}
		if err := b.post(ctx, fqdn(name, map[string]any{"description": dnsGroupDescription(name)})); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		current = nil
		if err := b.get(ctx, "object-group/fqdn", &current); err != nil {
			return err
		}
	}
	// Keenetic saves both names together. A partially confirmed migration
	// must wait even if a previous pass already applied one of the names.
	for _, name := range migration.Pending {
		if current[name].Description != dnsGroupDescription(name) {
			return fmt.Errorf("KeeneticOS не подтвердил имя списка %s", name)
		}
	}
	if len(migration.Pending) != 0 {
		if err := b.saveConfigurationLocked(ctx); err != nil {
			return err
		}
	}
	return store.SaveJSON(dnsGroupNameMigrationState, dnsGroupNameMigration{Done: true})
}
