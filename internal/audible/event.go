package audible

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
)

const (
	pullCooldown       = 45 * time.Second
	pushEvery          = 3 * time.Minute
	defaultPullTimeout = 3
	minPullTimeout     = 1
	maxPullTimeout     = 30
)

type itemKey struct {
	userID, itemID string
}

type itemState struct {
	lastPull   time.Time
	lastPush   time.Time
	lastPosMs  int64
	haveSynced bool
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
	acc, ok, err := h.store.loadAccount(ctx, user.ID)
	if err != nil || !ok || !acc.Enabled {
		return
	}
	if !h.claimPull(user.ID, itemID) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, pullTimeoutOf(acc))
	defer cancel()
	if err := h.syncItem(ctx, user, itemID, true); err != nil {
		slog.Info("audible item pull skipped", "user", user.ID, "item", itemID, "error", err)
	}
}

// PushItem queues a single-book Audible push. Playback ticks are throttled;
// flush sends immediately when the position moved past the deadband.
func (h *Handler) PushItem(userID, itemID, episodeID string, flush bool) {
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
		if err := h.pushItem(ctx, user, itemID, flush); err != nil && ctx.Err() == nil {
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

func (h *Handler) syncItem(ctx context.Context, user *auth.Principal, itemID string, twoWay bool) error {
	lock := h.userLock(user.ID)
	lock.Lock()
	defer lock.Unlock()

	acc, book, asin, err := h.readyBook(ctx, user, itemID)
	if err != nil || asin == "" {
		return err
	}
	market, err := lookupMarketplace(acc.Marketplace)
	if err != nil {
		return err
	}
	positions, cred, err := h.client.lastPositions(ctx, market, acc.Credentials, []string{asin})
	if err != nil {
		return err
	}
	acc.Credentials = cred
	if err := h.store.saveAccount(ctx, acc); err != nil {
		return err
	}
	audiblePos, hasAudible := positions[asin]
	if hasAudible && !strings.EqualFold(audiblePos.Status, "Exists") && audiblePos.Status != "" {
		hasAudible = false
	}
	if hasAudible && audiblePos.ACR != "" {
		_ = h.store.putACR(ctx, user.ID, asin, audiblePos.ACR)
	}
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
		audibleMs = audiblePos.LastUpdated
		audiblePosMs = audiblePos.PositionMs
	}
	switch resolveConflict(localMs, audibleMs, localPosMs, audiblePosMs, hasLocal, hasAudible) {
	case decidePull:
		if err := h.pull(ctx, user, book, audiblePos); err != nil {
			return err
		}
		h.remember(user.ID, itemID, audiblePosMs, false)
		h.notify(ctx, user)
	case decidePush:
		if !twoWay {
			return nil
		}
		return h.pushLocked(ctx, user, acc, market, book, asin, audiblePos, localPosMs)
	default:
		if hasAudible {
			h.remember(user.ID, itemID, audiblePosMs, false)
		} else if hasLocal {
			h.remember(user.ID, itemID, localPosMs, false)
		}
	}
	return nil
}

func (h *Handler) pushItem(ctx context.Context, user *auth.Principal, itemID string, flush bool) error {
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
	acc, book, asin, err := h.readyBook(ctx, user, itemID)
	if err != nil || asin == "" {
		return err
	}
	market, err := lookupMarketplace(acc.Marketplace)
	if err != nil {
		return err
	}
	acr, _ := h.store.cachedACR(ctx, user.ID, asin)
	var audiblePos Position
	if acr == "" {
		positions, cred, posErr := h.client.lastPositions(ctx, market, acc.Credentials, []string{asin})
		acc.Credentials = cred
		if posErr != nil {
			_ = h.store.saveAccount(ctx, acc)
			return posErr
		}
		audiblePos = positions[asin]
		acr = audiblePos.ACR
	}
	return h.pushLocked(ctx, user, acc, market, book, asin, audiblePos, posMs)
}

func (h *Handler) pushLocked(ctx context.Context, user *auth.Principal, acc Account, market Marketplace, book libraryBook, asin string, audiblePos Position, posMs int64) error {
	acr := audiblePos.ACR
	if acr == "" {
		acr, _ = h.store.cachedACR(ctx, user.ID, asin)
	}
	cred := acc.Credentials
	if acr == "" {
		var err error
		acr, cred, err = h.client.licenseACR(ctx, market, cred, asin)
		acc.Credentials = cred
		if err != nil {
			slog.Info("audible acr lookup skipped", "asin", asin, "error", err)
		} else if acr != "" {
			_ = h.store.putACR(ctx, user.ID, asin, acr)
		}
	}
	if acr == "" {
		_ = h.store.saveAccount(ctx, acc)
		return nil
	}
	var err error
	cred, err = h.client.putPosition(ctx, market, cred, asin, acr, posMs)
	acc.Credentials = cred
	if saveErr := h.store.saveAccount(ctx, acc); saveErr != nil && err == nil {
		err = saveErr
	}
	if err != nil {
		return err
	}
	h.remember(user.ID, book.ItemID, posMs, true)
	return nil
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
	if !flush && !st.lastPush.IsZero() && now.Sub(st.lastPush) < pushEvery {
		return false
	}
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
		st.lastPush = h.clock()
	}
	h.items[key] = st
}

func (h *Handler) readyBook(ctx context.Context, user *auth.Principal, itemID string) (Account, libraryBook, string, error) {
	acc, ok, err := h.store.loadAccount(ctx, user.ID)
	if err != nil {
		return Account{}, libraryBook{}, "", err
	}
	if !ok || !acc.Enabled {
		return Account{}, libraryBook{}, "", nil
	}
	book, err := h.bookByItem(ctx, itemID)
	if err != nil {
		return acc, libraryBook{}, "", err
	}
	if book.ItemID == "" || !user.CanAccessItem(db.Val(book.LibraryID), bool(book.Explicit), book.Tags.V) {
		return acc, book, "", nil
	}
	return acc, book, itemASIN(book), nil
}

func (h *Handler) bookByItem(ctx context.Context, itemID string) (libraryBook, error) {
	var row libraryBook
	err := h.db.Get(ctx, &row, `SELECT li.id AS itemId, li.mediaId, li.libraryId, li.path, li.relPath,
       b.asin, b.duration, b.explicit, b.tags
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
