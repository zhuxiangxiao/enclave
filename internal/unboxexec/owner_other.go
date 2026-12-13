//go:build !unix

package unboxexec

import "os"

func checkSameOwner(_ os.FileInfo) error {
	return nil
}
