//go:build !linux

package reviewprocess

import (
	"io/fs"
	"os"
)

func repairUnreadableLoginDirectory(*os.Root, fs.FileInfo) error {
	return fs.ErrPermission
}
