package state

import (
	"os"
	"path/filepath"
	"strings"
)

// RecordOps makes f log each durability-relevant filesystem operation, with
// paths relative to its directory and temp names replaced by "tmp/*".
func RecordOps(f *File, log func(op string)) {
	rel := func(p string) string {
		r, err := filepath.Rel(f.dir, p)
		if err != nil {
			return p
		}
		if strings.HasPrefix(r, "tmp"+string(filepath.Separator)) {
			return "tmp/*"
		}
		return filepath.ToSlash(r)
	}
	inner := f.ops
	f.ops = fileOps{
		mkdir: func(p string) error {
			err := inner.mkdir(p)
			if err == nil {
				log("mkdir " + rel(p))
			}
			return err
		},
		createTemp: func(d string) (*os.File, error) {
			log("create " + rel(d) + "/*")
			return inner.createTemp(d)
		},
		create: func(p string) (*os.File, error) {
			log("create " + rel(p))
			return inner.create(p)
		},
		rename: func(from, to string) error {
			log("rename " + rel(from) + " -> " + rel(to))
			return inner.rename(from, to)
		},
		syncFile: func(fd *os.File) error {
			log("fsync " + rel(fd.Name()))
			return inner.syncFile(fd)
		},
		syncDir: func(p string) error {
			log("fsync-dir " + rel(p))
			return inner.syncDir(p)
		},
	}
}
