package nfqws2

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// RunLocked replaces the helper with the adapter. The shell holds descriptor 9
// until it exits and closes it explicitly before starting any daemon.
func RunLocked(args []string) error {
	if len(args) < 2 {
		return errors.New("NFQWS2: команда адаптера не задана")
	}
	fd, err := syscall.Open("/opt/var/run/nuxk-nfqws2.lock", syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fmt.Errorf("NFQWS2: не удалось открыть блокировку: %w", err)
	}
	defer syscall.Close(fd)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return fmt.Errorf("NFQWS2: не удалось взять блокировку: %w", err)
		}
		if time.Now().After(deadline) {
			return errors.New("NFQWS2: уже выполняется другая операция")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if fd != 9 {
		if err := syscall.Dup3(fd, 9, 0); err != nil {
			return fmt.Errorf("NFQWS2: не удалось передать блокировку адаптеру: %w", err)
		}
		defer syscall.Close(9)
		syscall.CloseOnExec(fd)
	}
	if err := os.Setenv("NUXK_NFQWS2_LOCKED", "1"); err != nil {
		return err
	}
	return syscall.Exec("/bin/sh", append([]string{"sh"}, args...), os.Environ())
}
