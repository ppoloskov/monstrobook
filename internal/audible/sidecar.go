package audible

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"monstrobook/internal/db"
)

const maxSidecarBytes = 4 << 20

type libationSidecar struct {
	ContentReference struct {
		ACR  string `json:"acr"`
		ASIN string `json:"asin"`
	} `json:"ContentReference"`
}

// sidecarACR reads Libation's `<title> [<ASIN>].metadata.json` beside the audio
// file. It never writes to the media folder. The ACR is used only when
// ContentReference.asin matches the book.
func sidecarACR(book libraryBook, asin string) string {
	dir := bookDir(book)
	if dir == "" || asin == "" {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	suffix := " [" + asin + "].metadata.json"
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToUpper(name), strings.ToUpper(suffix)) {
			continue
		}
		if acr := readSidecarACR(filepath.Join(dir, name), asin); acr != "" {
			return acr
		}
	}
	return ""
}

func bookDir(book libraryBook) string {
	path := strings.TrimSpace(db.Val(book.Path))
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err == nil && !info.IsDir() {
		return filepath.Dir(path)
	}
	return path
}

func readSidecarACR(path, asin string) string {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > maxSidecarBytes {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc libationSidecar
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(doc.ContentReference.ASIN), asin) {
		return ""
	}
	return strings.TrimSpace(doc.ContentReference.ACR)
}
