package podcast

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"monstrobook/internal/db"
)

// episodeIDs is the fixture podcast's episodes, at least two.
func episodeIDs(t *testing.T, r *rig) []string {
	t.Helper()
	var ids []string
	if err := r.d.Select(context.Background(), &ids, `SELECT id FROM podcastEpisodes WHERE podcastId=? ORDER BY id`, testPod); err != nil {
		t.Fatal(err)
	}
	if len(ids) < 2 {
		t.Fatalf("fixture has %d episodes", len(ids))
	}
	return ids
}

func refsJSON(pairs ...string) string {
	var refs []episodeRef
	for i := 0; i+1 < len(pairs); i += 2 {
		refs = append(refs, episodeRef{pairs[i], pairs[i+1]})
	}
	data, _ := json.Marshal(map[string]any{"episodes": refs})
	return string(data)
}

func TestBatchGetEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	body := refsJSON(testItem, ids[1], testItem, "missing", testItem, ids[0])
	w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", body)
	var got struct {
		Episodes []struct {
			ID            string         `json:"id"`
			LibraryItemID string         `json:"libraryItemId"`
			AudioTrack    map[string]any `json:"audioTrack"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != 200 || err != nil {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	if len(got.Episodes) != 2 || got.Episodes[0].ID != ids[1] || got.Episodes[1].ID != ids[0] || got.Episodes[0].LibraryItemID != testItem || got.Episodes[0].AudioTrack == nil {
		t.Fatalf("episodes in request order, missing skipped: %s", w.Body)
	}
	for _, bad := range []string{`{}`, `{"episodes":[]}`, `{"episodes":[{"libraryItemId":"x"}]}`, refsJSON(testItem, ids[0], testItem, ids[0]), `[`} {
		if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", bad); w.Code != 400 {
			t.Errorf("%s: %d, want 400", bad, w.Code)
		}
	}
	r.sql(t, `UPDATE users SET permissions = json_set(permissions, '$.accessAllLibraries', json('false'), '$.librariesAccessible', json('[]')) WHERE username='trial-listener'`)
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", body); w.Code != 403 {
		t.Errorf("podcast in a library the user cannot access: %d, want 403", w.Code)
	}
}

func TestBatchUpdateEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	update := `[{"libraryItemId":"` + testItem + `","episodeId":"` + ids[0] + `","payload":{"title":"One"}},` +
		`{"libraryItemId":"` + testItem + `","episodeId":"` + ids[1] + `","payload":{"title":"Two","chapters":[{"title":"c","start":0}]}}]`
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/update", update); w.Code != 403 {
		t.Fatalf("listener: %d", w.Code)
	}
	w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", update)
	if w.Code != 200 || !jsonEqual(t, w.Body.Bytes(), `{"success":true,"updates":2}`) {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	var titles []string
	if err := r.d.Select(context.Background(), &titles, `SELECT title FROM podcastEpisodes WHERE id IN (?, ?) ORDER BY id`, ids[0], ids[1]); err != nil || !slices.Equal(titles, []string{"One", "Two"}) {
		t.Fatalf("titles %v %v", titles, err)
	}
	if got := len(r.events); got != 1 {
		t.Errorf("%d events, want one item_updated", got)
	}
	// The same payload again changes nothing.
	if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", update); !jsonEqual(t, w.Body.Bytes(), `{"success":true,"updates":0}`) {
		t.Fatalf("unchanged: %s", w.Body)
	}
	for body, code := range map[string]int{
		`[{"libraryItemId":"` + testItem + `","episodeId":"` + ids[0] + `"}]`:                  400, // no payload
		`[{"libraryItemId":"` + testItem + `","episodeId":"` + ids[0] + `","payload":null}]`:   400,
		`[{"libraryItemId":"` + testItem + `","episodeId":"missing","payload":{"title":"x"}}]`: 404,
		`{"episodes":[]}`: 400,
	} {
		if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", body); w.Code != code {
			t.Errorf("%s: %d, want %d", body, w.Code, code)
		}
	}
}

func TestBatchDeleteEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	before := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId='`+testPod+`'`)
	file := filepath.Join(r.root, "gone.mp3")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	setAudio(t, r, ids[0], file, "gone.mp3")
	body := refsJSON(testItem, ids[0], testItem, ids[1], testItem, "missing")
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/delete", body); w.Code != 403 {
		t.Fatalf("listener: %d", w.Code)
	}
	w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/delete?hard=1", body)
	if w.Code != 200 || !jsonEqual(t, w.Body.Bytes(), `{"success":true,"removed":2}`) {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if after := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId='`+testPod+`'`); after != before-2 {
		t.Errorf("episodes %d -> %d", before, after)
	}
	if n := r.count(t, `SELECT numEpisodes FROM podcasts WHERE id='`+testPod+`'`); n != before-2 {
		t.Errorf("numEpisodes = %d, want %d", n, before-2)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("hard delete left the file: %v", err)
	}
	if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/delete", body); w.Code != 404 {
		t.Errorf("already deleted: %d, want 404", w.Code)
	}
}

func TestBatchDownloadEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	for i, id := range ids[:2] {
		file := filepath.Join(r.root, "ep"+string(rune('a'+i))+".mp3")
		if err := os.WriteFile(file, []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		setAudio(t, r, id, file, "same.mp3") // the same name twice gets " (2)"
	}
	w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[0], testItem, ids[1]))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("download: %d %v", w.Code, w.Header())
	}
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range archive.File {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"same.mp3", "same (2).mp3"}) {
		t.Fatalf("entries %v", names)
	}
	setAudio(t, r, ids[0], filepath.Join(r.root, "absent.mp3"), "absent.mp3")
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[0])); w.Code != 404 || w.Body.String() != "File not found" {
		t.Errorf("missing file: %d %q, want 404 File not found", w.Code, w.Body)
	}
	r.sql(t, `UPDATE users SET permissions = json_set(permissions, '$.download', json('false')) WHERE username='trial-listener'`)
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[1])); w.Code != 403 {
		t.Errorf("without download permission: %d, want 403", w.Code)
	}
}

func setAudio(t *testing.T, r *rig, episodeID, path, filename string) {
	t.Helper()
	var raw db.JSON[db.AudioFile]
	if err := r.d.Get(context.Background(), &raw, `SELECT audioFile FROM podcastEpisodes WHERE id=?`, episodeID); err != nil {
		t.Fatal(err)
	}
	raw.V.Metadata.Path, raw.V.Metadata.Filename = path, filename
	encoded, err := json.Marshal(raw.V)
	if err != nil {
		t.Fatal(err)
	}
	r.sql(t, `UPDATE podcastEpisodes SET audioFile=? WHERE id=?`, string(encoded), episodeID)
}

func jsonEqual(t *testing.T, got []byte, want string) bool {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		return false
	}
	ga, _ := json.Marshal(a)
	gb, _ := json.Marshal(b)
	return string(ga) == string(gb)
}

func TestBatchDownloadSanitizesAndScopesNesting(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)

	// Create a second podcast with one episode that has no downloadable audio file.
	const pod2Item = "22222222-2222-4222-8222-222222222222"
	const pod2ID = "33333333-3333-4333-8333-333333333333"
	const pod2EpNoFile = "44444444-4444-4444-8444-444444444444"
	const now = "2024-01-01 00:00:00.000 +00:00"
	r.sql(t, `INSERT INTO podcasts(id, title, tags, genres, numEpisodes, createdAt, updatedAt) VALUES(?, 'Pod Two', '[]', '[]', 1, ?, ?)`, pod2ID, now, now)
	r.sql(t, `INSERT INTO libraryItems(id, ino, path, relPath, mediaId, mediaType, isFile, isMissing, isInvalid, size, libraryFiles, extraData, title, titleIgnorePrefix, libraryId, createdAt, updatedAt) VALUES(?, 'ino-p2', ?, 'Pod Two', ?, 'podcast', 0, 0, 0, 0, '[]', '{}', 'Pod Two', 'Pod Two', ?, ?, ?)`,
		pod2Item, filepath.Join(r.root, "Pod Two"), pod2ID, testLib, now, now)
	r.sql(t, `INSERT INTO podcastEpisodes(id, podcastId, title, audioFile, chapters, extraData, createdAt, updatedAt) VALUES(?, ?, 'Empty Ep', '{"metadata":{"path":"","filename":""}}', '[]', '{}', ?, ?)`,
		pod2EpNoFile, pod2ID, now, now)

	// Put path traversal / slash / dot-dot metadata.filename on downloadable episodes of testItem.
	f0 := filepath.Join(r.root, "ep0.mp3")
	f1 := filepath.Join(r.root, "ep1.mp3")
	f2 := filepath.Join(r.root, "ep2.mp3")
	for _, f := range []string{f0, f1, f2} {
		if err := os.WriteFile(f, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setAudio(t, r, ids[0], f0, "../../evil/ep0.mp3")
	setAudio(t, r, ids[1], f1, "..")
	setAudio(t, r, ids[2], f2, "/")

	// Include pod2Item's fileless episode in refs: only one podcast has downloadable files,
	// so entries must NOT be nested in a podcast folder, and filenames must be sanitized.
	w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download",
		refsJSON(testItem, ids[0], testItem, ids[1], testItem, ids[2], pod2Item, pod2EpNoFile))
	if w.Code != 200 {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range archive.File {
		if strings.Contains(f.Name, "/") || strings.Contains(f.Name, "..") {
			t.Fatalf("unsanitized or unexpectedly nested zip entry %q", f.Name)
		}
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"ep0.mp3", "ep1.mp3", "ep2.mp3"}) {
		t.Fatalf("entries = %v, want [ep0.mp3 ep1.mp3 ep2.mp3]", names)
	}

	// Now give pod2EpNoFile a file and set pod2Item.path to ".." so multi-podcast nesting
	// falls back to pod2Item ID instead of "../".
	f3 := filepath.Join(r.root, "ep3.mp3")
	if err := os.WriteFile(f3, []byte("audio3"), 0o600); err != nil {
		t.Fatal(err)
	}
	setAudio(t, r, pod2EpNoFile, f3, "nested/ep3.mp3")
	r.sql(t, `UPDATE libraryItems SET path='..' WHERE id=?`, pod2Item)
	w = r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download",
		refsJSON(testItem, ids[0], pod2Item, pod2EpNoFile))
	if w.Code != 200 {
		t.Fatalf("multi-podcast download: %d %s", w.Code, w.Body)
	}
	archive, err = zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names = nil
	for _, f := range archive.File {
		if strings.Contains(f.Name, "..") {
			t.Fatalf("zip entry contains ..: %q", f.Name)
		}
		names = append(names, f.Name)
	}
	wantPod1 := filepath.Base(r.root) + "/ep0.mp3"
	wantPod2 := pod2Item + "/ep3.mp3"
	if !slices.Equal(names, []string{wantPod1, wantPod2}) {
		t.Fatalf("multi-podcast entries = %v, want [%s %s]", names, wantPod1, wantPod2)
	}
}

func TestBatchDownloadAbortsMidStreamFailure(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	// Point to a file that vanishes when opened? We can use an unreadable file (0000)
	// so os.Stat succeeds before Flush, then os.Open fails during addFileToZip.
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 file permissions")
	}
	unreadable := filepath.Join(r.root, "locked.mp3")
	if err := os.WriteFile(unreadable, []byte("secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	setAudio(t, r, ids[0], unreadable, "locked.mp3")

	var panicked any
	func() {
		defer func() { panicked = recover() }()
		_ = r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[0]))
	}()
	if panicked != http.ErrAbortHandler {
		t.Fatalf("mid-stream open error panic = %v, want http.ErrAbortHandler", panicked)
	}
}

func TestBatchPreserves413RequestEntityTooLarge(t *testing.T) {
	r := newRig(t)
	// Over 1 MiB for decodeEpisodes (batchGet)
	bigGet := `{"episodes":[{"libraryItemId":"` + strings.Repeat("a", (1<<20)+64) + `","episodeId":"x"}]}`
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", bigGet); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("batchGet oversized = %d %s, want 413", w.Code, w.Body)
	}
	// Over 8 MiB for batchUpdate
	bigUpdate := `[{"libraryItemId":"` + strings.Repeat("a", (8<<20)+64) + `","episodeId":"x","payload":{}}]`
	if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", bigUpdate); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("batchUpdate oversized = %d %s, want 413", w.Code, w.Body)
	}
}
