package audible

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/playback"
)

const (
	deadbandMs     = 5000
	finishSlackSec = 5.0
)

var (
	asinPattern = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	asinInPath  = regexp.MustCompile(`\[([A-Za-z0-9]{10})\]`)
)

type libraryBook struct {
	ItemID    string            `db:"itemId"`
	MediaID   string            `db:"mediaId"`
	LibraryID *string           `db:"libraryId"`
	Path      *string           `db:"path"`
	RelPath   *string           `db:"relPath"`
	ASIN      *string           `db:"asin"`
	Duration  *float64          `db:"duration"`
	Explicit  db.Bool           `db:"explicit"`
	Tags      db.JSON[[]string] `db:"tags"`
}

func itemASIN(book libraryBook) string {
	if asin := strings.ToUpper(strings.TrimSpace(db.Val(book.ASIN))); asinPattern.MatchString(asin) {
		return asin
	}
	for _, candidate := range []string{db.Val(book.RelPath), db.Val(book.Path)} {
		if m := asinInPath.FindStringSubmatch(candidate); len(m) == 2 {
			asin := strings.ToUpper(m[1])
			if asinPattern.MatchString(asin) {
				return asin
			}
		}
	}
	return ""
}

type decision int

const (
	decideSkip decision = iota
	decidePull
	decidePush
)

func resolveConflict(localMs, audibleMs, localPosMs, audiblePosMs int64, hasLocal, hasAudible bool) decision {
	switch {
	case !hasLocal && !hasAudible:
		return decideSkip
	case !hasAudible:
		if hasLocal && localPosMs > 0 {
			return decidePush
		}
		return decideSkip
	case !hasLocal:
		if audiblePosMs > 0 {
			return decidePull
		}
		return decideSkip
	}
	delta := audibleMs - localMs
	if delta < 0 {
		delta = -delta
	}
	if audibleMs != 0 && localMs != 0 && delta < deadbandMs {
		return decideSkip
	}
	posDelta := audiblePosMs - localPosMs
	if posDelta < 0 {
		posDelta = -posDelta
	}
	if posDelta < deadbandMs {
		return decideSkip
	}
	if audibleMs > localMs {
		return decidePull
	}
	if localMs > audibleMs {
		return decidePush
	}
	return decideSkip
}

func (h *Handler) accessibleBooks(ctx context.Context, user *auth.Principal) ([]libraryBook, error) {
	var rows []libraryBook
	err := h.db.Select(ctx, &rows, `SELECT li.id AS itemId, li.mediaId, li.libraryId, li.path, li.relPath,
       b.asin, b.duration, b.explicit, b.tags
FROM libraryItems li
JOIN books b ON b.id = li.mediaId
WHERE li.mediaType = 'book' AND IFNULL(li.isMissing, 0) = 0`)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	out := rows[:0]
	for _, row := range rows {
		if user.CanAccessItem(db.Val(row.LibraryID), bool(row.Explicit), row.Tags.V) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (h *Handler) syncUser(ctx context.Context, user *auth.Principal) (SyncResult, error) {
	result := SyncResult{At: time.Now().UnixMilli()}
	acc, ok, err := h.store.loadAccount(ctx, user.ID)
	if err != nil {
		return result, err
	}
	if !ok {
		return result, fmt.Errorf("Audible is not connected")
	}
	market, err := lookupMarketplace(acc.Marketplace)
	if err != nil {
		return result, err
	}
	books, err := h.accessibleBooks(ctx, user)
	if err != nil {
		return result, err
	}
	byASIN := map[string][]libraryBook{}
	var asins []string
	seen := map[string]bool{}
	for _, book := range books {
		asin := itemASIN(book)
		if asin == "" {
			result.Unmatched++
			continue
		}
		byASIN[asin] = append(byASIN[asin], book)
		if !seen[asin] {
			seen[asin] = true
			asins = append(asins, asin)
		}
	}
	positions, cred, err := h.client.lastPositions(ctx, market, acc.Credentials, asins)
	if err != nil {
		result.Error = "Audible last-positions request failed"
		_ = h.persistSync(ctx, acc, cred, result)
		return result, err
	}
	acc.Credentials = cred
	progress := h.progress
	changed := false
	for _, asin := range asins {
		audiblePos, hasAudible := positions[asin]
		if hasAudible && !strings.EqualFold(audiblePos.Status, "Exists") && audiblePos.Status != "" {
			hasAudible = false
		}
		if hasAudible && audiblePos.ACR != "" {
			_ = h.store.putACR(ctx, user.ID, asin, audiblePos.ACR)
		}
		for _, book := range byASIN[asin] {
			local, err := progress.ReadOne(ctx, user.ID, book.ItemID, "")
			if err != nil {
				result.Failed++
				continue
			}
			hasLocal := local != nil
			var localMs, localPosMs int64
			if hasLocal {
				localPosMs = int64(local.CurrentTime * 1000)
				if local.LastUpdate != nil {
					localMs = *local.LastUpdate
				}
			}
			var audibleMs, audiblePosMs int64
			if hasAudible {
				audibleMs = audiblePos.LastUpdated
				audiblePosMs = audiblePos.PositionMs
			}
			switch resolveConflict(localMs, audibleMs, localPosMs, audiblePosMs, hasLocal, hasAudible) {
			case decideSkip:
				result.Skipped++
			case decidePull:
				if err := h.pull(ctx, user, book, audiblePos); err != nil {
					slog.Error("audible pull failed", "user", user.ID, "item", book.ItemID, "error", err)
					result.Failed++
					continue
				}
				result.Pulled++
				changed = true
			case decidePush:
				acr := audiblePos.ACR
				if acr == "" {
					acr, _ = h.store.cachedACR(ctx, user.ID, asin)
				}
				if acr == "" {
					var licErr error
					acr, cred, licErr = h.client.licenseACR(ctx, market, cred, asin)
					acc.Credentials = cred
					if licErr != nil {
						slog.Info("audible acr lookup skipped", "asin", asin, "error", licErr)
					} else if acr != "" {
						_ = h.store.putACR(ctx, user.ID, asin, acr)
					}
				}
				if acr == "" {
					result.Skipped++
					continue
				}
				if local == nil {
					result.Skipped++
					continue
				}
				cred, err = h.client.putPosition(ctx, market, cred, asin, acr, localPosMs)
				acc.Credentials = cred
				if err != nil {
					slog.Error("audible push failed", "user", user.ID, "asin", asin, "error", err)
					result.Failed++
					continue
				}
				result.Pushed++
			}
		}
	}
	if err := h.persistSync(ctx, acc, cred, result); err != nil {
		return result, err
	}
	if changed {
		h.notify(ctx, user)
	}
	return result, nil
}

func (h *Handler) pull(ctx context.Context, user *auth.Principal, book libraryBook, pos Position) error {
	current := float64(pos.PositionMs) / 1000
	duration := db.Val(book.Duration)
	progress := 0.0
	if duration > 0 {
		progress = current / duration
		if progress > 1 {
			progress = 1
		}
	}
	finished := duration > 0 && duration-current < finishSlackSec
	u := playback.Update{
		LibraryItemID: book.ItemID,
		Duration:      playback.Set(duration),
		CurrentTime:   &current,
		Progress:      &progress,
		IsFinished:    &finished,
	}
	if pos.LastUpdated != 0 {
		u.LastUpdate = &pos.LastUpdated
	}
	_, err := h.progress.Apply(ctx, user, u)
	return err
}

func (h *Handler) persistSync(ctx context.Context, acc Account, cred credentials, result SyncResult) error {
	if cred.AccessToken != "" {
		acc.Credentials = cred
	}
	acc.LastSyncAt = result.At
	acc.LastResult = result
	return h.store.saveAccount(ctx, acc)
}

func due(acc Account, now time.Time) bool {
	if !acc.Enabled || acc.IntervalMinutes <= 0 {
		return false
	}
	if acc.LastSyncAt == 0 {
		return true
	}
	return now.UnixMilli()-acc.LastSyncAt >= int64(acc.IntervalMinutes)*60*1000
}
