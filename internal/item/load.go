package item

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"monstrobook/internal/db"
	"monstrobook/internal/media"
)

// chunkSize bounds the length of an IN list (SQLite limits bound variables).
const chunkSize = 500

// Options selects the optional associations Load reads.
type Options struct {
	// Episodes loads Podcast.Episodes (createdAt ascending). List pages leave
	// it unset.
	Episodes bool
	// EpisodeIDs, when set together with Episodes, limits the episodes loaded
	// to these ids (a shelf needs only the episodes it shows).
	EpisodeIDs []string
	// Minified skips unmarshaling libraryFiles, chapters, and the full
	// audioFiles objects, deriving their counts and audio size in Go from raw
	// JSON columns instead.
	Minified bool
}

const (
	minifiedItemColumns = `id, ino, path, relPath, mediaId, mediaType, isFile, isMissing, isInvalid, ` +
		`mtime, ctime, birthtime, size, lastScan, lastScanVersion, extraData, ` +
		`title, titleIgnorePrefix, authorNamesFirstLast, authorNamesLastFirst, ` +
		`createdAt, updatedAt, libraryId, libraryFolderId, ` +
		`libraryFiles AS rawLibraryFiles`

	minifiedBookColumns = `id, title, titleIgnorePrefix, subtitle, publishedYear, publishedDate, publisher, ` +
		`description, isbn, asin, language, explicit, abridged, coverPath, duration, ` +
		`narrators, ebookFile, tags, genres, createdAt, updatedAt, ` +
		`chapters AS rawChapters, audioFiles AS rawAudioFiles`
)

// Load reads items with their media in a fixed number of queries (items, books,
// authors, series, podcasts and, with opt.Episodes, episodes; each IN list
// chunked at 500). The result follows ids, duplicates included. Unknown ids
// and items whose media row is missing are omitted.
func Load(ctx context.Context, d *db.DB, ids []string, opt Options) ([]Item, error) {
	unique := slices.Compact(slices.Sorted(slices.Values(ids)))
	rows, err := loadItemRows(ctx, d, unique, opt.Minified)
	if err != nil {
		return nil, fmt.Errorf("load library items: %w", err)
	}
	byID := make(map[string]*Item, len(rows))
	var bookIDs, podcastIDs []string
	for i := range rows {
		row := &rows[i]
		byID[row.ID] = row
		switch db.Val(row.MediaType) {
		case "book":
			bookIDs = append(bookIDs, db.Val(row.MediaID))
		case "podcast":
			podcastIDs = append(podcastIDs, db.Val(row.MediaID))
		}
	}
	books, err := loadBooks(ctx, d, bookIDs, opt.Minified)
	if err != nil {
		return nil, err
	}
	podcasts, err := loadPodcasts(ctx, d, podcastIDs, opt)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(ids))
	for _, id := range ids {
		found, ok := byID[id]
		if !ok {
			continue
		}
		it := *found
		switch db.Val(it.MediaType) {
		case "book":
			it.Book = books[db.Val(it.MediaID)]
		case "podcast":
			it.Podcast = podcasts[db.Val(it.MediaID)]
		}
		if it.Book != nil || it.Podcast != nil {
			out = append(out, it)
		}
	}
	return out, nil
}

// Get loads one item; it returns sql.ErrNoRows when the item or its media row
// is missing.
func Get(ctx context.Context, d *db.DB, id string, opt Options) (*Item, error) {
	items, err := Load(ctx, d, []string{id}, opt)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, sql.ErrNoRows
	}
	return &items[0], nil
}

// forChunks calls fn with ids in groups of 500, as SQLite limits bound variables.
func forChunks(ids []string, fn func(chunk []string) error) error {
	for chunk := range slices.Chunk(ids, chunkSize) {
		if err := fn(chunk); err != nil {
			return err
		}
	}
	return nil
}

// selectIn runs query (whose single placeholder is `IN (?)`) over ids in
// chunks of 500 and appends the rows; suffix is appended to the statement.
func selectIn[T any](ctx context.Context, d *db.DB, query, suffix string, ids []string) ([]T, error) {
	var out []T
	err := forChunks(ids, func(chunk []string) error {
		var rows []T
		if err := d.Select(ctx, &rows, query+suffix, chunk); err != nil {
			return err
		}
		out = append(out, rows...)
		return nil
	})
	return out, err
}

// execIn runs query (whose single placeholder is `IN (?)`) over ids in chunks of 500.
func execIn(ctx context.Context, d *db.DB, query string, ids []string) error {
	return forChunks(ids, func(chunk []string) error {
		_, err := d.Exec(ctx, query, chunk)
		return err
	})
}

func getRow[T any](ctx context.Context, d *db.DB, table, id string) (T, error) {
	var row T
	err := d.Get(ctx, &row, `SELECT * FROM `+table+` WHERE id = ?`, id)
	return row, err
}

func nonNil[T any](s *[]T) {
	if *s == nil {
		*s = []T{}
	}
}

// normalizeItem makes the item row's slices non-nil and derives each library
// file's fileType from its extension (LibraryFile.js:42-49).
func normalizeItem(row *db.LibraryItem) {
	if row.LibraryFiles.V == nil {
		row.LibraryFiles.V = []db.LibraryFile{}
	}
	for i := range row.LibraryFiles.V {
		file := &row.LibraryFiles.V[i]
		file.FileType = media.KindOf("." + strings.TrimPrefix(file.Metadata.Ext, "."))
	}
}

func loadItemRows(ctx context.Context, d *db.DB, ids []string, minified bool) ([]Item, error) {
	if !minified {
		rows, err := selectIn[db.LibraryItem](ctx, d, `SELECT * FROM libraryItems WHERE id IN (?)`, "", ids)
		if err != nil {
			return nil, err
		}
		items := make([]Item, len(rows))
		for i := range rows {
			normalizeItem(&rows[i])
			items[i] = Item{LibraryItem: rows[i]}
		}
		return items, nil
	}
	type minifiedItemRow struct {
		db.LibraryItem
		RawLibraryFiles []byte `db:"rawLibraryFiles"`
	}
	rows, err := selectIn[minifiedItemRow](ctx, d, `SELECT `+minifiedItemColumns+` FROM libraryItems WHERE id IN (?)`, "", ids)
	if err != nil {
		return nil, err
	}
	items := make([]Item, len(rows))
	for i := range rows {
		row := &rows[i]
		normalizeItem(&row.LibraryItem)
		items[i] = Item{
			LibraryItem: row.LibraryItem,
			numFiles:    countJSONArray(row.RawLibraryFiles),
			hasNumFiles: true,
		}
	}
	return items, nil
}

func loadBookRows(ctx context.Context, d *db.DB, ids []string, minified bool) (map[string]*Book, error) {
	books := make(map[string]*Book, len(ids))
	if !minified {
		rows, err := selectIn[db.Book](ctx, d, `SELECT * FROM books WHERE id IN (?)`, "", ids)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			normalizeBook(&row)
			books[row.ID] = &Book{Book: row, Authors: []Author{}, Series: []SeriesRef{}}
		}
		return books, nil
	}
	type minifiedBookRow struct {
		db.Book
		RawChapters   []byte `db:"rawChapters"`
		RawAudioFiles []byte `db:"rawAudioFiles"`
	}
	rows, err := selectIn[minifiedBookRow](ctx, d, `SELECT `+minifiedBookColumns+` FROM books WHERE id IN (?)`, "", ids)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		row := &rows[i]
		normalizeBook(&row.Book)
		c := bookAudioCounts(row.RawAudioFiles)
		c.NumChapters = countJSONArray(row.RawChapters)
		books[row.ID] = &Book{Book: row.Book, Authors: []Author{}, Series: []SeriesRef{}, minifiedCounts: &c}
	}
	return books, nil
}

type minifiedAudioFile struct {
	Exclude  bool `json:"exclude"`
	Metadata struct {
		Size int64 `json:"size"`
	} `json:"metadata"`
}

func bookAudioCounts(raw []byte) bookCounts {
	raw = trimJSONSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("[]")) {
		return bookCounts{}
	}
	var files []minifiedAudioFile
	if err := json.Unmarshal(raw, &files); err != nil {
		return bookCounts{} // malformed audioFiles read as empty, matching db.JSON.Scan
	}
	var counts bookCounts
	counts.NumAudioFiles = len(files)
	for _, f := range files {
		counts.AudioSize += f.Metadata.Size
		if !f.Exclude {
			counts.NumTracks++
		}
	}
	return counts
}

func trimJSONSpace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// countJSONArray counts the top-level elements of a JSON array without
// allocating. It returns 0 for nil, empty, non-array, empty array, or
// malformed JSON.
func countJSONArray(raw []byte) int {
	raw = trimJSONSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return 0
	}
	var (
		count     int
		depth     = 1
		inString  bool
		hasElem   bool
		inScalar  bool
		needValue bool
		closers   uint64 // bitmask for depth 2..65: 1 expects '}', 0 expects ']'
	)
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if inString {
			switch c {
			case '\\':
				i++ // skip escaped byte; if at end of slice, loop exits with inString == true
			case '"':
				inString = false
			}
			continue
		}
		if isJSONSpace(c) {
			inScalar = false
			continue
		}
		if depth == 1 {
			switch c {
			case ']':
				if needValue || i != len(raw)-1 {
					return 0
				}
				return count
			case ',':
				if !hasElem {
					return 0
				}
				hasElem = false
				inScalar = false
				needValue = true
			case '{', '[':
				if hasElem {
					return 0
				}
				hasElem = true
				inScalar = false
				needValue = false
				count++
				if depth <= 64 {
					closers <<= 1
					if c == '{' {
						closers |= 1
					}
				}
				depth++
			case '}':
				return 0
			case '"':
				if hasElem {
					return 0
				}
				hasElem = true
				inScalar = false
				needValue = false
				count++
				inString = true
			default:
				if !hasElem {
					hasElem = true
					inScalar = true
					needValue = false
					count++
				} else if !inScalar {
					return 0
				}
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			if depth <= 64 {
				closers <<= 1
				if c == '{' {
					closers |= 1
				}
			}
			depth++
		case '}', ']':
			if depth <= 65 {
				wantBrace := (closers & 1) == 1
				if (c == '}') != wantBrace {
					return 0
				}
				closers >>= 1
			}
			depth--
		}
	}
	return 0
}

func loadBooks(ctx context.Context, d *db.DB, ids []string, minified bool) (map[string]*Book, error) {
	books, err := loadBookRows(ctx, d, ids, minified)
	if err != nil {
		return nil, fmt.Errorf("load books: %w", err)
	}
	authors, err := selectIn[struct {
		BookID string  `db:"bookId"`
		ID     string  `db:"id"`
		Name   *string `db:"name"`
	}](ctx, d, `SELECT ba.bookId AS bookId, a.id AS id, a.name AS name FROM authors a JOIN bookAuthors ba ON ba.authorId = a.id WHERE ba.bookId IN (?)`,
		` ORDER BY ba.bookId, ba.createdAt ASC, ba.rowid`, slices.Collect(maps.Keys(books)))
	if err != nil {
		return nil, fmt.Errorf("load book authors: %w", err)
	}
	for _, row := range authors {
		books[row.BookID].Authors = append(books[row.BookID].Authors, Author{ID: row.ID, Name: db.Val(row.Name)})
	}
	series, err := selectIn[struct {
		BookID   string  `db:"bookId"`
		ID       string  `db:"id"`
		Name     *string `db:"name"`
		Sequence *string `db:"sequence"`
	}](ctx, d, `SELECT bs.bookId AS bookId, s.id AS id, s.name AS name, bs.sequence AS sequence FROM series s JOIN bookSeries bs ON bs.seriesId = s.id WHERE bs.bookId IN (?)`,
		` ORDER BY bs.bookId, bs.createdAt ASC, bs.rowid`, slices.Collect(maps.Keys(books)))
	if err != nil {
		return nil, fmt.Errorf("load book series: %w", err)
	}
	for _, row := range series {
		books[row.BookID].Series = append(books[row.BookID].Series, SeriesRef{ID: row.ID, Name: db.Val(row.Name), Sequence: row.Sequence})
	}
	return books, nil
}

func normalizeBook(row *db.Book) {
	nonNil(&row.Narrators.V)
	nonNil(&row.Tags.V)
	nonNil(&row.Genres.V)
	nonNil(&row.Chapters.V)
	nonNil(&row.AudioFiles.V)
	for i := range row.AudioFiles.V {
		normalizeAudio(&row.AudioFiles.V[i])
	}
}

func normalizeAudio(file *db.AudioFile) {
	if file.Chapters == nil {
		file.Chapters = []db.Chapter{}
	}
}

func loadPodcasts(ctx context.Context, d *db.DB, ids []string, opt Options) (map[string]*Podcast, error) {
	podcasts := make(map[string]*Podcast, len(ids))
	rows, err := selectIn[db.Podcast](ctx, d, `SELECT * FROM podcasts WHERE id IN (?)`, "", ids)
	if err != nil {
		return nil, fmt.Errorf("load podcasts: %w", err)
	}
	for _, row := range rows {
		nonNil(&row.Tags.V)
		nonNil(&row.Genres.V)
		podcasts[row.ID] = &Podcast{Podcast: row}
		if opt.Episodes {
			podcasts[row.ID].Episodes = []Episode{}
		}
	}
	if !opt.Episodes || len(podcasts) == 0 {
		return podcasts, nil
	}
	where, keyList := `podcastId`, slices.Collect(maps.Keys(podcasts))
	if opt.EpisodeIDs != nil {
		where, keyList = `id`, opt.EpisodeIDs
	}
	episodes, err := selectIn[db.PodcastEpisode](ctx, d, `SELECT * FROM podcastEpisodes WHERE `+where+` IN (?)`, ` ORDER BY podcastId, createdAt ASC, rowid`, keyList)
	if err != nil {
		return nil, fmt.Errorf("load podcast episodes: %w", err)
	}
	for _, row := range episodes {
		if row.Chapters.V == nil {
			row.Chapters.V = []db.Chapter{}
		}
		normalizeAudio(&row.AudioFile.V)
		if p := podcasts[db.Val(row.PodcastID)]; p != nil {
			p.Episodes = append(p.Episodes, Episode{row})
		}
	}
	return podcasts, nil
}
