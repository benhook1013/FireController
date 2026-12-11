//go:build !linux

package reviewprocess

import (
	"io/fs"
	"os"
)

func repairUnreadableRunDirectory(*os.Root, string, fs.FileInfo) error {
	return fs.ErrPermission
}
