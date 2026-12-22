package admin

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"monstrobook/internal/testassert"
)

func TestUploadRejectsEmptySanitizedTitleAndWritesAtomically(t *testing.T) {
	e := newEnv(t)
	root := t.TempDir()
	e.exec("UPDATE libraryFolders SET path = ? WHERE id = ?", root, abFolder)

	for _, badTitle := range []string{"..", ".", "CON", "???"} {
		fields := map[string]string{"title": badTitle, "library": audiobooks, "folder": abFolder}
		testassert.CheckStatus(t, e.do(listenerID, true, upload(t, fields, "track.mp3")), 400, "title %q", badTitle)
	}

	fields := map[string]string{"title": "Atomic Book", "library": audiobooks, "folder": abFolder}
	testassert.RequireStatus(t, e.do(listenerID, true, upload(t, fields, "track.mp3")), 200, "valid upload")
	bookDir := filepath.Join(root, "Atomic Book")
	entries, err := os.ReadDir(bookDir)
	testassert.NoError(t, err)
	if len(entries) != 1 || entries[0].Name() != "track.mp3" {
		t.Fatalf("entries = %v, want only [track.mp3]", entries)
	}

	// writeUpload propagates errors and leaves no temp file or partial target.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "bad.mp3")
	testassert.NoError(t, err)
	_, _ = part.Write([]byte("data"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/api/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	testassert.NoError(t, req.ParseMultipartForm(1<<20))
	defer func() { _ = req.MultipartForm.RemoveAll() }()
	hdr := req.MultipartForm.File["file"][0]

	missingDir := filepath.Join(root, "does-not-exist", "bad.mp3")
	if err := writeUpload(hdr, missingDir); err == nil {
		t.Fatal("expected error writing to nonexistent directory")
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("unexpected target file: %v", err)
	}
	rootEntries, _ := os.ReadDir(root)
	for _, entry := range rootEntries {
		if strings.HasPrefix(entry.Name(), "upload-") {
			t.Errorf("leftover temp file %s", entry.Name())
		}
	}
}

// The library item lookups of an upload run on Linux and in their macOS
// (case-insensitive, lower() on both sides like upstream) form.
func TestUploadPathLookupsPerPlatform(t *testing.T) {
	e := newEnv(t)
	h := &Handler{db: e.d}
	root := t.TempDir()
	itemDir := filepath.ToSlash(filepath.Join(root, "Author A", "Book B"))
	var id string
	if err := e.d.Get(t.Context(), &id, `SELECT id FROM libraryItems WHERE mediaType = 'book' LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	e.exec("UPDATE libraryItems SET path = ? WHERE id = ?", itemDir, id)
	upper := filepath.Join(root, "AUTHOR A", "BOOK B")
	for _, tc := range []struct {
		goos      string
		caseFolds bool
	}{{"linux", false}, {"darwin", true}} {
		t.Run(tc.goos, func(t *testing.T) {
			old := pathGOOS
			pathGOOS = tc.goos
			t.Cleanup(func() { pathGOOS = old })

			if _, found, err := h.itemAccessAt(t.Context(), itemDir); err != nil || !found {
				t.Fatalf("exact path: found=%v err=%v", found, err)
			}
			if _, found, err := h.itemAccessAt(t.Context(), upper); err != nil || found != tc.caseFolds {
				t.Fatalf("other case: found=%v err=%v, want found=%v", found, err, tc.caseFolds)
			}
			if _, found, err := h.parentLibraryItem(t.Context(), root, filepath.Join(upper, "Extra")); err != nil || found != tc.caseFolds {
				t.Fatalf("nested upload: found=%v err=%v, want found=%v", found, err, tc.caseFolds)
			}
		})
	}
}

func TestRollbackUploadPreservesConcurrentFilesAndRemovesEmptyCreated(t *testing.T) {
	t.Run("preserves concurrently added file in newly created directory", func(t *testing.T) {
		root := t.TempDir()
		authorDir := filepath.Join(root, "Author")
		bookDir := filepath.Join(authorDir, "Book")
		firstCreated, err := createUploadDir(bookDir)
		testassert.NoError(t, err)
		if firstCreated != authorDir {
			t.Fatalf("firstCreated = %q, want %q", firstCreated, authorDir)
		}

		ownFile := filepath.Join(bookDir, "own.mp3")
		testassert.NoError(t, reserveUploadFile(ownFile))
		concurrentFile := filepath.Join(bookDir, "concurrent.mp3")
		testassert.NoError(t, os.WriteFile(concurrentFile, []byte("committed"), 0o644))

		rollbackUpload(bookDir, firstCreated, true, []string{ownFile})

		if _, err := os.Stat(ownFile); !os.IsNotExist(err) {
			t.Fatalf("expected rolled-back file %q to be removed, stat err = %v", ownFile, err)
		}
		if data, err := os.ReadFile(concurrentFile); err != nil || string(data) != "committed" {
			t.Fatalf("expected concurrent file %q to survive, data=%q err=%v", concurrentFile, data, err)
		}
	})

	t.Run("removes newly created dir when empty and parent already existed", func(t *testing.T) {
		root := t.TempDir()
		bookDir := filepath.Join(root, "Book")
		firstCreated, err := createUploadDir(bookDir)
		testassert.NoError(t, err)
		if firstCreated != "" {
			t.Fatalf("firstCreated = %q, want empty", firstCreated)
		}

		ownFile := filepath.Join(bookDir, "own.mp3")
		testassert.NoError(t, reserveUploadFile(ownFile))

		rollbackUpload(bookDir, firstCreated, true, []string{ownFile})

		if _, err := os.Stat(bookDir); !os.IsNotExist(err) {
			t.Fatalf("expected empty created dir %q to be removed, stat err = %v", bookDir, err)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("expected existing root %q to remain, err = %v", root, err)
		}
	})

	t.Run("removeEmptyCreated continues past missing intermediate dirs", func(t *testing.T) {
		root := t.TempDir()
		first := filepath.Join(root, "a")
		deepest := filepath.Join(first, "b", "c")
		testassert.NoError(t, os.Mkdir(first, 0o755))

		removeEmptyCreated(deepest, first)

		if _, err := os.Stat(first); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be removed despite missing children, stat err = %v", first, err)
		}
	})
}
