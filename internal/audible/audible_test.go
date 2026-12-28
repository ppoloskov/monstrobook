package audible

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/playback"
	"monstrobook/internal/testassert"
)

const (
	rootID    = "c2eedd44-2b7f-44cf-a18f-2687b798c386"
	novelItem = "91bb63f7-97c9-4230-8fd0-1dfd994977ea"
	novelBook = "85ab0f32-b17f-4c9a-883e-a61e260f1e46"
	sagaItem  = "b3c61dfc-dd4b-47ee-8998-0340c1228f52"
	sagaBook  = "5e33de11-3e94-4c51-87d8-d06d2928ac38"
	secret    = "audible-test-secret"
)

type mockAudible struct {
	mu            sync.Mutex
	registerHits  int
	refreshHits   int
	getHits       int
	putHits       int
	metadataHits  int
	libraryHits   int
	libraryPages  []string
	libraryItems  int
	lastASINs     []string
	putBodies     []map[string]any
	positions     map[string]Position
	byToken       map[string]map[string]Position
	libraryOwned  map[string]bool
	nextADP       int
	includeACR    bool
	failMetadata  bool
	rejectACR     string
	delay         time.Duration
	metadataDelay time.Duration
	accessToken   string
	refreshToken  string
	privateKeyPEM string
}

func newMock(t *testing.T) (*mockAudible, *httptest.Server) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	testassert.NoError(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	m := &mockAudible{
		positions:     map[string]Position{},
		byToken:       map[string]map[string]Position{},
		libraryOwned:  map[string]bool{},
		includeACR:    false,
		accessToken:   "access-1",
		refreshToken:  "refresh-1",
		privateKeyPEM: string(pemBytes),
	}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *mockAudible) hits() (get, put int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getHits, m.putHits
}

func (m *mockAudible) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case r.URL.Path == "/auth/register":
		m.registerHits++
		m.nextADP++
		adp := "adp-" + string(rune('0'+m.nextADP))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"response": map[string]any{
				"success": map[string]any{
					"tokens": map[string]any{
						"bearer": map[string]any{
							"access_token":  m.accessToken,
							"refresh_token": m.refreshToken,
							"expires_in":    3600,
						},
						"mac_dms": map[string]any{
							"adp_token":          adp,
							"device_private_key": m.privateKeyPEM,
						},
					},
				},
			},
		})
	case r.URL.Path == "/auth/token":
		m.refreshHits++
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "refresh-1") {
			http.Error(w, "bad refresh", http.StatusBadRequest)
			return
		}
		m.accessToken = "access-2"
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "expires_in": "3600"})
	case r.URL.Path == "/auth/deregister":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	case r.URL.Path == "/1.0/annotations/lastpositions":
		m.getHits++
		delay := m.delay
		m.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		m.mu.Lock()
		if r.Header.Get("x-adp-signature") == "" {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		asins := strings.Split(r.URL.Query().Get("asins"), ",")
		m.lastASINs = append(m.lastASINs, asins...)
		annots := make([]map[string]any, 0, len(asins))
		for _, asin := range asins {
			pos, ok := m.positions[asin]
			if tokenPos, found := m.byToken[r.Header.Get("x-adp-token")]; found {
				pos, ok = tokenPos[asin]
			}
			if !ok {
				annots = append(annots, map[string]any{
					"asin": asin,
					"last_position_heard": map[string]any{
						"status": "DoesNotExist",
					},
				})
				continue
			}
			updated := time.UnixMilli(pos.LastUpdated).UTC().Format("2006-01-02 15:04:05.000")
			annot := map[string]any{
				"asin": asin,
				"last_position_heard": map[string]any{
					"status":       pos.Status,
					"position_ms":  pos.PositionMs,
					"last_updated": updated,
				},
			}
			if m.includeACR && pos.ACR != "" {
				annot["acr"] = pos.ACR
			}
			annots = append(annots, annot)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"asin_last_position_heard_annots": annots,
			"response_groups":                 []string{"always-returned"},
		})
	case strings.HasPrefix(r.URL.Path, "/1.0/lastpositions/"):
		if r.Header.Get("x-adp-signature") == "" {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		acr, _ := body["acr"].(string)
		if acr == "" {
			http.Error(w, "missing acr", http.StatusBadRequest)
			return
		}
		if m.rejectACR != "" && acr == m.rejectACR {
			http.Error(w, "rejected acr", http.StatusBadRequest)
			return
		}
		m.putHits++
		m.putBodies = append(m.putBodies, body)
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(r.URL.Path, "/1.0/content/") && strings.HasSuffix(r.URL.Path, "/metadata"):
		m.metadataHits++
		delay := m.metadataDelay
		m.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		m.mu.Lock()
		if r.Header.Get("x-adp-signature") == "" {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		if m.failMetadata {
			http.Error(w, "no metadata", http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("response_groups") != "content_reference" || r.URL.Query().Get("drm_type") != "Adrm" || r.URL.Query().Get("quality") != "High" {
			http.Error(w, "bad metadata query", http.StatusBadRequest)
			return
		}
		asin := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/1.0/content/"), "/metadata")
		if !m.ownsASIN(r.Header.Get("x-adp-token"), asin) {
			http.NotFound(w, r)
			return
		}
		pos, _ := m.lookupPosition(r.Header.Get("x-adp-token"), asin)
		acr := pos.ACR
		if acr == "" {
			acr = "CR!TEST" + asin
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content_metadata": map[string]any{
				"content_reference": map[string]any{"acr": acr},
			},
		})
	case r.URL.Path == "/1.0/library":
		m.libraryHits++
		if r.Header.Get("x-adp-signature") == "" {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		page := r.URL.Query().Get("page")
		m.libraryPages = append(m.libraryPages, page)
		if page == "" || page == "0" {
			http.Error(w, "page must be 1-based", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("response_groups") != "product_attrs" {
			http.Error(w, "bad library query", http.StatusBadRequest)
			return
		}
		asins := m.ownedASINs(r.Header.Get("x-adp-token"))
		items := make([]map[string]any, 0, len(asins))
		for _, asin := range asins {
			items = append(items, map[string]any{"asin": asin})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total_results": len(items)})
	case strings.HasPrefix(r.URL.Path, "/1.0/library/"):
		m.libraryItems++
		if r.Header.Get("x-adp-signature") == "" {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("response_groups") != "product_attrs" {
			http.Error(w, "bad library item query", http.StatusBadRequest)
			return
		}
		asin := strings.TrimPrefix(r.URL.Path, "/1.0/library/")
		if !m.ownsASIN(r.Header.Get("x-adp-token"), asin) {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"item": map[string]any{"asin": asin}})
	default:
		http.NotFound(w, r)
	}
}

func (m *mockAudible) ownsASIN(token, asin string) bool {
	if m.libraryOwned[asin] {
		return true
	}
	_, ok := m.lookupPosition(token, asin)
	return ok
}

func (m *mockAudible) ownedASINs(token string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(asin string) {
		if asin == "" || seen[asin] {
			return
		}
		seen[asin] = true
		out = append(out, asin)
	}
	for asin := range m.libraryOwned {
		add(asin)
	}
	if tokenPos, found := m.byToken[token]; found {
		for asin := range tokenPos {
			add(asin)
		}
		return out
	}
	for asin := range m.positions {
		add(asin)
	}
	return out
}

func (m *mockAudible) lookupPosition(token, asin string) (Position, bool) {
	if tokenPos, found := m.byToken[token]; found {
		pos, ok := tokenPos[asin]
		return pos, ok
	}
	pos, ok := m.positions[asin]
	return pos, ok
}

type rig struct {
	t    *testing.T
	db   *db.DB
	h    *Handler
	mux  *http.ServeMux
	mock *mockAudible
	dir  string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	d := dbtest.Fixture(t)
	mock, srv := newMock(t)
	dir := t.TempDir()
	h, err := New(d, nil, playback.NewProgress(d), nil, Options{
		ConfigDir: dir, Secret: []byte(secret), Client: srv.Client(),
		Endpoints: Endpoints{AmazonAPI: srv.URL, AudibleAPI: srv.URL},
	})
	testassert.NoError(t, err)
	t.Cleanup(h.Close)
	mux := http.NewServeMux()
	h.Routes(mux)
	_, err = d.Exec(context.Background(), `UPDATE books SET asin = 'B00TEST001', duration = 100 WHERE id = ?`, novelBook)
	testassert.NoError(t, err)
	_, err = d.Exec(context.Background(), `UPDATE books SET asin = 'B00TEST002', duration = 200 WHERE id = ?`, sagaBook)
	testassert.NoError(t, err)
	return &rig{t: t, db: d, h: h, mux: mux, mock: mock, dir: dir}
}

func (r *rig) user() *auth.Principal {
	r.t.Helper()
	var row db.User
	testassert.NoError(r.t, r.db.Get(context.Background(), &row, `SELECT * FROM users WHERE id = ?`, rootID))
	return auth.NewPrincipal(row)
}

func (r *rig) do(method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(auth.WithUser(req.Context(), r.user()))
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req)
	return w
}

func (r *rig) account() Account {
	r.t.Helper()
	accs, err := r.h.store.listAccounts(context.Background(), rootID)
	testassert.NoError(r.t, err)
	if len(accs) == 0 {
		r.t.Fatal("no linked audible account")
	}
	return accs[0]
}

func (r *rig) connect() {
	r.t.Helper()
	start := r.do(http.MethodPost, "/api/me/audible/connect", `{"marketplace":"us"}`)
	if start.Code != 200 {
		r.t.Fatalf("connect: %d %s", start.Code, start.Body.String())
	}
	var started connectResponse
	testassert.NoError(r.t, json.Unmarshal(start.Body.Bytes(), &started))
	u, err := url.Parse(started.LoginURL)
	testassert.NoError(r.t, err)
	if u.Query().Get("openid.oa2.code_challenge") == "" || u.Query().Get("openid.oa2.code_challenge_method") != "S256" {
		r.t.Fatalf("login URL missing PKCE: %s", started.LoginURL)
	}
	redirect := "https://www.amazon.com/ap/maplanding?openid.oa2.authorization_code=AUTHCODE"
	done := r.do(http.MethodPost, "/api/me/audible/complete", `{"redirectUrl":"`+redirect+`"}`)
	if done.Code != 200 {
		r.t.Fatalf("complete: %d %s", done.Code, done.Body.String())
	}
	r.wait()
}

func (r *rig) wait() {
	r.t.Helper()
	done := make(chan struct{})
	go func() {
		r.h.async.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		r.t.Fatal("timed out waiting for Audible background work")
	}
}

func TestOAuthURLAndMarketplaces(t *testing.T) {
	if len(Marketplaces()) != 11 {
		t.Fatalf("marketplaces = %d", len(Marketplaces()))
	}
	m, err := lookupMarketplace("uk")
	testassert.NoError(t, err)
	got := oauthURL(m, "serialserialserialserialserialserialse", "verifier")
	if !strings.Contains(got, "https://www.amazon.co.uk/ap/signin?") || !strings.Contains(got, "code_challenge=") {
		t.Fatalf("oauth URL = %s", got)
	}
	code, err := authorizationCode("https://www.amazon.co.uk/ap/maplanding?openid.oa2.authorization_code=ABC")
	testassert.NoError(t, err)
	if code != "ABC" {
		t.Fatalf("code = %s", code)
	}
}

func TestCredentialEncryptionRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := openStore(filepath.Join(dir, "audible.sqlite"), []byte(secret))
	testassert.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	acc := Account{
		ID: "acc-1", UserID: "u1", Label: "US", Marketplace: "us", Enabled: true,
		Credentials: credentials{AccessToken: "tok-secret", RefreshToken: "ref-secret", ADPToken: "adp-secret", DevicePrivateKey: "pem-secret", DeviceSerial: "serial"},
	}
	testassert.NoError(t, st.saveAccount(context.Background(), acc))
	raw, err := os.ReadFile(filepath.Join(dir, "audible.sqlite"))
	testassert.NoError(t, err)
	if strings.Contains(string(raw), "tok-secret") || strings.Contains(string(raw), "ref-secret") || strings.Contains(string(raw), "adp-secret") {
		t.Fatal("sidecar database stored credentials in plaintext")
	}
	got, ok, err := st.loadAccount(context.Background(), "u1", "acc-1")
	testassert.NoError(t, err)
	if !ok || got.Credentials.AccessToken != "tok-secret" {
		t.Fatalf("loaded %+v", got)
	}
	other, err := openStore(filepath.Join(dir, "audible.sqlite"), []byte("wrong-secret"))
	testassert.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	if _, _, err := other.loadAccount(context.Background(), "u1", "acc-1"); err == nil {
		t.Fatal("wrong secret decrypted credentials")
	}
}

func TestConnectCompleteDisconnectAndStatusHidesSecrets(t *testing.T) {
	r := newRig(t)
	r.connect()
	if r.mock.registerHits != 1 {
		t.Fatalf("register hits = %d", r.mock.registerHits)
	}
	status := r.do(http.MethodGet, "/api/me/audible", "")
	if status.Code != 200 {
		t.Fatalf("status %d %s", status.Code, status.Body.String())
	}
	body := status.Body.String()
	for _, leak := range []string{"access-1", "refresh-1", "adp-1", "PRIVATE KEY"} {
		if strings.Contains(body, leak) {
			t.Fatalf("status leaked %q: %s", leak, body)
		}
	}
	var st Status
	testassert.NoError(t, json.Unmarshal(status.Body.Bytes(), &st))
	if !st.Connected || len(st.Accounts) != 1 || st.Accounts[0].Marketplace != "us" || st.Accounts[0].Label != "US" || !st.Enabled || st.IntervalMinutes != 0 || st.PullTimeoutSeconds != 3 {
		t.Fatalf("status %+v", st)
	}
	page := httptest.NewRecorder()
	r.mux.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/audible", nil))
	if page.Code != 200 || !strings.Contains(page.Body.String(), "Audible listening progress") {
		t.Fatalf("settings page %d", page.Code)
	}
	off := r.do(http.MethodDelete, "/api/me/audible", "")
	if off.Code != 200 {
		t.Fatalf("disconnect %d %s", off.Code, off.Body.String())
	}
	var after Status
	testassert.NoError(t, json.Unmarshal(r.do(http.MethodGet, "/api/me/audible", "").Body.Bytes(), &after))
	if after.Connected {
		t.Fatal("still connected after disconnect")
	}
}

func TestEnableDisableAndInterval(t *testing.T) {
	r := newRig(t)
	r.connect()
	patched := r.do(http.MethodPatch, "/api/me/audible", `{"enabled":false,"intervalMinutes":15}`)
	if patched.Code != 200 {
		t.Fatalf("patch %d %s", patched.Code, patched.Body.String())
	}
	var st Status
	testassert.NoError(t, json.Unmarshal(patched.Body.Bytes(), &st))
	if st.Enabled || st.IntervalMinutes != 15 {
		t.Fatalf("patched %+v", st)
	}
	bad := r.do(http.MethodPatch, "/api/me/audible", `{"intervalMinutes":1}`)
	if bad.Code != 400 {
		t.Fatalf("short interval status %d", bad.Code)
	}
	settings, err := r.h.store.loadSettings(context.Background(), rootID)
	testassert.NoError(t, err)
	if settings.Enabled {
		t.Fatal("user sync should be disabled")
	}
	if due(settings, time.Now()) {
		t.Fatal("disabled account should not be due")
	}
	settings.Enabled = true
	settings.IntervalMinutes = 0
	if due(settings, time.Now()) {
		t.Fatal("sweep off should not be due")
	}
	settings.Enabled = true
	settings.IntervalMinutes = 15
	settings.LastSyncAt = time.Now().Add(-20 * time.Minute).UnixMilli()
	if !due(settings, time.Now()) {
		t.Fatal("enabled account past its interval should be due")
	}
	settings.LastSyncAt = time.Now().UnixMilli()
	if due(settings, time.Now()) {
		t.Fatal("recent sync should not be due")
	}
}

func TestTokenRefreshBeforeAPI(t *testing.T) {
	r := newRig(t)
	r.connect()
	acc := r.account()
	acc.Credentials.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	testassert.NoError(t, r.h.store.saveAccount(context.Background(), acc))
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 12000, LastUpdated: time.Now().UnixMilli(), Status: "Exists", ACR: "ACR1"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.refreshHits == 0 {
		t.Fatal("expired access token was not refreshed")
	}
	got := r.account()
	if got.Credentials.AccessToken != "access-2" {
		t.Fatalf("refreshed token not persisted: %s", got.Credentials.AccessToken)
	}
}

func TestTwoWayNewestWinsAndDeadband(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now().UnixMilli()

	// Audible is newer: pull into Monstrobook.
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 40000, LastUpdated: now, Status: "Exists", ACR: "ACR1"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("pull sync %d %s", sync.Code, sync.Body.String())
	}
	var result SyncResult
	testassert.NoError(t, json.Unmarshal(sync.Body.Bytes(), &result))
	if result.Pulled < 1 {
		t.Fatalf("expected pull, got %+v", result)
	}
	var current float64
	var updated string
	testassert.NoError(t, r.db.Get(context.Background(), &current, `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook))
	if current != 40 {
		t.Fatalf("pulled currentTime = %v", current)
	}

	// Local is newer: push to Audible.
	later := now + 60_000
	_, err := r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 70, updatedAt = ? WHERE userId = ? AND mediaItemId = ?`, db.FromMillis(later), rootID, novelBook)
	testassert.NoError(t, err)
	r.mock.putHits = 0
	sync = r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("push sync %d %s", sync.Code, sync.Body.String())
	}
	testassert.NoError(t, json.Unmarshal(sync.Body.Bytes(), &result))
	if result.Pushed < 1 || r.mock.putHits < 1 {
		t.Fatalf("expected push, result %+v puts %d", result, r.mock.putHits)
	}
	if r.mock.putBodies[len(r.mock.putBodies)-1]["acr"] != "ACR1" {
		t.Fatalf("put body %+v", r.mock.putBodies)
	}

	// Deadband: timestamps within 5s and similar positions are a no-op.
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 70100, LastUpdated: later + 1000, Status: "Exists", ACR: "ACR1"}
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 70, updatedAt = ? WHERE userId = ? AND mediaItemId = ?`, db.FromMillis(later), rootID, novelBook)
	testassert.NoError(t, err)
	beforePuts := r.mock.putHits
	sync = r.do(http.MethodPost, "/api/me/audible/sync", "")
	testassert.NoError(t, json.Unmarshal(sync.Body.Bytes(), &result))
	testassert.NoError(t, r.db.Get(context.Background(), &current, `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook))
	testassert.NoError(t, r.db.Get(context.Background(), &updated, `SELECT updatedAt FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook))
	if current != 70 {
		t.Fatalf("deadband changed currentTime to %v", current)
	}
	if r.mock.putHits != beforePuts {
		t.Fatal("deadband pushed to Audible")
	}
}

func TestMissingACRDoesNotFailSync(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.mock.includeACR = false
	r.mock.failMetadata = true
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-audible',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	var result SyncResult
	testassert.NoError(t, json.Unmarshal(sync.Body.Bytes(), &result))
	if result.Failed != 0 {
		t.Fatalf("missing acr failed the sync: %+v", result)
	}
	if r.mock.putHits != 0 {
		t.Fatal("push happened without acr")
	}
}

func TestASINFallbackFromPath(t *testing.T) {
	book := libraryBook{ASIN: db.Ptr(""), RelPath: db.Ptr("Author/Title [B00PATH001]")}
	if got := itemASIN(book); got != "B00PATH001" {
		t.Fatalf("fallback ASIN = %q", got)
	}
	book.ASIN = db.Ptr("B00META001")
	if got := itemASIN(book); got != "B00META001" {
		t.Fatalf("metadata ASIN = %q", got)
	}
}

func TestChunkedLastPositions(t *testing.T) {
	r := newRig(t)
	r.connect()
	asins := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		asins = append(asins, "B00CHUNK"+string([]byte{'0' + byte(i/10), '0' + byte(i%10)}))
	}
	acc := r.account()
	market, _ := lookupMarketplace("us")
	_, _, err := r.h.client.lastPositions(context.Background(), market, acc.Credentials, asins)
	testassert.NoError(t, err)
	if r.mock.getHits < 2 {
		t.Fatalf("expected chunked GETs, hits=%d", r.mock.getHits)
	}
}

func TestResolveConflictTable(t *testing.T) {
	cases := []struct {
		name                               string
		localMs, audibleMs, local, audible int64
		hasLocal, hasAudible               bool
		want                               decision
	}{
		{"pull newer audible", 1000, 20000, 1000, 9000, true, true, decidePull},
		{"push newer local", 20000, 1000, 9000, 1000, true, true, decidePush},
		{"deadband", 10000, 12000, 5000, 20000, true, true, decideSkip},
		{"no audible progress", 1000, 0, 8000, 0, true, false, decidePush},
		{"audible only", 0, 1000, 0, 8000, false, true, decidePull},
	}
	for _, tc := range cases {
		if got := resolveConflict(tc.localMs, tc.audibleMs, tc.local, tc.audible, tc.hasLocal, tc.hasAudible); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestPullItemOnOpenAndCooldown(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	r := newRig(t)
	r.h.client.setNow(func() time.Time { return time.Unix(0, now.Load()) })
	r.connect()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 33000, LastUpdated: time.Unix(0, now.Load()).UnixMilli(), Status: "Exists", ACR: "ACR1"}
	before, _ := r.mock.hits()
	r.h.PullItem(context.Background(), r.user(), novelItem, "")
	got, _ := r.mock.hits()
	if got <= before {
		t.Fatal("open/play pull did not query Audible")
	}
	var current float64
	testassert.NoError(t, r.db.Get(context.Background(), &current, `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook))
	if current != 33 {
		t.Fatalf("pulled currentTime = %v", current)
	}
	mid, _ := r.mock.hits()
	r.h.PullItem(context.Background(), r.user(), novelItem, "")
	got, _ = r.mock.hits()
	if got != mid {
		t.Fatal("pull cooldown did not suppress a second open")
	}
	now.Store(time.Unix(0, now.Load()).Add(pullCooldown + time.Second).UnixNano())
	r.h.PullItem(context.Background(), r.user(), novelItem, "")
	got, _ = r.mock.hits()
	if got <= mid {
		t.Fatal("pull after cooldown did not query Audible")
	}
}

func TestThrottledPushAndFlushOnClose(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	stamp := func() time.Time { return time.Unix(0, now.Load()) }
	r := newRig(t)
	r.h.client.setNow(stamp)
	r.connect()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: stamp().Add(-time.Minute).UnixMilli(), Status: "Exists", ACR: "ACR1"}
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-push',?,'book',100,20,0,'{"libraryItemId":"`+novelItem+`","progress":0.2}',?,?,?)`,
		novelBook, rootID, db.FromMillis(stamp().UnixMilli()), db.FromMillis(stamp().UnixMilli()))
	testassert.NoError(t, err)

	r.h.PushItem(rootID, novelItem, "", false)
	r.wait()
	if _, puts := r.mock.hits(); puts != 1 {
		t.Fatalf("first playback push puts = %d", puts)
	}
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 40, updatedAt = ? WHERE id = 'mp-push'`, db.FromMillis(stamp().Add(20*time.Second).UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", false)
	r.wait()
	if _, puts := r.mock.hits(); puts != 1 {
		t.Fatalf("throttled playback push puts = %d", puts)
	}
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 55, updatedAt = ? WHERE id = 'mp-push'`, db.FromMillis(stamp().Add(40*time.Second).UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", true)
	r.wait()
	if _, puts := r.mock.hits(); puts != 2 {
		t.Fatalf("close flush puts = %d", puts)
	}
}

func TestScheduledSweepDefaultsOff(t *testing.T) {
	r := newRig(t)
	r.connect()
	settings, err := r.h.store.loadSettings(context.Background(), rootID)
	testassert.NoError(t, err)
	if settings.IntervalMinutes != 0 {
		t.Fatalf("new account sweep interval = %d", settings.IntervalMinutes)
	}
	if due(settings, time.Now().Add(24*time.Hour)) {
		t.Fatal("default-off sweep became due")
	}
	enabled, err := r.h.store.listDueUsers(context.Background())
	testassert.NoError(t, err)
	if len(enabled) != 0 {
		t.Fatalf("scheduler listed %d accounts with sweep off", len(enabled))
	}
}

func TestMigrateExistingSidecar(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audible.sqlite")
	raw, err := sql.Open("sqlite", path)
	testassert.NoError(t, err)
	_, err = raw.Exec(`CREATE TABLE accounts (
	  user_id TEXT PRIMARY KEY, marketplace TEXT NOT NULL, credentials BLOB NOT NULL,
	  enabled INTEGER NOT NULL DEFAULT 1, interval_minutes INTEGER NOT NULL DEFAULT 60,
	  pull_timeout_seconds INTEGER NOT NULL DEFAULT 3,
	  last_sync_at INTEGER, last_result TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
	  CREATE TABLE acr_cache (user_id TEXT NOT NULL, asin TEXT NOT NULL, acr TEXT NOT NULL, PRIMARY KEY (user_id, asin));`)
	testassert.NoError(t, err)
	blob, err := encrypt(deriveKey([]byte(secret)), []byte(`{"accessToken":"legacy-token","refreshToken":"legacy-refresh","adpToken":"legacy-adp","devicePrivateKey":"legacy-key"}`))
	testassert.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO accounts(user_id, marketplace, credentials, enabled, interval_minutes, pull_timeout_seconds, created_at, updated_at) VALUES('u1','uk',?,1,60,7,1,1)`, blob)
	testassert.NoError(t, err)
	_, err = raw.Exec(`INSERT INTO acr_cache(user_id, asin, acr) VALUES('u1','B00LEGACY01','ACR-LEGACY')`)
	testassert.NoError(t, err)
	testassert.NoError(t, raw.Close())
	st, err := openStore(path, []byte(secret))
	testassert.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	settings, err := st.loadSettings(context.Background(), "u1")
	testassert.NoError(t, err)
	if !settings.Enabled || settings.IntervalMinutes != 60 || settings.PullTimeoutSeconds != 7 {
		t.Fatalf("migrated settings %+v", settings)
	}
	accs, err := st.listAccounts(context.Background(), "u1")
	testassert.NoError(t, err)
	if len(accs) != 1 || accs[0].Label != "UK" || accs[0].Marketplace != "uk" || accs[0].Credentials.AccessToken != "legacy-token" {
		t.Fatalf("migrated accounts %+v", accs)
	}
	acr, err := st.cachedACR(context.Background(), accs[0].ID, "B00LEGACY01")
	testassert.NoError(t, err)
	if acr != "ACR-LEGACY" {
		t.Fatalf("migrated acr %q", acr)
	}
}

func TestPullTimeoutSetting(t *testing.T) {
	r := newRig(t)
	r.connect()
	patched := r.do(http.MethodPatch, "/api/me/audible", `{"pullTimeoutSeconds":10}`)
	if patched.Code != 200 {
		t.Fatalf("patch %d %s", patched.Code, patched.Body.String())
	}
	var st Status
	testassert.NoError(t, json.Unmarshal(patched.Body.Bytes(), &st))
	if st.PullTimeoutSeconds != 10 {
		t.Fatalf("timeout %+v", st)
	}
	if bad := r.do(http.MethodPatch, "/api/me/audible", `{"pullTimeoutSeconds":0}`); bad.Code != 400 {
		t.Fatalf("zero timeout status %d", bad.Code)
	}
	if bad := r.do(http.MethodPatch, "/api/me/audible", `{"pullTimeoutSeconds":31}`); bad.Code != 400 {
		t.Fatalf("long timeout status %d", bad.Code)
	}
	settings, err := r.h.store.loadSettings(context.Background(), rootID)
	testassert.NoError(t, err)
	if settings.PullTimeoutSeconds != 10 {
		t.Fatalf("stored timeout %d", settings.PullTimeoutSeconds)
	}
}

func TestPullItemHonorsTimeout(t *testing.T) {
	r := newRig(t)
	r.connect()
	patched := r.do(http.MethodPatch, "/api/me/audible", `{"pullTimeoutSeconds":1}`)
	if patched.Code != 200 {
		t.Fatalf("patch %d %s", patched.Code, patched.Body.String())
	}
	r.mock.mu.Lock()
	r.mock.delay = 4 * time.Second
	r.mock.mu.Unlock()
	start := time.Now()
	r.h.PullItem(context.Background(), r.user(), novelItem, "")
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("pull waited %s, want about 1s", elapsed)
	}
}

func TestMultiAccountLifecycleAndIsolation(t *testing.T) {
	r := newRig(t)
	r.connect()
	first := r.account()
	r.do(http.MethodPost, "/api/me/audible/connect", `{"marketplace":"uk","label":"UK Family"}`)
	done := r.do(http.MethodPost, "/api/me/audible/complete", `{"redirectUrl":"https://www.amazon.co.uk/ap/maplanding?openid.oa2.authorization_code=AUTH2","label":"UK Family"}`)
	if done.Code != 200 {
		t.Fatalf("second complete %d %s", done.Code, done.Body.String())
	}
	r.wait()
	var st Status
	testassert.NoError(t, json.Unmarshal(done.Body.Bytes(), &st))
	if len(st.Accounts) != 2 || st.Accounts[1].Label != "UK Family" || st.Accounts[1].Marketplace != "uk" {
		t.Fatalf("accounts %+v", st.Accounts)
	}
	renamed := r.do(http.MethodPatch, "/api/me/audible/accounts/"+first.ID, `{"label":"US Personal","enabled":false}`)
	if renamed.Code != 200 {
		t.Fatalf("rename %d %s", renamed.Code, renamed.Body.String())
	}
	testassert.NoError(t, json.Unmarshal(renamed.Body.Bytes(), &st))
	if st.Accounts[0].Label != "US Personal" || st.Accounts[0].Enabled {
		t.Fatalf("updated account %+v", st.Accounts[0])
	}
	removed := r.do(http.MethodDelete, "/api/me/audible/accounts/"+st.Accounts[1].ID, "")
	if removed.Code != 200 {
		t.Fatalf("remove %d %s", removed.Code, removed.Body.String())
	}
	testassert.NoError(t, json.Unmarshal(removed.Body.Bytes(), &st))
	if len(st.Accounts) != 1 {
		t.Fatalf("remaining %+v", st.Accounts)
	}

	listener := "f6af59cf-3988-45fe-b0ad-81420a953f9d"
	req := httptest.NewRequest(http.MethodPatch, "/api/me/audible/accounts/"+first.ID, strings.NewReader(`{"label":"stolen"}`))
	req.Header.Set("Content-Type", "application/json")
	var row db.User
	testassert.NoError(t, r.db.Get(context.Background(), &row, `SELECT * FROM users WHERE id = ?`, listener))
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(row))))
	if w.Code != 404 {
		t.Fatalf("other user patch status %d", w.Code)
	}
}

func TestASINRoutingAcrossAccounts(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.do(http.MethodPost, "/api/me/audible/connect", `{"marketplace":"uk"}`)
	done := r.do(http.MethodPost, "/api/me/audible/complete", `{"redirectUrl":"https://www.amazon.co.uk/ap/maplanding?openid.oa2.authorization_code=AUTH2"}`)
	if done.Code != 200 {
		t.Fatalf("second complete %d %s", done.Code, done.Body.String())
	}
	r.wait()
	accs, err := r.h.store.listAccounts(context.Background(), rootID)
	testassert.NoError(t, err)
	if len(accs) != 2 {
		t.Fatalf("accounts %d", len(accs))
	}
	now := time.Now().UnixMilli()
	r.mock.mu.Lock()
	r.mock.byToken[accs[0].Credentials.ADPToken] = map[string]Position{
		"B00TEST001": {ASIN: "B00TEST001", PositionMs: 11000, LastUpdated: now, Status: "Exists", ACR: "ACR-A1"},
		"B00TEST003": {ASIN: "B00TEST003", PositionMs: 10000, LastUpdated: now - 20000, Status: "Exists", ACR: "ACR-A3"},
	}
	r.mock.byToken[accs[1].Credentials.ADPToken] = map[string]Position{
		"B00TEST002": {ASIN: "B00TEST002", PositionMs: 22000, LastUpdated: now, Status: "Exists", ACR: "ACR-B2"},
		"B00TEST003": {ASIN: "B00TEST003", PositionMs: 33000, LastUpdated: now, Status: "Exists", ACR: "ACR-B3"},
	}
	r.mock.mu.Unlock()
	var libraryID, folderID string
	testassert.NoError(t, r.db.Get(context.Background(), &libraryID, `SELECT libraryId FROM libraryItems WHERE id = ?`, novelItem))
	testassert.NoError(t, r.db.Get(context.Background(), &folderID, `SELECT libraryFolderId FROM libraryItems WHERE id = ?`, novelItem))
	_, err = r.db.Exec(context.Background(), `INSERT INTO books(id, title, asin, duration, createdAt, updatedAt) VALUES('book-shared','Shared','B00TEST003',100,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	testassert.NoError(t, err)
	_, err = r.db.Exec(context.Background(), `INSERT INTO libraryItems(id, mediaId, mediaType, libraryId, libraryFolderId, createdAt, updatedAt) VALUES('item-shared','book-shared','book',?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, libraryID, folderID)
	testassert.NoError(t, err)
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	var novel, saga, shared float64
	testassert.NoError(t, r.db.Get(context.Background(), &novel, `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook))
	testassert.NoError(t, r.db.Get(context.Background(), &saga, `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, sagaBook))
	testassert.NoError(t, r.db.Get(context.Background(), &shared, `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = 'book-shared'`, rootID))
	if novel != 11 {
		t.Fatalf("account A asin progress = %v", novel)
	}
	if saga != 22 {
		t.Fatalf("account B asin progress = %v", saga)
	}
	if shared != 33 {
		t.Fatalf("newest shared asin progress = %v", shared)
	}
}

func TestSidecarDoesNotTouchABSDatabase(t *testing.T) {
	r := newRig(t)
	r.connect()
	var n int
	testassert.NoError(t, r.db.Get(context.Background(), &n, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name LIKE 'audible%'`))
	if n != 0 {
		t.Fatal("Audible tables were created in the Audiobookshelf database")
	}
	if _, err := os.Stat(filepath.Join(r.dir, "audible.sqlite")); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(r.dir, "audible.sqlite"))
	testassert.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
}

func TestPushWhenLastPositionsHasNoACR(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-noacr',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists", ACR: "CR!ARYK6CAPHN6G7BFZGYS21BT3V1HC"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	var result SyncResult
	testassert.NoError(t, json.Unmarshal(sync.Body.Bytes(), &result))
	if result.Pushed < 1 || r.mock.putHits < 1 {
		t.Fatalf("expected push without lastpositions acr, result %+v puts %d metadata %d", result, r.mock.putHits, r.mock.metadataHits)
	}
	if got := r.mock.putBodies[len(r.mock.putBodies)-1]["acr"]; got != "CR!ARYK6CAPHN6G7BFZGYS21BT3V1HC" {
		t.Fatalf("put acr %v", got)
	}
	if r.mock.metadataHits < 1 {
		t.Fatal("push did not resolve ACR from content metadata")
	}
	acr, err := r.h.store.cachedACR(context.Background(), r.account().ID, "B00TEST001")
	testassert.NoError(t, err)
	if acr != "CR!ARYK6CAPHN6G7BFZGYS21BT3V1HC" {
		t.Fatalf("cached acr %q", acr)
	}
}

func TestEventPushResolvesMetadataACR(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now.Add(-time.Minute).UnixMilli(), Status: "Exists", ACR: "CR!EVENTACR000000000000000001"}
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-event-acr',?,'book',100,20,0,'{"libraryItemId":"`+novelItem+`","progress":0.2}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now.UnixMilli()), db.FromMillis(now.UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", true)
	r.wait()
	if r.mock.putHits != 1 {
		t.Fatalf("event push puts = %d metadata = %d", r.mock.putHits, r.mock.metadataHits)
	}
	if got := r.mock.putBodies[0]["acr"]; got != "CR!EVENTACR000000000000000001" {
		t.Fatalf("event put acr %v", got)
	}
	before := r.mock.metadataHits
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 40, updatedAt = ? WHERE id = 'mp-event-acr'`, db.FromMillis(now.Add(20*time.Second).UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", true)
	r.wait()
	if r.mock.putHits != 2 {
		t.Fatalf("cached ACR flush puts = %d", r.mock.putHits)
	}
	if r.mock.metadataHits != before {
		t.Fatalf("cached ACR was fetched again: %d -> %d", before, r.mock.metadataHits)
	}
}

func TestPullDoesNotFetchACR(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 33000, LastUpdated: time.Now().UnixMilli(), Status: "Exists", ACR: "CR!PULLSHOULDNOTUSE000000001"}
	r.h.PullItem(context.Background(), r.user(), novelItem, "")
	if r.mock.metadataHits != 0 {
		t.Fatalf("pull fetched metadata %d times", r.mock.metadataHits)
	}
	if r.mock.libraryItems != 0 {
		t.Fatalf("pull checked library ownership %d times", r.mock.libraryItems)
	}
	if r.mock.putHits != 0 {
		t.Fatalf("pull pushed %d times", r.mock.putHits)
	}
}

func TestSkippedPushIsThrottled(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	stamp := func() time.Time { return time.Unix(0, now.Load()) }
	r := newRig(t)
	r.h.client.setNow(stamp)
	r.connect()
	r.mock.failMetadata = true
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: stamp().Add(-time.Minute).UnixMilli(), Status: "Exists"}
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-skip',?,'book',100,20,0,'{"libraryItemId":"`+novelItem+`","progress":0.2}',?,?,?)`,
		novelBook, rootID, db.FromMillis(stamp().UnixMilli()), db.FromMillis(stamp().UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", false)
	r.wait()
	if r.mock.putHits != 0 {
		t.Fatal("push happened without acr")
	}
	first := r.mock.metadataHits
	if first < 1 {
		t.Fatal("skipped push did not attempt ACR lookup")
	}
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 40, updatedAt = ? WHERE id = 'mp-skip'`, db.FromMillis(stamp().Add(20*time.Second).UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", false)
	r.wait()
	if r.mock.metadataHits != first {
		t.Fatalf("playback tick retried ACR lookup: %d -> %d", first, r.mock.metadataHits)
	}
}

func (r *rig) placeSidecar(asin, sidecarASIN, acr string) string {
	r.t.Helper()
	dir := r.t.TempDir()
	name := "Single File Novel [" + asin + "].metadata.json"
	body := `{"title":"Single File Novel","ContentReference":{"acr":"` + acr + `","asin":"` + sidecarASIN + `"}}`
	path := filepath.Join(dir, name)
	testassert.NoError(r.t, os.WriteFile(path, []byte(body), 0o600))
	_, err := r.db.Exec(context.Background(), `UPDATE libraryItems SET path = ? WHERE id = ?`, dir, novelItem)
	testassert.NoError(r.t, err)
	return path
}

func TestSidecarACRUsedBeforeMetadata(t *testing.T) {
	r := newRig(t)
	r.connect()
	sidecar := r.placeSidecar("B00TEST001", "B00TEST001", "CR!SIDECARACR00000000000000001")
	before, err := os.ReadFile(sidecar)
	testassert.NoError(t, err)
	now := time.Now().UnixMilli()
	_, err = r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-sidecar',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists", ACR: "CR!METADATASHOLDNOTBEUSED0001"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.putHits < 1 {
		t.Fatalf("sidecar push puts = %d", r.mock.putHits)
	}
	if got := r.mock.putBodies[len(r.mock.putBodies)-1]["acr"]; got != "CR!SIDECARACR00000000000000001" {
		t.Fatalf("put acr %v", got)
	}
	if r.mock.metadataHits != 0 {
		t.Fatalf("sidecar ACR still requested metadata %d times", r.mock.metadataHits)
	}
	acr, err := r.h.store.cachedACR(context.Background(), r.account().ID, "B00TEST001")
	testassert.NoError(t, err)
	if acr != "CR!SIDECARACR00000000000000001" {
		t.Fatalf("cached sidecar acr %q", acr)
	}
	after, err := os.ReadFile(sidecar)
	testassert.NoError(t, err)
	if string(after) != string(before) {
		t.Fatal("sidecar file was modified")
	}
}

func TestSidecarASINMismatchFallsBackToMetadata(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.placeSidecar("B00TEST001", "B00OTHER001", "CR!WRONGASINACR00000000000001")
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-mismatch',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists", ACR: "CR!METADATAACR000000000000001"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.metadataHits < 1 {
		t.Fatal("mismatched sidecar ASIN did not fall through to metadata")
	}
	if got := r.mock.putBodies[len(r.mock.putBodies)-1]["acr"]; got != "CR!METADATAACR000000000000001" {
		t.Fatalf("put acr %v", got)
	}
}

func TestCachedACRWinsOverSidecar(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.placeSidecar("B00TEST001", "B00TEST001", "CR!SIDECARACR00000000000000001")
	testassert.NoError(t, r.h.store.putACR(context.Background(), r.account().ID, "B00TEST001", "CR!CACHEDACR000000000000000001"))
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-cache',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if got := r.mock.putBodies[len(r.mock.putBodies)-1]["acr"]; got != "CR!CACHEDACR000000000000000001" {
		t.Fatalf("put acr %v", got)
	}
	if r.mock.metadataHits != 0 {
		t.Fatalf("cached ACR requested metadata %d times", r.mock.metadataHits)
	}
}

func TestRejectedSidecarACRFallsBackToMetadata(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.placeSidecar("B00TEST001", "B00TEST001", "CR!SIDECARACR00000000000000001")
	r.mock.rejectACR = "CR!SIDECARACR00000000000000001"
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-reject',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists", ACR: "CR!METADATAACR000000000000001"}
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.metadataHits < 1 {
		t.Fatal("rejected sidecar ACR did not request metadata")
	}
	if r.mock.putHits < 1 {
		t.Fatal("fallback metadata ACR was not pushed")
	}
	if got := r.mock.putBodies[len(r.mock.putBodies)-1]["acr"]; got != "CR!METADATAACR000000000000001" {
		t.Fatalf("put acr %v", got)
	}
	acr, err := r.h.store.cachedACR(context.Background(), r.account().ID, "B00TEST001")
	testassert.NoError(t, err)
	if acr != "CR!METADATAACR000000000000001" {
		t.Fatalf("cache was not replaced: %q", acr)
	}
}

func TestSidecarDoesNotProveAccountOwnership(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.do(http.MethodPost, "/api/me/audible/connect", `{"marketplace":"uk"}`)
	done := r.do(http.MethodPost, "/api/me/audible/complete", `{"redirectUrl":"https://www.amazon.co.uk/ap/maplanding?openid.oa2.authorization_code=AUTH2"}`)
	if done.Code != 200 {
		t.Fatalf("second complete %d %s", done.Code, done.Body.String())
	}
	r.wait()
	accs, err := r.h.store.listAccounts(context.Background(), rootID)
	testassert.NoError(t, err)
	if len(accs) != 2 {
		t.Fatalf("accounts %d", len(accs))
	}
	r.placeSidecar("B00TEST001", "B00TEST001", "CR!SIDECARACR00000000000000001")
	now := time.Now().UnixMilli()
	r.mock.mu.Lock()
	r.mock.byToken[accs[0].Credentials.ADPToken] = map[string]Position{
		"B00TEST001": {ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now, Status: "Exists"},
	}
	r.mock.byToken[accs[1].Credentials.ADPToken] = map[string]Position{}
	r.mock.mu.Unlock()
	_, err = r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-own',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.putHits != 1 {
		t.Fatalf("sidecar ownership pushed to %d accounts", r.mock.putHits)
	}
	if got := r.mock.putBodies[0]["acr"]; got != "CR!SIDECARACR00000000000000001" {
		t.Fatalf("put acr %v", got)
	}
	if r.mock.metadataHits != 0 {
		t.Fatalf("owning sidecar push requested metadata %d times", r.mock.metadataHits)
	}
}

func TestOwnedDoesNotExistIsPushed(t *testing.T) {
	r := newRig(t)
	r.connect()
	r.mock.libraryOwned["B00TEST001"] = true
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-unplayed',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.putHits < 1 {
		t.Fatal("owned DoesNotExist title was not pushed")
	}
	if len(r.mock.libraryPages) == 0 || r.mock.libraryPages[0] != "1" {
		t.Fatalf("library paging = %v, want start at page 1", r.mock.libraryPages)
	}
	for _, page := range r.mock.libraryPages {
		if page == "0" {
			t.Fatal("library paging requested page 0")
		}
	}
}

func TestUnownedLibrary404IsNotPushed(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now().UnixMilli()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-unowned',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now), db.FromMillis(now+30_000))
	testassert.NoError(t, err)
	sync := r.do(http.MethodPost, "/api/me/audible/sync", "")
	if sync.Code != 200 {
		t.Fatalf("sync %d %s", sync.Code, sync.Body.String())
	}
	if r.mock.putHits != 0 {
		t.Fatal("pushed a title missing from the Audible library")
	}
	if r.mock.metadataHits != 0 {
		t.Fatalf("unowned title requested ACR metadata %d times", r.mock.metadataHits)
	}
}

func TestUnownedLookupIsCachedAcrossPushes(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now()
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-cache-miss',?,'book',100,20,0,'{"libraryItemId":"`+novelItem+`","progress":0.2}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now.UnixMilli()), db.FromMillis(now.UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", true)
	r.wait()
	first := r.mock.libraryItems
	if first < 1 {
		t.Fatal("unowned push did not check library/{asin}")
	}
	if r.mock.putHits != 0 {
		t.Fatal("unowned event push wrote a position")
	}
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 40, updatedAt = ? WHERE id = 'mp-cache-miss'`, db.FromMillis(now.Add(20*time.Second).UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", true)
	r.wait()
	if r.mock.libraryItems != first {
		t.Fatalf("negative ownership was rechecked: %d -> %d", first, r.mock.libraryItems)
	}
}

func TestOpenQueuesBackgroundPushWhenLocalNewer(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now.Add(-time.Minute).UnixMilli(), Status: "Exists", ACR: "CR!OPENPUSHACR000000000000001"}
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-open-push',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now.UnixMilli()), db.FromMillis(now.UnixMilli()))
	testassert.NoError(t, err)
	r.mock.mu.Lock()
	r.mock.metadataDelay = 2 * time.Second
	r.mock.mu.Unlock()
	start := time.Now()
	r.h.PullItem(context.Background(), r.user(), novelItem, "")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("open/play blocked %s on the background push", elapsed)
	}
	r.wait()
	if r.mock.putHits != 1 {
		t.Fatalf("open with newer local position puts = %d", r.mock.putHits)
	}
	if got := r.mock.putBodies[0]["acr"]; got != "CR!OPENPUSHACR000000000000001" {
		t.Fatalf("open push acr %v", got)
	}
}

func TestBackgroundPushDoesNotOverwriteNewerAudible(t *testing.T) {
	r := newRig(t)
	r.connect()
	now := time.Now()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: now.Add(-time.Minute).UnixMilli(), Status: "Exists", ACR: "CR!STALELOCALACR0000000000001"}
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-stale-push',?,'book',100,55,0,'{"libraryItemId":"`+novelItem+`","progress":0.55}',?,?,?)`,
		novelBook, rootID, db.FromMillis(now.UnixMilli()), db.FromMillis(now.UnixMilli()))
	testassert.NoError(t, err)
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 80000, LastUpdated: now.Add(time.Minute).UnixMilli(), Status: "Exists", ACR: "CR!STALELOCALACR0000000000001"}
	if err := r.h.pushItem(context.Background(), r.user(), novelItem, true, true); err != nil {
		t.Fatal(err)
	}
	if r.mock.putHits != 0 {
		t.Fatal("background push overwrote a newer Audible position")
	}
}

func TestCloseFlushWithinDeadbandStillPushes(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	stamp := func() time.Time { return time.Unix(0, now.Load()) }
	r := newRig(t)
	r.h.client.setNow(stamp)
	r.connect()
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 1000, LastUpdated: stamp().Add(-time.Minute).UnixMilli(), Status: "Exists", ACR: "ACR1"}
	_, err := r.db.Exec(context.Background(), `INSERT INTO mediaProgresses(id,mediaItemId,mediaItemType,duration,currentTime,isFinished,extraData,userId,createdAt,updatedAt) VALUES('mp-flush-deadband',?,'book',100,20,0,'{"libraryItemId":"`+novelItem+`","progress":0.2}',?,?,?)`,
		novelBook, rootID, db.FromMillis(stamp().UnixMilli()), db.FromMillis(stamp().UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", false)
	r.wait()
	if _, puts := r.mock.hits(); puts != 1 {
		t.Fatalf("first playback push puts = %d", puts)
	}
	r.mock.positions["B00TEST001"] = Position{ASIN: "B00TEST001", PositionMs: 20000, LastUpdated: stamp().UnixMilli(), Status: "Exists", ACR: "ACR1"}
	_, err = r.db.Exec(context.Background(), `UPDATE mediaProgresses SET currentTime = 40, updatedAt = ? WHERE id = 'mp-flush-deadband'`, db.FromMillis(stamp().Add(2*time.Second).UnixMilli()))
	testassert.NoError(t, err)
	r.h.PushItem(rootID, novelItem, "", true)
	r.wait()
	if _, puts := r.mock.hits(); puts != 2 {
		t.Fatalf("close flush within deadband puts = %d", puts)
	}
}
