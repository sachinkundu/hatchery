package cfgloader

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadConfigFile(t *testing.T) {
	root := t.TempDir()
	nestedDir := filepath.Join(root, "app")
	if err := os.MkdirAll(nestedDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	want := []byte("port: 8080\n")
	if err := os.WriteFile(filepath.Join(nestedDir, "config.yaml"), want, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	outside := filepath.Join(filepath.Dir(root), "outside.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	t.Cleanup(func() { _ = os.Remove(outside) })

	got, err := ReadConfigFile(root, "app/config.yaml")
	if err != nil {
		t.Fatalf("ReadConfigFile valid: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	for _, bad := range []string{"", "../outside.txt", "app/../../outside.txt", "/etc/passwd", "missing.yaml"} {
		if _, err := ReadConfigFile(root, bad); err == nil {
			t.Fatalf("ReadConfigFile(%q) expected error, got nil", bad)
		}
	}
}
