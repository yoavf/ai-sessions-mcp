package adapters

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveProjectPath(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(filepath.Join(real, "project"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
	resolvedReal, err := filepath.EvalSymlinks(real) // The temp dir may itself be a link
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		filepath.Join(real, "project"):          filepath.Join(resolvedReal, "project"),
		filepath.Join(link, "project"):          filepath.Join(resolvedReal, "project"),
		filepath.Join(link, "project") + "/":    filepath.Join(resolvedReal, "project"),
		filepath.Join(link, "deleted", "inner"): filepath.Join(resolvedReal, "deleted", "inner"),
		"/no-such-directory/project":            filepath.Clean("/no-such-directory/project"),
	} {
		if got := ResolveProjectPath(path); got != want {
			t.Errorf("ResolveProjectPath(%q) = %q, want %q", path, got, want)
		}
	}

	t.Chdir(filepath.Join(real, "project"))
	if got, want := ResolveProjectPath("."), filepath.Join(resolvedReal, "project"); got != want {
		t.Errorf("ResolveProjectPath(\".\") = %q, want %q", got, want)
	}
}
