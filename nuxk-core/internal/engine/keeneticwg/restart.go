package keeneticwg

import "context"

// RestoreProfile adopts the identity of a saved profile after reading the
// existing Keenetic interface. A restart never reapplies the configuration.
func (a *Adapter) RestoreProfile(ctx context.Context, id, protocol string, config []byte) error {
	target, err := profileFromConfig(protocol, config)
	if err != nil || id == "" {
		return errNativeConfig
	}
	if a.Provisionable() {
		present, err := a.managedPresent(ctx)
		if err != nil {
			return err
		}
		if !present {
			return errNativeMissing
		}
	}
	current, err := a.readNativeProfile(ctx)
	if err != nil {
		return err
	}
	status, err := a.nativeStatus(ctx)
	if err != nil {
		return err
	}
	if target.mtu == 0 {
		target.mtu = current.mtu
	}
	if !sameNativeRegistration(target, current, status) {
		return errNativeIdentity
	}
	if !nativeProfileEqual(target, current) {
		return errNativeSnapshot
	}
	a.profileID.Store(&id)
	return nil
}
