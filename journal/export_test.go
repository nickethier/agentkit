package journal

import (
	"io"
	"os"
)

// SetSyncHooks replaces the durability operations f performs, so tests can
// count them and inject failures. A nil hook keeps the current operation.
func SetSyncHooks(f *File, file func(*os.File) error, dir func(string) error) {
	if file != nil {
		f.sync.file = file
	}
	if dir != nil {
		f.sync.dir = dir
	}
}

// SetRecoveryRead replaces the read the recovery scan uses to inspect the
// data after a torn frame, so tests can inject I/O errors.
func SetRecoveryRead(f *File, read func(r io.ReaderAt, p []byte, off int64) (int, error)) {
	f.sync.scanRead = read
}
