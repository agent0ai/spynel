//go:build !linux

package updater

// Other platforms retain the existing registration and path checks.
func sameNPMPackage(string, ProcessRegistration) (bool, error) { return true, nil }
