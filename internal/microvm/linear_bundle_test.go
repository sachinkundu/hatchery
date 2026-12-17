package microvm

import "testing"

func TestIsSafeLinearContextFilename(t *testing.T) {
	t.Parallel()

	valid := []string{
		"SAC-460.md",
		"docs/architecture-rfc.md",
		"attachments/spec.pdf",
		"attachments/shot.png",
		"attachments/photo.jpg",
		"attachments/photo.jpeg",
		"attachments/anim.webp",
		"attachments/clip.gif",
		"attachments/diagram.svg",
		"attachments/notes.md",
		"attachments/log.txt",
		"attachments/metrics.csv",
		"attachments/config.json",
		"attachments/values.yaml",
		"attachments/values.yml",
	}
	for _, name := range valid {
		if !IsSafeLinearContextFilename(name) {
			t.Errorf("IsSafeLinearContextFilename(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		".md",
		".hidden.md",
		"../escape.md",
		"/etc/passwd",
		"docs/../escape.md",
		"docs/sub/nested.md",
		"docs/.hidden.md",
		"docs/spec.pdf",
		"attachments/sub/file.png",
		"attachments/.hidden.png",
		"attachments/.pdf",
		"attachments/evil.sh",
		"attachments/archive.zip",
		"attachments/video.mov",
		"attachments\\spec.pdf",
		"attachments/bad\x00.pdf",
		"other/file.md",
		"spec.pdf",
	}
	for _, name := range invalid {
		if IsSafeLinearContextFilename(name) {
			t.Errorf("IsSafeLinearContextFilename(%q) = true, want false", name)
		}
	}
}
