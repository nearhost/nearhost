package notify

import (
	"io/fs"
	"os"
	"runtime"

	"github.com/nearhost/nearhost/internal/config"
)

// writePrivate writes data to path as config.WriteFileAtomic does, and leaves
// the file readable by its user alone. WriteFileAtomic keeps the mode a file
// already has, so one left open to others is narrowed afterwards. On Windows
// modes mean nothing: the data directory's access list keeps it private.
func writePrivate(path string, data []byte) error {
	const private fs.FileMode = 0o600
	if err := config.WriteFileAtomic(path, data, private); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	return os.Chmod(path, private)
}
