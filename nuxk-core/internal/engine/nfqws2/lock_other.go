//go:build !linux

package nfqws2

import "errors"

func RunLocked(args []string) error {
	return errors.New("блокировка NFQWS2 доступна только в Linux")
}
