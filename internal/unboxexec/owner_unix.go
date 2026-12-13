//go:build unix

package unboxexec

import (
	"fmt"
	"os"
	"syscall"
)

func checkSameOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	euid := os.Geteuid()
	if euid >= 0 && st.Uid != uint32(euid) {
		return fmt.Errorf("uid mismatch: owner=%d, current=%d", st.Uid, euid)
	}
	return nil
}
