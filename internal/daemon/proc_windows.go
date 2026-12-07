//go:build windows

package daemon

import "syscall"

func detachAttr() *syscall.SysProcAttr {
	return nil
}

func acquireLock(_ string) (func(), error) {
	return func() {}, nil
}
