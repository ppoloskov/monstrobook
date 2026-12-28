package audible

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
)

const (
	pullCooldown       = 45 * time.Second
	pushEvery          = 3 * time.Minute
	unownedTTL         = 10 * time.Minute
	defaultPullTimeout = 3
	minPullTimeout     = 1
	maxPullTimeout     = 30
)

type itemKey struct {
	userID, itemID string
}

type ownKey struct {
	accountID, asin string
}

type itemState struct {
	lastPull    time.Time
	lastPush    time.Time
	lastAttempt time.Time
	lastPosMs   int64
	haveSynced  bool
}

func (h *Handler) clock() time.Time {
	if h.client != nil {
		return h.client.clock()
	}
	return time.Now()
}

func (h *Handler) userLock(userID string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.userMu == nil {
		h.userMu = map[string]*sync.Mutex{}
	}
	m, ok := h.userMu[userID]
	if !ok {
		m = &sync.Mutex{}
		h.userMu[userID] = m
	}
	return m
}

// PullItem syncs one book from Audible before open or play. It is a no-op when
// the user is disconnected, sync is disabled, the item is not a matched book,
// or the same user/item was pulled inside the cooldown.
func (h *Handler) PullItem(ctx context.Context, user *auth.Principal, itemID, episodeID string) {
	if h == nil || user == nil || itemID == "" || episodeID != "" {
		return
	}
	settings, err := h.store.loadSettings(ctx, user.ID)
	if err != nil || !settings.Enabled {
		return
	}
	accounts, err := h.store.listAccounts(ctx, user.ID)
	if err != nil || len(accounts) == 0 {
		return
	}
	if !h.claimPull(user.ID, itemID) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, pullTimeoutOf(settings))
	defer cancel()
	if err := h.syncItem(ctx, user, itemID); err != nil {
		slog.Info("audible item pull skipped", "user", user.ID, "item", itemID, "error", err)
	}
}

// PushItem queues a single-book Audible push. Playback ticks are throttled;
// flush sends immediately when the position moved past the deadband.
func (h *Handler) PushItem(userID, itemID, episodeID string, flush bool) {
	h.queuePush(userID, itemID, episodeID, flush, false)
}

func (h *Handler) queuePush(userID, itemID, episodeID string, flush, recheck bool) {
	if h == nil || userID == "" || itemID == "" || episodeID != "" {
		return
	}
	h.async.Add(1)
	go func() {
		defer h.async.Done()
		ctx, cancel := context.WithTimeout(h.ctx, 20*time.Second)
		defer cancel()
		user, err := h.principal(ctx, userID)
		if err != nil {
			return
		}
		if err := h.pushItem(ctx, user, itemID, flush, recheck); err != nil && ctx.Err() == nil {
			slog.Info("audible item push skipped", "user", userID, "item", itemID, "error", err)
		}
	}()
}

func (h *Handler) claimPull(userID, itemID string) bool {
	now := h.clock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.items == nil {
		h.items = map[itemKey]itemState{}
	}
	key := itemKey{userID, itemID}
	st := h.items[key]
	if !st.lastPull.IsZero() && now.Sub(st.lastPull) < pullCooldown {
		return false
	}
	st.lastPull = now
	h.items[key] = st
	return true
}

func (h *Handler) syncItem(ctx context.Context, user *auth.Principal, itemID string) error {
	lock := h.userLock(user.ID)
	lock.Lock()
	defer lock.Unlock()

	settings, err := h.store.loadSettings(ctx, user.ID)
	if err != nil || !settings.Enabled {
		return err
	}
	book, asin, err := h.readyBook(ctx, user, itemID)
	if err != nil || asin == "" {
		return err
	}
	owners, err := h.pullOwners(ctx, user.ID, asin)
	if err != nil {
		return err
	}
	best, hasAudible := newestOwned(owners)
	local, err := h.progress.ReadOne(ctx, user.ID, book.ItemID, "")
	if err != nil {
		return err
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
	case decidePull:
		if err := h.pull(ctx, user, book, best.pos); err != nil {
			return err
		}
		h.remember(user.ID, itemID, audiblePosMs, false)
		h.notify(ctx, user)
	case decidePush:
		h.queuePush(user.ID, itemID, "", true, true)
		return nil
	default:
		if hasAudible {
			h.remember(user.ID, itemID, audiblePosMs, false)
		} else if hasLocal {
			h.remember(user.ID, itemID, localPosMs, false)
		}
	}
	return nil
}

func (h *Handler) pullOwners(ctx context.Context, userID, asin string) ([]ownedPos, error) {
	accounts, err := h.store.listAccounts(ctx, userID)
	if err != nil {
		return nil, err
	}
	ownerIDs, err := h.store.ownersOf(ctx, userID, asin)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, id := range ownerIDs {
		known[id] = true
	}
	queryAll := len(ownerIDs) == 0
	var out []ownedPos
	for _, acc := range accounts {
		if !acc.Enabled {
			continue
		}
		if !queryAll && !known[acc.ID] {
			continue
		}
		market, err := lookupMarketplace(acc.Marketplace)
		if err != nil {
			continue
		}
		positions, cred, err := h.client.lastPositions(ctx, market, acc.Credentials, []string{asin})
		acc.Credentials = cred
		_ = h.store.saveAccount(ctx, acc)
		if err != nil {
			slog.Info("audible item pull account skipped", "account", acc.ID, "error", err)
			continue
		}
		pos, ok := positions[asin]
		if !ok || !heardPosition(pos) {
			continue
		}
		if pos.ACR != "" {
			_ = h.store.putACR(ctx, acc.ID, asin, pos.ACR)
		}
		out = append(out, ownedPos{acc: acc, pos: pos})
	}
	return out, nil
}

func (h *Handler) pushItem(ctx context.Context, user *auth.Principal, itemID string, flush, recheck bool) error {
	local, err := h.progress.ReadOne(ctx, user.ID, itemID, "")
	if err != nil || local == nil {
		return err
	}
	posMs := int64(local.CurrentTime * 1000)
	if !h.allowPush(user.ID, itemID, posMs, flush) {
		return nil
	}
	lock := h.userLock(user.ID)
	lock.Lock()
	defer lock.Unlock()
	settings, err := h.store.loadSettings(ctx, user.ID)
	if err != nil || !settings.Enabled {
		return err
	}
	book, asin, err := h.readyBook(ctx, user, itemID)
	if err != nil || asin == "" {
		return err
	}
	if recheck && !h.localStillNewer(ctx, user, book, asin) {
		return nil
	}
	return h.pushOwners(ctx, user, book, asin, posMs)
}

func (h *Handler) localStillNewer(ctx context.Context, user *auth.Principal, book libraryBook, asin string) bool {
	owners, err := h.pullOwners(ctx, user.ID, asin)
	if err != nil {
		return false
	}
	best, hasAudible := newestOwned(owners)
	local, err := h.progress.ReadOne(ctx, user.ID, book.ItemID, "")
	if err != nil || local == nil {
		return false
	}
	localPosMs := int64(local.CurrentTime * 1000)
	var localMs int64
	if local.LastUpdate != nil {
		localMs = *local.LastUpdate
	}
	var audibleMs, audiblePosMs int64
	if hasAudible {
		audibleMs = best.pos.LastUpdated
		audiblePosMs = best.pos.PositionMs
	}
	return resolveConflict(localMs, audibleMs, localPosMs, audiblePosMs, true, hasAudible) == decidePush
}

func (h *Handler) pushOwners(ctx context.Context, user *auth.Principal, book libraryBook, asin string, posMs int64) error {
	targets, err := h.pushTargets(ctx, user.ID, asin)
	if err != nil {
		return err
	}
	pushed := false
	failed := false
	for _, own := range targets {
		if _, ok := h.pushAccount(ctx, user, book, own.acc, asin, posMs); ok {
			pushed = true
		} else {
			failed = true
		}
	}
	if pushed {
		h.remember(user.ID, book.ItemID, posMs, true)
		return nil
	}
	if failed || len(targets) == 0 {
		h.rememberAttempt(user.ID, book.ItemID)
		if len(targets) == 0 {
			slog.Info("audible push skipped", "user", user.ID, "asin", asin, "reason", "no owning account")
		}
	}
	return nil
}

func (h *Handler) pushTargets(ctx context.Context, userID, asin string) ([]ownedPos, error) {
	accounts, err := h.store.listAccounts(ctx, userID)
	if err != nil {
		return nil, err
	}
	ownerIDs, err := h.store.ownersOf(ctx, userID, asin)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, id := range ownerIDs {
		known[id] = true
	}
	if len(ownerIDs) > 0 {
		var out []ownedPos
		for _, acc := range accounts {
			if acc.Enabled && known[acc.ID] {
				out = append(out, ownedPos{acc: acc})
			}
		}
		return out, nil
	}
	var owned []ownedPos
	for _, acc := range accounts {
		if !acc.Enabled || h.knownUnowned(acc.ID, asin) {
			continue
		}
		market, err := lookupMarketplace(acc.Marketplace)
		if err != nil {
			continue
		}
		positions, cred, posErr := h.client.lastPositions(ctx, market, acc.Credentials, []string{asin})
		acc.Credentials = cred
		_ = h.store.saveAccount(ctx, acc)
		if posErr != nil {
			slog.Info("audible item push account skipped", "account", acc.ID, "error", posErr)
			continue
		}
		pos, ok := positions[asin]
		if ok && heardPosition(pos) {
			if pos.ACR != "" {
				_ = h.store.putACR(ctx, acc.ID, asin, pos.ACR)
			}
			owned = append(owned, ownedPos{acc: acc, pos: pos})
			continue
		}
		owns, cred, libErr := h.client.libraryOwns(ctx, market, acc.Credentials, asin)
		acc.Credentials = cred
		_ = h.store.saveAccount(ctx, acc)
		if libErr != nil {
			slog.Info("audible item ownership skipped", "account", acc.ID, "asin", asin, "error", libErr)
			continue
		}
		if !owns {
			h.rememberUnowned(acc.ID, asin)
			continue
		}
		owned = append(owned, ownedPos{acc: acc, pos: pos})
	}
	return owned, nil
}

func (h *Handler) knownUnowned(accountID, asin string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	until, ok := h.unowned[ownKey{accountID, asin}]
	if !ok {
		return false
	}
	if h.clock().After(until) {
		delete(h.unowned, ownKey{accountID, asin})
		return false
	}
	return true
}

func (h *Handler) rememberUnowned(accountID, asin string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unowned == nil {
		h.unowned = map[ownKey]time.Time{}
	}
	h.unowned[ownKey{accountID, asin}] = h.clock().Add(unownedTTL)
}

func (h *Handler) allowPush(userID, itemID string, posMs int64, flush bool) bool {
	now := h.clock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.items == nil {
		h.items = map[itemKey]itemState{}
	}
	st := h.items[itemKey{userID, itemID}]
	moved := !st.haveSynced || abs64(posMs-st.lastPosMs) >= deadbandMs
	if !moved {
		return false
	}
	if !flush {
		last := st.lastPush
		if st.lastAttempt.After(last) {
			last = st.lastAttempt
		}
		if !last.IsZero() && now.Sub(last) < pushEvery {
			return false
		}
	}
	st.lastAttempt = now
	h.items[itemKey{userID, itemID}] = st
	return true
}

func (h *Handler) remember(userID, itemID string, posMs int64, pushed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.items == nil {
		h.items = map[itemKey]itemState{}
	}
	key := itemKey{userID, itemID}
	st := h.items[key]
	st.lastPosMs = posMs
	st.haveSynced = true
	if pushed {
		now := h.clock()
		st.lastPush = now
		st.lastAttempt = now
	}
	h.items[key] = st
}

func (h *Handler) rememberAttempt(userID, itemID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.items == nil {
		h.items = map[itemKey]itemState{}
	}
	key := itemKey{userID, itemID}
	st := h.items[key]
	st.lastAttempt = h.clock()
	h.items[key] = st
}

func (h *Handler) readyBook(ctx context.Context, user *auth.Principal, itemID string) (libraryBook, string, error) {
	book, err := h.bookByItem(ctx, itemID)
	if err != nil {
		return libraryBook{}, "", err
	}
	if book.ItemID == "" || !user.CanAccessItem(db.Val(book.LibraryID), bool(book.Explicit), book.Tags.V) {
		return book, "", nil
	}
	return book, itemASIN(book), nil
}

func (h *Handler) bookByItem(ctx context.Context, itemID string) (libraryBook, error) {
	var row libraryBook
	err := h.db.Get(ctx, &row, `SELECT li.id AS itemId, li.mediaId, li.libraryId, li.path, li.relPath,
       b.asin, b.title, b.duration, b.explicit, b.tags
FROM libraryItems li
JOIN books b ON b.id = li.mediaId
WHERE li.id = ? AND li.mediaType = 'book' AND IFNULL(li.isMissing, 0) = 0`, itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return libraryBook{}, nil
	}
	if err != nil {
		return libraryBook{}, fmt.Errorf("load book %s: %w", itemID, err)
	}
	return row, nil
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
