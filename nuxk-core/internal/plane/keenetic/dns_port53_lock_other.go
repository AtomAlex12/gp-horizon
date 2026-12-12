//go:build !linux

package keenetic

import "context"

// The Keenetic firewall callback only runs on Linux.
func lockDNSFirewall(context.Context, string) (func(), error) { return func() {}, nil }
