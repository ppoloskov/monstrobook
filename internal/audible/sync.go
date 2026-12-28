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
	Title     *string           `db:"title"`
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
       b.asin, b.title, b.duration, b.explicit, b.tags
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
	libraryOwned := map[string]map[string]bool{}
	libraryFailed := map[string]bool{}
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
			if !ok || !heardPosition(pos) {
				continue
			}
			if pos.ACR != "" {
				_ = h.store.putACR(ctx, acc.ID, asin, pos.ACR)
			}
			owners[asin] = append(owners[asin], ownedPos{acc: acc, pos: pos})
		}
		ownedASINs, cred, libErr := h.client.libraryASINs(ctx, market, acc.Credentials)
		acc.Credentials = cred
		if libErr != nil {
			libraryFailed[acc.ID] = true
			slog.Info("audible library ownership skipped", "account", acc.ID, "error", libErr)
		} else {
			libraryOwned[acc.ID] = ownedASINs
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
				for _, own := range h.fullSyncPushTargets(ctx, accounts, owners[asin], libraryOwned, libraryFailed, asin) {
					if _, ok := h.pushAccount(ctx, user, book, own.acc, asin, localPosMs); ok {
						pushed = true
					}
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

func heardPosition(pos Position) bool {
	if strings.EqualFold(pos.Status, "DoesNotExist") {
		return false
	}
	return strings.EqualFold(pos.Status, "Exists") || pos.Status == ""
}

func (h *Handler) fullSyncPushTargets(ctx context.Context, accounts []Account, heard []ownedPos, libraryOwned map[string]map[string]bool, libraryFailed map[string]bool, asin string) []ownedPos {
	seen := map[string]bool{}
	out := append([]ownedPos{}, heard...)
	for _, own := range heard {
		seen[own.acc.ID] = true
	}
	for i := range accounts {
		acc := accounts[i]
		if !acc.Enabled || seen[acc.ID] {
			continue
		}
		if acr, err := h.store.cachedACR(ctx, acc.ID, asin); err == nil && acr != "" {
			out = append(out, ownedPos{acc: acc})
			continue
		}
		if libraryOwned[acc.ID][asin] {
			out = append(out, ownedPos{acc: acc})
			continue
		}
		if !libraryFailed[acc.ID] {
			continue
		}
		market, err := lookupMarketplace(acc.Marketplace)
		if err != nil {
			continue
		}
		owns, cred, libErr := h.client.libraryOwns(ctx, market, acc.Credentials, asin)
		acc.Credentials = cred
		accounts[i] = acc
		_ = h.store.saveAccount(ctx, acc)
		if libErr != nil || !owns {
			continue
		}
		out = append(out, ownedPos{acc: acc})
	}
	return out
}

type acrSource int

const (
	acrFromNone acrSource = iota
	acrFromCache
	acrFromSidecar
	acrFromMetadata
)

// acrForPush returns a cached ACR, then a matching Libation sidecar ACR, then
// Audible content metadata. Callers must only invoke this when a push is needed.
func (h *Handler) acrForPush(ctx context.Context, acc Account, book libraryBook, asin string) (string, Account, acrSource) {
	if acr, err := h.store.cachedACR(ctx, acc.ID, asin); err == nil && acr != "" {
		return acr, acc, acrFromCache
	}
	if acr := sidecarACR(book, asin); acr != "" {
		_ = h.store.putACR(ctx, acc.ID, asin, acr)
		return acr, acc, acrFromSidecar
	}
	acr, acc := h.metadataACR(ctx, acc, asin)
	if acr == "" {
		return "", acc, acrFromNone
	}
	return acr, acc, acrFromMetadata
}

func (h *Handler) metadataACR(ctx context.Context, acc Account, asin string) (string, Account) {
	market, err := lookupMarketplace(acc.Marketplace)
	if err != nil {
		return "", acc
	}
	acr, cred, err := h.client.contentACR(ctx, market, acc.Credentials, asin)
	acc.Credentials = cred
	_ = h.store.saveAccount(ctx, acc)
	if err != nil {
		slog.Info("audible acr lookup skipped", "account", acc.ID, "asin", asin, "error", err)
		return "", acc
	}
	if acr != "" {
		_ = h.store.putACR(ctx, acc.ID, asin, acr)
	}
	return acr, acc
}

func (h *Handler) pushAccount(ctx context.Context, user *auth.Principal, book libraryBook, acc Account, asin string, posMs int64) (Account, bool) {
	acr, acc, source := h.acrForPush(ctx, acc, book, asin)
	if acr == "" {
		slog.Info("audible push skipped", "user", user.ID, "account", acc.ID, "asin", asin, "reason", "no ACR")
		return acc, false
	}
	acc, err := h.putAccountPosition(ctx, acc, asin, acr, posMs)
	if err != nil && usedSidecarACR(book, asin, acr, source) {
		fallback, next := h.metadataACR(ctx, acc, asin)
		if fallback != "" && fallback != acr {
			acc = next
			acc, err = h.putAccountPosition(ctx, acc, asin, fallback, posMs)
		} else if fallback != "" {
			acc = next
		}
	}
	if err != nil {
		slog.Error("audible push failed", "user", user.ID, "asin", asin, "error", err)
		return acc, false
	}
	return acc, true
}

func usedSidecarACR(book libraryBook, asin, acr string, source acrSource) bool {
	if source == acrFromSidecar {
		return true
	}
	return source == acrFromCache && sidecarACR(book, asin) == acr
}

func (h *Handler) putAccountPosition(ctx context.Context, acc Account, asin, acr string, posMs int64) (Account, error) {
	market, err := lookupMarketplace(acc.Marketplace)
	if err != nil {
		return acc, err
	}
	cred, err := h.client.putPosition(ctx, market, acc.Credentials, asin, acr, posMs)
	acc.Credentials = cred
	_ = h.store.saveAccount(ctx, acc)
	return acc, err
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
