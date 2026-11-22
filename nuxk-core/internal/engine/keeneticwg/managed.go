package keeneticwg

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const managedDescription = "Horizon-WARP-Managed"

var (
	errNativeOccupied = errors.New("интерфейс WireGuard Keenetic занят другим подключением")
	errNativeMissing  = errors.New("выберите и примените профиль WARPSCOUT, чтобы создать WireGuard Keenetic")
	errNativeCleanup  = errors.New("не удалось подтвердить удаление созданного интерфейса WireGuard Keenetic")
)

type nativeInterface struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

// NewManaged discovers an already managed interface or reserves an unused ID
// in memory. No interface is created until a saved profile is applied.
func NewManaged(ctx context.Context, savedID string) (*Adapter, error) {
	return newManaged(ctx, savedID, readNativeInventory)
}

func newManaged(ctx context.Context, savedID string, inventory func(context.Context) (map[string]nativeInterface, error)) (*Adapter, error) {
	entries, err := inventory(ctx)
	if err != nil || len(entries) == 0 {
		return nil, errNativeSnapshot
	}

	owned := ""
	occupied := make(map[string]bool, len(entries))
	for id, entry := range entries {
		canonical := strings.ToLower(id)
		if occupied[canonical] {
			return nil, errNativeSnapshot
		}
		occupied[canonical] = true
		if !validID.MatchString(id) || !managedWireguard(entry) {
			continue
		}
		if owned != "" {
			return nil, errors.New("обнаружено несколько интерфейсов WireGuard Keenetic с меткой Horizon")
		}
		owned = id
	}
	if savedID != "" && owned != savedID {
		return nil, errNativeOccupied
	}
	id := owned
	if id == "" {
		for index := range 16 {
			candidate := "Wireguard" + strconv.Itoa(index)
			if !occupied[strings.ToLower(candidate)] {
				id = candidate
				break
			}
		}
		if id == "" {
			return nil, errors.New("для WARP нет свободного интерфейса WireGuard Keenetic")
		}
	}
	a := New(id, "nwg"+strings.TrimPrefix(id, "Wireguard"))
	a.inventory = inventory
	a.configured.Store(owned != "")
	return a, nil
}

func readNativeInventory(ctx context.Context) (map[string]nativeInterface, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:79/rci/show/interface", nil)
	if err != nil {
		return nil, errNativeSnapshot
	}
	response, err := nativeRCIClient.Do(req)
	if err != nil {
		return nil, errNativeSnapshot
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errNativeSnapshot
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	var entries map[string]nativeInterface
	if err != nil || len(data) > limit || json.Unmarshal(data, &entries) != nil || len(entries) == 0 {
		return nil, errNativeSnapshot
	}
	typed := false
	for id, entry := range entries {
		if id == "" || entry.Type == "" && strings.HasPrefix(strings.ToLower(id), "wireguard") {
			return nil, errNativeSnapshot
		}
		typed = typed || entry.Type != ""
	}
	if !typed {
		return nil, errNativeSnapshot
	}
	return entries, nil
}

func managedWireguard(entry nativeInterface) bool {
	return strings.EqualFold(entry.Type, "Wireguard") && entry.Description == managedDescription
}

func (a *Adapter) Provisionable() bool { return a.inventory != nil }

func (a *Adapter) managedPresent(ctx context.Context) (bool, error) {
	entries, err := a.inventory(ctx)
	if err != nil || len(entries) == 0 {
		return false, errNativeSnapshot
	}
	for id := range entries {
		if id != a.id && strings.EqualFold(id, a.id) {
			a.configured.Store(false)
			a.profileID.Store(nil)
			return false, errNativeOccupied
		}
	}
	if entry, found := entries[a.id]; found && managedWireguard(entry) {
		return true, nil
	}
	a.configured.Store(false)
	a.profileID.Store(nil)
	if _, found := entries[a.id]; found {
		return false, errNativeOccupied
	}
	return false, nil
}

func (a *Adapter) confirmVacant(ctx context.Context) error {
	config, err := a.run(ctx, "show running-config")
	if err != nil {
		return errNativeSnapshot
	}
	foundInterface := false
	for _, line := range strings.Split(config, "\n") {
		if indentation(line) != 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "interface" {
			continue
		}
		foundInterface = true
		if strings.EqualFold(fields[1], a.id) {
			return errNativeOccupied
		}
	}
	if !foundInterface {
		return errNativeSnapshot
	}
	present, err := a.managedPresent(ctx)
	if err == nil && present {
		return errNativeOccupied
	}
	return err
}

func (a *Adapter) stageManagedCreation(ctx context.Context, id string, target nativeProfile) (func() error, func() error) {
	attempted := false
	prefix := "interface " + a.id + " "
	stage := func() error {
		if err := a.confirmVacant(ctx); err != nil {
			return err
		}
		attempted = true
		// Describing the new ID creates and marks it in the same CLI command.
		if err := a.writeProfileCommand(ctx, prefix+"description "+managedDescription); err != nil {
			return errNativeWrite
		}
		present, err := a.managedPresent(ctx)
		if err != nil || !present {
			return errNativeSnapshot
		}
		if err := a.Stop(ctx); err != nil {
			return err
		}
		if err := a.writeProfileCommand(ctx, prefix+"wireguard private-key "+target.privateKey); err != nil {
			return errNativeWrite
		}
		if err := a.writeProfileCommand(ctx, prefix+"wireguard peer "+target.peerKey); err != nil {
			return errNativeWrite
		}
		if err := a.changeNativeProfile(ctx, nativeProfile{}, target); err != nil {
			return err
		}
		actual, err := a.readNativeProfile(ctx)
		if err != nil {
			return err
		}
		status, err := a.nativeStatus(ctx)
		if err != nil || status.running || !sameNativeRegistration(target, actual, status) {
			return errNativeIdentity
		}
		a.configured.Store(true)
		a.profileID.Store(&id)
		return nil
	}
	restore := func() error {
		if !attempted {
			return nil
		}
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		present, err := a.managedPresent(recovery)
		if err != nil {
			return errNativeCleanup
		}
		if present {
			// A stage failure can precede the switch engine's own Stop call.
			// Recheck ownership after trying to stop before deleting a slot.
			_ = a.Stop(recovery)
			present, err = a.managedPresent(recovery)
			if err != nil {
				return errNativeCleanup
			}
			if present {
				_ = a.writeProfileCommand(recovery, "no interface "+a.id)
				if exists, err := a.managedPresent(recovery); err != nil || exists {
					return errNativeCleanup
				}
			}
		}
		attempted = false
		return nil
	}
	return stage, restore
}
