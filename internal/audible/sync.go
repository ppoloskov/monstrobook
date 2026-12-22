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

func (h *Handler) syncUser(ctx context.Context, user *auth.Principal, accountID string) (SyncResult, error) {
	result := SyncResult{At: h.clock().UnixMilli()}
	accounts, err := h.store.listAccounts(ctx, user.ID)
	if err != nil {
		return result, err
	}
	if len(accounts) == 0 {
		return result, fmt.Errorf("Audible is not connected")
	}
	if accountID != "" {
		filtered := accounts[:0]
		for _, acc := range accounts {
			if acc.ID == accountID {
				filtered = append(filtered, acc)
			}
		}
		if len(filtered) == 0 {
			return result, fmt.Errorf("Audible account not found")
		}
		accounts = filtered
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
	owners := map[string][]ownedPos{}
	for i := range accounts {
		acc := accounts[i]
		if !acc.Enabled {
			continue
		}
		market, err := lookupMarketplace(acc.Marketplace)
		if err != nil {
			result.Failed++
			continue
		}
		positions, cred, err := h.client.lastPositions(ctx, market, acc.Credentials, asins)
		acc.Credentials = cred
		if err != nil {
			result.Failed++
			result.Error = "Audible last-positions request failed"
			_ = h.store.saveAccount(ctx, acc)
			continue
		}
		for _, asin := range asins {
			pos, ok := positions[asin]
			if !ok || (!strings.EqualFold(pos.Status, "Exists") && pos.Status != "") {
				continue
			}
			if pos.ACR != "" {
				_ = h.store.putACR(ctx, acc.ID, asin, pos.ACR)
			}
			owners[asin] = append(owners[asin], ownedPos{acc: acc, pos: pos})
		}
		acc.LastSyncAt = result.At
		_ = h.store.saveAccount(ctx, acc)
		accounts[i] = acc
	}
	changed := false
	for _, asin := range asins {
		best, hasAudible := newestOwned(owners[asin])
		for _, book := range byASIN[asin] {
			local, err := h.progress.ReadOne(ctx, user.ID, book.ItemID, "")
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
				audibleMs = best.pos.LastUpdated
				audiblePosMs = best.pos.PositionMs
			}
			switch resolveConflict(localMs, audibleMs, localPosMs, audiblePosMs, hasLocal, hasAudible) {
			case decideSkip:
				result.Skipped++
			case decidePull:
				if err := h.pull(ctx, user, book, best.pos); err != nil {
					slog.Error("audible pull failed", "user", user.ID, "item", book.ItemID, "error", err)
					result.Failed++
					continue
				}
				result.Pulled++
				changed = true
			case decidePush:
				if local == nil {
					result.Skipped++
					continue
				}
				pushed := false
				for _, own := range owners[asin] {
					acr := own.pos.ACR
					if acr == "" {
						acr, _ = h.store.cachedACR(ctx, own.acc.ID, asin)
					}
					if acr == "" {
						continue
					}
					market, err := lookupMarketplace(own.acc.Marketplace)
					if err != nil {
						result.Failed++
						continue
					}
					cred, err := h.client.putPosition(ctx, market, own.acc.Credentials, asin, acr, localPosMs)
					own.acc.Credentials = cred
					_ = h.store.saveAccount(ctx, own.acc)
					if err != nil {
						slog.Error("audible push failed", "user", user.ID, "asin", asin, "error", err)
						result.Failed++
						continue
					}
					pushed = true
				}
				if pushed {
					result.Pushed++
				} else {
					result.Skipped++
				}
			}
		}
	}
	settings, err := h.store.loadSettings(ctx, user.ID)
	if err != nil {
		return result, err
	}
	settings.LastSyncAt = result.At
	settings.LastResult = result
	if err := h.store.saveSettings(ctx, settings); err != nil {
		return result, err
	}
	if changed {
		h.notify(ctx, user)
	}
	return result, nil
}

type ownedPos struct {
	acc Account
	pos Position
}

func newestOwned(items []ownedPos) (ownedPos, bool) {
	if len(items) == 0 {
		return ownedPos{}, false
	}
	best := items[0]
	for _, item := range items[1:] {
		if item.pos.LastUpdated > best.pos.LastUpdated {
			best = item
		}
	}
	return best, true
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

func due(st userSettings, now time.Time) bool {
	if !st.Enabled || st.IntervalMinutes <= 0 {
		return false
	}
	if st.LastSyncAt == 0 {
		return true
	}
	return now.UnixMilli()-st.LastSyncAt >= int64(st.IntervalMinutes)*60*1000
}
