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
	licenseHits   int
	lastASINs     []string
	putBodies     []map[string]any
	positions     map[string]Position
	includeACR    bool
	failLicense   bool
	delay         time.Duration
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
		includeACR:    true,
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
							"adp_token":          "adp-1",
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
			if !ok {
				continue
			}
			annot := map[string]any{
				"asin": asin,
				"last_position_heard": map[string]any{
					"status":       pos.Status,
					"position_ms":  pos.PositionMs,
					"last_updated": pos.LastUpdated,
				},
			}
			if m.includeACR {
				annot["acr"] = pos.ACR
			}
			annots = append(annots, annot)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"asin_last_position_heard_annots": annots})
	case strings.HasPrefix(r.URL.Path, "/1.0/lastpositions/"):
		m.putHits++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.putBodies = append(m.putBodies, body)
		w.WriteHeader(http.StatusOK)
	case strings.Contains(r.URL.Path, "/licenserequest"):
		m.licenseHits++
		if m.failLicense {
			http.Error(w, "no license", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content_metadata": map[string]any{"content_reference": map[string]any{"acr": "ACR-LICENSE"}}})
	default:
		http.NotFound(w, r)
	}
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
		UserID: "u1", Marketplace: "us", Enabled: true, IntervalMinutes: 30,
		Credentials: credentials{AccessToken: "tok-secret", RefreshToken: "ref-secret", ADPToken: "adp-secret", DevicePrivateKey: "pem-secret", DeviceSerial: "serial"},
	}
	testassert.NoError(t, st.saveAccount(context.Background(), acc))
	raw, err := os.ReadFile(filepath.Join(dir, "audible.sqlite"))
	testassert.NoError(t, err)
	if strings.Contains(string(raw), "tok-secret") || strings.Contains(string(raw), "ref-secret") || strings.Contains(string(raw), "adp-secret") {
		t.Fatal("sidecar database stored credentials in plaintext")
	}
	got, ok, err := st.loadAccount(context.Background(), "u1")
	testassert.NoError(t, err)
	if !ok || got.Credentials.AccessToken != "tok-secret" || got.IntervalMinutes != 30 {
		t.Fatalf("loaded %+v", got)
	}
	other, err := openStore(filepath.Join(dir, "audible.sqlite"), []byte("wrong-secret"))
	testassert.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	if _, _, err := other.loadAccount(context.Background(), "u1"); err == nil {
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
	if !st.Connected || st.Marketplace != "us" || !st.Enabled || st.IntervalMinutes != 0 || st.PullTimeoutSeconds != 3 {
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
	acc, ok, err := r.h.store.loadAccount(context.Background(), rootID)
	testassert.NoError(t, err)
	if !ok || acc.Enabled {
		t.Fatal("account should be disabled")
	}
	if due(acc, time.Now()) {
		t.Fatal("disabled account should not be due")
	}
	acc.Enabled = true
	acc.IntervalMinutes = 0
	if due(acc, time.Now()) {
		t.Fatal("sweep off should not be due")
	}
	acc.Enabled = true
	acc.IntervalMinutes = 15
	acc.LastSyncAt = time.Now().Add(-20 * time.Minute).UnixMilli()
	if !due(acc, time.Now()) {
		t.Fatal("enabled account past its interval should be due")
	}
	acc.LastSyncAt = time.Now().UnixMilli()
	if due(acc, time.Now()) {
		t.Fatal("recent sync should not be due")
	}
}

func TestTokenRefreshBeforeAPI(t *testing.T) {
	r := newRig(t)
	r.connect()
	acc, _, err := r.h.store.loadAccount(context.Background(), rootID)
	testassert.NoError(t, err)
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
	got, _, err := r.h.store.loadAccount(context.Background(), rootID)
	testassert.NoError(t, err)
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
	r.mock.failLicense = true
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
	acc, _, err := r.h.store.loadAccount(context.Background(), rootID)
	testassert.NoError(t, err)
	market, _ := lookupMarketplace("us")
	_, _, err = r.h.client.lastPositions(context.Background(), market, acc.Credentials, asins)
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
	acc, ok, err := r.h.store.loadAccount(context.Background(), rootID)
	testassert.NoError(t, err)
	if !ok || acc.IntervalMinutes != 0 {
		t.Fatalf("new account sweep interval = %d", acc.IntervalMinutes)
	}
	if due(acc, time.Now().Add(24*time.Hour)) {
		t.Fatal("default-off sweep became due")
	}
	enabled, err := r.h.store.listEnabled(context.Background())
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
	  last_sync_at INTEGER, last_result TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`)
	testassert.NoError(t, err)
	testassert.NoError(t, raw.Close())
	st, err := openStore(path, []byte(secret))
	testassert.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	acc := Account{UserID: "u1", Marketplace: "us", Enabled: true, IntervalMinutes: 60, Credentials: credentials{AccessToken: "a", RefreshToken: "r", ADPToken: "d", DevicePrivateKey: "k"}}
	testassert.NoError(t, st.saveAccount(context.Background(), acc))
	got, ok, err := st.loadAccount(context.Background(), "u1")
	testassert.NoError(t, err)
	if !ok || got.IntervalMinutes != 60 || got.PullTimeoutSeconds != 3 {
		t.Fatalf("migrated account %+v", got)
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
	acc, _, err := r.h.store.loadAccount(context.Background(), rootID)
	testassert.NoError(t, err)
	if acc.PullTimeoutSeconds != 10 {
		t.Fatalf("stored timeout %d", acc.PullTimeoutSeconds)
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
