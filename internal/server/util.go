package server

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// pruneBackups keeps the newest `keep` cc-*.db files in dir.
func pruneBackups(dir string, keep int) error {
	m, err := filepath.Glob(filepath.Join(dir, "cc-*.db"))
	if err != nil {
		return err
	}
	sort.Strings(m) // date in the name sorts chronologically
	for len(m) > keep {
		if err := os.Remove(m[0]); err != nil && !strings.Contains(err.Error(), "not exist") {
			return err
		}
		m = m[1:]
	}
	return nil
}
