package workflowrt

import (
	"archive/tar"
	"fmt"
	"strings"
	"time"
)

const MaxMaterializeDesignChunkB64Bytes = 96 << 10

func IsValidApprovedDesignBundleKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func SplitMaterializeDesignChunks(data string, maxChunkBytes int) []string {
	if maxChunkBytes <= 0 || len(data) <= maxChunkBytes {
		return []string{data}
	}
	chunks := make([]string, 0, (len(data)+maxChunkBytes-1)/maxChunkBytes)
	for start := 0; start < len(data); start += maxChunkBytes {
		end := min(start+maxChunkBytes, len(data))
		chunks = append(chunks, data[start:end])
	}
	return chunks
}

func MaterializeDesignChunkCommand(chunks []string, idx int) string {
	switch idx {
	case 0:
		return buildMaterializeApprovedDesignChunkStartCommand(chunks[idx])
	case len(chunks) - 1:
		return buildMaterializeApprovedDesignChunkFinishCommand(chunks[idx])
	default:
		return buildMaterializeApprovedDesignChunkAppendCommand(chunks[idx])
	}
}

func IsSafeFlatArchiveFilename(name string) bool {
	if name == "" || name != strings.TrimSpace(name) {
		return false
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func WriteCleanTarRegularFile(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(data)),
		ModTime:  time.Unix(0, 0).UTC(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write visual bundle header %q: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("write visual bundle body %q: %w", name, err)
	}
	return nil
}
