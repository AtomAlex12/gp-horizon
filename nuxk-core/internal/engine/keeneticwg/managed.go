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

const (
	managedDescription      = "Horizon-WARP-Managed"
	managedInternetPriority = 1
)

var (
	errNativeOccupied = errors.New("интерфейс WireGuard Keenetic занят другим подключением")
	errNativeMissing  = errors.New("выберите и примените профиль WARPSCOUT, чтобы создать WireGuard Keenetic")
	errNativeCleanup  = errors.New("не удалось подтвердить удаление созданного интерфейса WireGuard Keenetic")
	errNativeWAN      = errors.New("для создания WireGuard Keenetic нужен активный выход в интернет с приоритетом выше WireGuard")
)

type nativeInterface struct {
	Type           string `json:"type"`
	Description    string `json:"description"`
	Global         bool   `json:"global"`
	DefaultGateway bool   `json:"defaultgw"`
	Priority       int    `json:"priority"`
	Connected      string `json:"connected"`
}

// NewManaged discovers an already managed interface or reserves an unused ID
// in memory. No interface is created until a saved profile is applied.
func NewManaged(ctx context.Context, savedID string) (*Adapter, error) {
	return newManaged(ctx, savedID, readNativeInventory, command)
}

func newManaged(ctx context.Context, savedID string, inventory func(context.Context) (map[string]nativeInterface, error), run func(context.Context, string) (string, error)) (*Adapter, error) {
	if err := checkVersion(ctx, run); err != nil {
		return nil, err
	}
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
	id := owned
	if savedID != "" && owned != savedID {
		if owned != "" || !validID.MatchString(savedID) || occupied[strings.ToLower(savedID)] {
			return nil, errNativeOccupied
		}
		// Reserve the same free slot after an external deletion.
		id = savedID
	}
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
	a.run = run
	a.inventory = inventory
	a.configured.Store(owned != "")
	return a, nil
}

func readNativeInventory(ctx context.Context) (map[string]nativeInterface, error) {
	data, err := readNativeRCI(ctx, "show/interface")
	var entries map[string]nativeInterface
	if err != nil || json.Unmarshal(data, &entries) != nil || len(entries) == 0 {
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

func readNativeInterface(ctx context.Context, id string) ([]byte, error) {
	return readNativeRCI(ctx, "show/interface/"+id)
}

func readNativeRCI(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:79/rci/"+path, nil)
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
	if err != nil || len(data) > limit {
		return nil, errNativeSnapshot
	}
	return data, nil
}

func managedWireguard(entry nativeInterface) bool {
	return strings.EqualFold(entry.Type, "Wireguard") && entry.Description == managedDescription
}

func (a *Adapter) Provisionable() bool { return a.inventory != nil }

func (a *Adapter) nativeInventory(ctx context.Context) (map[string]nativeInterface, error) {
	if a.inventory != nil {
		return a.inventory(ctx)
	}
	if a.manualInventory != nil {
		return a.manualInventory(ctx)
	}
	return nil, errNativeSnapshot
}

func (a *Adapter) readNativeSlot(ctx context.Context) (nativeInterface, bool, error) {
	entries, err := a.nativeInventory(ctx)
	if err != nil || len(entries) == 0 {
		return nativeInterface{}, false, errNativeSnapshot
	}
	for id := range entries {
		if id != a.id && strings.EqualFold(id, a.id) {
			return nativeInterface{}, false, errNativeOccupied
		}
	}
	entry, found := entries[a.id]
	return entry, found, nil
}

func (a *Adapter) managedPresent(ctx context.Context) (bool, error) {
	entry, found, err := a.readNativeSlot(ctx)
	if err == errNativeSnapshot {
		return false, err
	}
	if found && managedWireguard(entry) {
		return true, nil
	}
	a.configured.Store(false)
	a.profileID.Store(nil)
	if found {
		return false, errNativeOccupied
	}
	return false, err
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

func (a *Adapter) stageManagedCreation(ctx context.Context, id string, config []byte, target nativeProfile) (func() error, func() error) {
	var attempted, created, marked bool
	create := "interface " + a.id
	stage := func() error {
		if err := a.confirmVacant(ctx); err != nil {
			return err
		}
		if err := a.checkManagedWANPriority(ctx); err != nil {
			return err
		}
		attempted = true
		// KeeneticOS rejects description commands until the interface exists.
		if err := a.writeProfileCommand(ctx, create); err != nil {
			return errNativeWrite
		}
		entry, found, err := a.readNativeSlot(ctx)
		if err != nil || !found {
			return errNativeSnapshot
		}
		if !strings.EqualFold(entry.Type, "Wireguard") || entry.Description != "" {
			return errNativeOccupied
		}
		created = true
		if err := a.writeProfileCommand(ctx, create+" description "+managedDescription); err != nil {
			return errNativeWrite
		}
		present, err := a.managedPresent(ctx)
		if err != nil || !present {
			return errNativeSnapshot
		}
		marked = true
		// Keenetic permits only global interfaces in the Horizon policy.
		// Set and confirm the lowest priority before loading peer settings.
		priority := strconv.Itoa(managedInternetPriority)
		if err := a.Stop(ctx); err != nil {
			return err
		}
		if err := a.writeProfileCommand(ctx, create+" ip global "+priority); err != nil {
			return errNativeWrite
		}
		current, err := a.readNativeProfileSnapshot(ctx, true)
		if err != nil || current.global != priority {
			return errNativeSnapshot
		}
		// Firmware may change the priority during import.
		if err := a.applyImportedProfile(ctx, config, target, priority, true); err != nil {
			return err
		}
		if present, err := a.managedPresent(ctx); err != nil || !present {
			return errNativeSnapshot
		}
		if err := a.checkManagedWANPriority(ctx); err != nil {
			return err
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
		entry, present, err := a.readNativeSlot(recovery)
		if err != nil {
			return errNativeCleanup
		}
		if present {
			// Creation must be acknowledged and the empty slot observed.
			// It can still be blank if marking failed.
			hasMarker := managedWireguard(entry)
			unmarked := !marked && strings.EqualFold(entry.Type, "Wireguard") && entry.Description == ""
			if !created || (!hasMarker && !unmarked) {
				a.configured.Store(false)
				a.profileID.Store(nil)
				return errNativeCleanup
			}
			if hasMarker {
				// The importer can leave the interface running on failure.
				_ = a.Stop(recovery)
				present, err = a.managedPresent(recovery)
				if err != nil {
					return errNativeCleanup
				}
			}
			if present {
				_ = a.writeProfileCommand(recovery, "no interface "+a.id)
				if exists, err := a.managedPresent(recovery); err != nil || exists {
					return errNativeCleanup
				}
			}
		}
		a.configured.Store(false)
		a.profileID.Store(nil)
		attempted = false
		return nil
	}
	return stage, restore
}

func (a *Adapter) checkManagedWANPriority(ctx context.Context) error {
	entries, err := a.nativeInventory(ctx)
	if err != nil {
		return errNativeWAN
	}
	found := false
	for id, entry := range entries {
		if !entry.DefaultGateway {
			continue
		}
		if found || strings.EqualFold(id, a.id) || strings.EqualFold(entry.Type, "Wireguard") ||
			strings.EqualFold(entry.Type, "OpkgTun") || !entry.Global ||
			entry.Connected != "yes" || entry.Priority <= managedInternetPriority {
			return errNativeWAN
		}
		found = true
	}
	if !found {
		return errNativeWAN
	}
	return nil
}
