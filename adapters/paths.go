package adapters

import "path/filepath"

// ResolveProjectPath returns the absolute path of a project with symlinks
// resolved, so that two names for the same directory compare equal. Projects
// are often gone by the time their sessions are searched, so parts of the path
// that no longer exist are kept as they are.
func ResolveProjectPath(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	existing, missing := absolute, ""
	for {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			return filepath.Join(resolved, missing)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return absolute
		}
		missing = filepath.Join(filepath.Base(existing), missing)
		existing = parent
	}
}
