package health

import (
	"io/fs"
	"os"
	"path/filepath"
)

// Only a missing root (first boot) counts as an empty directory.
func dirSize(root string) (int64, error) {
	var total int64
	staging := filepath.Join(root, "tmp")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == root && d == nil && os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if path == root && !d.IsDir() {
			return &fs.PathError{Op: "readdir", Path: root, Err: fs.ErrInvalid}
		}
		if path == staging && d.IsDir() {
			return filepath.SkipDir
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
