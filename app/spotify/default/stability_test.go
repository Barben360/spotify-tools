package spotifydefault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barben360/spotify-tools/app/spotify"
)

// fakeSpotify serves the few Spotify endpoints the filter uses, for one
// target playlist and one show.
type fakeSpotify struct {
	t  *testing.T
	mu sync.Mutex
	// target playlist content, as episode IDs
	playlist []string
	// show episodes: ID → release date
	showEpisodes []string
	releaseDates map[string]string
	// failures to serve first, per "METHOD path"
	failures map[string][]func(w http.ResponseWriter, r *http.Request)
	// every request, as "METHOD path"
	calls []string
	// bodies of the playlist track writes
	writes []string
	// token endpoint
	validAccessToken string
	tokenHandler     func(w http.ResponseWriter, r *http.Request)
	// called when the playlist content is replaced (PUT)
	onReplace func()
}

func (f *fakeSpotify) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	key := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, key)
	if queue := f.failures[key]; len(queue) > 0 {
		fail := queue[0]
		f.failures[key] = queue[1:]
		f.mu.Unlock()
		fail(w, r)
		return
	}
	f.mu.Unlock()

	if r.URL.Path == "/api/token" {
		f.tokenHandler(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.validAccessToken {
		writeJSON(w, http.StatusUnauthorized, `{"error":{"status":401,"message":"The access token expired"}}`)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch key {
	case "GET /playlists/target":
		items := []string{}
		for _, id := range f.playlist {
			items = append(items, fmt.Sprintf(`{"added_at":"2026-01-01T00:00:00Z","track":%s}`, f.episodeJSON(id, true)))
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":"target","name":"Target","description":"Desc","tracks":{"items":[%s],"total":%d,"offset":0,"limit":%d,"next":null}}`,
			strings.Join(items, ","), len(items), max(len(items), 1)))
	case "GET /shows/show":
		items := []string{}
		for _, id := range f.showEpisodes {
			items = append(items, f.episodeJSON(id, false))
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":"show","name":"Show","description":"","episodes":{"items":[%s],"total":%d,"offset":0,"limit":50,"next":null}}`,
			strings.Join(items, ","), len(items)))
	case "POST /playlists/target/tracks", "PUT /playlists/target/tracks":
		var body struct {
			URIs []string `json:"uris"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("bad body: %v", err)
		}
		ids := []string{}
		for _, uri := range body.URIs {
			ids = append(ids, strings.TrimPrefix(uri, "spotify:episode:"))
		}
		f.writes = append(f.writes, r.Method+" "+strings.Join(ids, ","))
		if r.Method == http.MethodPut {
			f.playlist = ids
			if f.onReplace != nil {
				f.onReplace()
			}
		} else {
			f.playlist = append(f.playlist, ids...)
		}
		writeJSON(w, http.StatusCreated, `{"snapshot_id":"s"}`)
	case "PUT /playlists/target":
		w.WriteHeader(http.StatusOK)
	default:
		f.t.Errorf("unexpected request %s", key)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeSpotify) episodeJSON(id string, full bool) string {
	date := f.releaseDates[id]
	if date == "" {
		date = "2026-01-01"
	}
	typ := ""
	if full {
		typ = `"type":"episode",`
	}
	return fmt.Sprintf(`{%s"id":%q,"uri":"spotify:episode:%s","name":"INTÉGRALE %s","duration_ms":3600000,"release_date":%q}`, typ, id, id, id, date)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func status(code int, body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) { writeJSON(w, code, body) }
}

func closeConnection(w http.ResponseWriter, r *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

type testEnv struct {
	fake      *fakeSpotify
	s         *Spotify
	cacheFile string
	sleeps    []time.Duration
}

func newTestEnv(t *testing.T, accessToken, refreshToken string) *testEnv {
	t.Helper()
	fake := &fakeSpotify{
		t:                t,
		failures:         map[string][]func(http.ResponseWriter, *http.Request){},
		releaseDates:     map[string]string{},
		validAccessToken: "valid",
		tokenHandler:     status(http.StatusOK, `{"access_token":"valid","token_type":"Bearer","expires_in":3600}`),
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cacheFile := filepath.Join(t.TempDir(), "cache.json")
	writeCache(t, cacheFile, accessToken, refreshToken)
	env := &testEnv{fake: fake, cacheFile: cacheFile}
	env.s = newSpotify(context.Background(), "id", "secret", "http://127.0.0.1:8080", 8080, cacheFile,
		endpoints{api: srv.URL, token: srv.URL + "/api/token"})
	env.s.sleep = func(ctx context.Context, d time.Duration) error {
		env.sleeps = append(env.sleeps, d)
		return ctx.Err()
	}
	return env
}

func writeCache(t *testing.T, path, accessToken, refreshToken string) {
	t.Helper()
	data, _ := json.Marshal(spotifyConfig{Auth: authConfig{AccessToken: accessToken, RefreshToken: refreshToken}})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *testEnv) count(call string) int {
	e.fake.mu.Lock()
	defer e.fake.mu.Unlock()
	n := 0
	for _, c := range e.fake.calls {
		if c == call {
			n++
		}
	}
	return n
}

func showFilter() *spotify.PlaylistFilterConfig {
	return &spotify.PlaylistFilterConfig{
		TargetPlaylistID: "target",
		OrderBy:          spotify.PlaylistOrderReleaseDate,
		Sources: []*spotify.PlaylistFilterSource{{
			ShowID:  "show",
			Filters: &spotify.PlaylistFilters{ItemNameRegexp: "INTÉGRALE"},
		}},
	}
}

func TestTransientErrorsAreRetried(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.showEpisodes = []string{"e1"}
	env.fake.failures["GET /playlists/target"] = []func(http.ResponseWriter, *http.Request){
		status(http.StatusServiceUnavailable, ""),
		status(http.StatusBadGateway, "<html>bad gateway</html>"),
	}
	env.fake.failures["GET /shows/show"] = []func(http.ResponseWriter, *http.Request){
		closeConnection,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			writeJSON(w, http.StatusTooManyRequests, `{"error":{"status":429,"message":"API rate limit exceeded"}}`)
		},
	}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if got := env.count("GET /playlists/target"); got != 3 {
		t.Errorf("GET playlist attempts = %d, want 3", got)
	}
	if got := env.count("GET /shows/show"); got != 3 {
		t.Errorf("GET show attempts = %d, want 3", got)
	}
	if !slices.Contains(env.sleeps, 7*time.Second) {
		t.Errorf("sleeps = %v, want the 7s Retry-After among them", env.sleeps)
	}
	if !slices.Equal(env.fake.writes, []string{"POST e1"}) {
		t.Errorf("writes = %v, want one append of e1", env.fake.writes)
	}
}

func TestRetriesGiveUpWithANamedError(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	for range 10 {
		env.fake.failures["GET /playlists/target"] = append(env.fake.failures["GET /playlists/target"],
			status(http.StatusServiceUnavailable, ""))
	}

	err := env.s.UpdatePlaylistFilter(context.Background(), showFilter())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want an APIError with status 503", err)
	}
	if !strings.Contains(err.Error(), "get playlist target") {
		t.Errorf("err = %q, want it to name the operation", err)
	}
	if got := env.count("GET /playlists/target"); got != defaultRetryPolicy.maxAttempts {
		t.Errorf("attempts = %d, want %d", got, defaultRetryPolicy.maxAttempts)
	}
}

func TestClientErrorIsNotRetried(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.failures["GET /playlists/target"] = []func(http.ResponseWriter, *http.Request){
		status(http.StatusNotFound, `{"error":{"status":404,"message":"Resource not found"}}`),
	}

	err := env.s.UpdatePlaylistFilter(context.Background(), showFilter())
	if err == nil || !strings.Contains(err.Error(), "get playlist target: 404 Not Found: Resource not found") {
		t.Fatalf("err = %v, want the operation, status and Spotify message", err)
	}
	if got := env.count("GET /playlists/target"); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
	if len(env.sleeps) != 0 {
		t.Errorf("slept %v, want no retry", env.sleeps)
	}
}

func TestLongRetryAfterIsNotWaited(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.failures["GET /playlists/target"] = []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "86400")
			writeJSON(w, http.StatusTooManyRequests, "")
		},
	}
	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err == nil {
		t.Fatal("want an error")
	}
	if got := env.count("GET /playlists/target"); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

func TestRefreshPersistsRotatedRefreshToken(t *testing.T) {
	env := newTestEnv(t, "expired", "r1")
	env.fake.showEpisodes = []string{"e1"}
	// A cache written by an older version, readable by all.
	if err := os.Chmod(env.cacheFile, 0o644); err != nil {
		t.Fatal(err)
	}
	var gotRefreshToken string
	env.fake.tokenHandler = func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotRefreshToken = r.PostForm.Get("refresh_token")
		writeJSON(w, http.StatusOK, `{"access_token":"valid","refresh_token":"r2","expires_in":3600}`)
	}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if gotRefreshToken != "r1" {
		t.Errorf("refreshed with %q, want r1", gotRefreshToken)
	}
	if got := env.count("POST /api/token"); got != 1 {
		t.Errorf("token refreshes = %d, want 1", got)
	}
	info, err := os.Stat(env.cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %v, want 0600", info.Mode().Perm())
	}
	// A restart reads the rotated token, and the fresh access token works
	// without another refresh.
	restarted := newSpotify(context.Background(), "id", "secret", "http://127.0.0.1:8080", 8080, env.cacheFile, endpoints{})
	if restarted.refreshToken != "r2" || restarted.accessToken != "valid" {
		t.Errorf("after restart: refresh=%q access=%q, want r2 and valid", restarted.refreshToken, restarted.accessToken)
	}
	entries, _ := os.ReadDir(filepath.Dir(env.cacheFile))
	if len(entries) != 1 {
		t.Errorf("cache dir holds %d files, want only the cache (no temp file left)", len(entries))
	}
}

func TestRevokedRefreshTokenIsFatal(t *testing.T) {
	env := newTestEnv(t, "expired", "revoked")
	env.fake.tokenHandler = status(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Refresh token revoked"}`)

	err := env.s.UpdatePlaylistFilter(context.Background(), showFilter())
	if !spotify.IsFatal(err) || !errors.Is(err, spotify.ErrReauthRequired) {
		t.Fatalf("err = %v, want ErrReauthRequired", err)
	}
	if got := env.count("POST /api/token"); got != 1 {
		t.Errorf("token attempts = %d, want 1 (not retried)", got)
	}
}

func TestMissingRefreshTokenIsFatal(t *testing.T) {
	env := newTestEnv(t, "", "")
	err := env.s.UpdatePlaylistFilter(context.Background(), showFilter())
	if !errors.Is(err, spotify.ErrReauthRequired) {
		t.Fatalf("err = %v, want ErrReauthRequired", err)
	}
}

func TestPlaylistInOrderIsNotRewritten(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.releaseDates = map[string]string{"e1": "2026-01-01", "e2": "2026-01-02", "e3": "2026-01-03"}
	env.fake.playlist = []string{"e1", "e2"}
	env.fake.showEpisodes = []string{"e3", "e2", "e1"}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.writes, []string{"POST e3"}) {
		t.Errorf("writes = %v, want only the append of e3", env.fake.writes)
	}
}

func TestPlaylistOutOfOrderOrDuplicatedIsRewritten(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.releaseDates = map[string]string{"e1": "2026-01-01", "e2": "2026-01-02"}
	env.fake.playlist = []string{"e2", "e1", "e1"}
	env.fake.showEpisodes = []string{"e1", "e2"}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.writes, []string{"PUT e1,e2"}) {
		t.Errorf("writes = %v, want one rewrite to e1,e2", env.fake.writes)
	}
}

func TestEqualDatesKeepTheirOrder(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	// Same release date: the current order is already sorted.
	for i := range 60 {
		id := fmt.Sprintf("e%02d", (i*37)%60)
		env.fake.playlist = append(env.fake.playlist, id)
		env.fake.showEpisodes = append(env.fake.showEpisodes, id)
	}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if len(env.fake.writes) != 0 {
		t.Errorf("writes = %v, want none", env.fake.writes)
	}
}

func TestRewriteFinishesWhenCancelled(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	// 150 episodes in reverse order: the rewrite is a PUT of 100 then a
	// POST of 50, and the context is cancelled right after the PUT.
	for i := 150; i > 0; i-- {
		id := fmt.Sprintf("e%03d", i)
		env.fake.playlist = append(env.fake.playlist, id)
		env.fake.releaseDates[id] = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
	}
	ctx, cancel := context.WithCancel(context.Background())
	env.fake.onReplace = cancel

	_ = env.s.UpdatePlaylistFilter(ctx, &spotify.PlaylistFilterConfig{
		TargetPlaylistID: "target",
		OrderBy:          spotify.PlaylistOrderReleaseDate,
		Sources:          []*spotify.PlaylistFilterSource{{ShowID: "show", Filters: &spotify.PlaylistFilters{}}},
	})
	if ctx.Err() == nil {
		t.Fatal("the context was not cancelled during the rewrite: the test does not test anything")
	}
	if len(env.fake.playlist) != 150 || env.fake.playlist[0] != "e001" || env.fake.playlist[149] != "e150" {
		t.Errorf("playlist has %d items (first %s), want all 150 in order", len(env.fake.playlist), env.fake.playlist[0])
	}
}

func TestSameItemFromTwoSourcesIsAddedOnce(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.showEpisodes = []string{"e1"}
	cfg := showFilter()
	cfg.Sources = append(cfg.Sources, cfg.Sources[0])

	if err := env.s.UpdatePlaylistFilter(context.Background(), cfg); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.writes, []string{"POST e1"}) {
		t.Errorf("writes = %v, want one append of e1", env.fake.writes)
	}
}

func TestSortKeepsTheOrderOfEqualDates(t *testing.T) {
	items := []*spotify.Item{}
	for i := range 200 {
		items = append(items, &spotify.Item{
			URI:             fmt.Sprintf("%03d", i),
			ReleaseDateTime: time.Date(2026, 1, 1+(i*7)%5, 0, 0, 0, 0, time.UTC),
		})
	}
	sortItems(items, spotify.PlaylistOrderReleaseDate)
	for i := 1; i < len(items); i++ {
		prev, cur := items[i-1], items[i]
		if prev.ReleaseDateTime.After(cur.ReleaseDateTime) {
			t.Fatalf("not sorted at %d", i)
		}
		if prev.ReleaseDateTime.Equal(cur.ReleaseDateTime) && prev.URI > cur.URI {
			t.Fatalf("items %s and %s with the same date swapped", prev.URI, cur.URI)
		}
	}
}
