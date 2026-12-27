package updater

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func sameNPMPackage(root string, record ProcessRegistration) (bool, error) {
	// Use the logical package, not the old image npm may have renamed or
	// unlinked. Bind mounts can share this directory across mount namespaces.
	procRoot := filepath.Join("/proc", strconv.Itoa(record.PID), "root")
	same, err := comparePackageDirs(root, procRoot)
	if err == nil {
		err = VerifyProcess(record)
	}
	if err != nil {
		if !processAlive(record.PID) {
			return false, nil
		}
		return false, fmt.Errorf("cannot verify npm package for live Spynel process %d; check process-root access and retry: %w", record.PID, err)
	}
	return same, nil
}

func comparePackageDirs(root, procRoot string) (bool, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return false, fmt.Errorf("invalid npm package path")
	}
	local, err := os.Stat(root)
	if err != nil {
		return false, err
	}
	// Do not let a candidate-side symlink escape into the updater's filesystem.
	view, err := os.OpenRoot(procRoot)
	if err != nil {
		return false, err
	}
	defer view.Close()
	candidate, err := view.Stat(strings.TrimPrefix(root, "/"))
	if err != nil {
		return false, err
	}
	if !local.IsDir() || !candidate.IsDir() {
		return false, fmt.Errorf("expected npm package directories")
	}
	return os.SameFile(local, candidate), nil
}
