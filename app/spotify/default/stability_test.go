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
	"syscall"
	"testing"
	"time"

	"github.com/Barben360/spotify-tools/app/spotify"
)

// fakeSpotify serves the few Spotify endpoints the filter uses, for one
// target playlist and one show.
type fakeSpotify struct {
	t  *testing.T
	mu sync.Mutex
	// target playlist content, as episode IDs; "" is an unavailable entry
	// (Spotify sends "track": null)
	playlist []string
	// page size of the target playlist (default: everything in one page)
	pageSize int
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
	// called after each move
	onMove func()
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
	case "GET /playlists/target", "GET /playlists/target/tracks":
		offset, limit := 0, f.pageSize
		if limit == 0 {
			limit = max(len(f.playlist), 1)
		}
		if key == "GET /playlists/target/tracks" {
			fmt.Sscan(r.URL.Query().Get("offset"), &offset)
			fmt.Sscan(r.URL.Query().Get("limit"), &limit)
		}
		end := min(offset+limit, len(f.playlist))
		items := []string{}
		for _, id := range f.playlist[offset:end] {
			track := "null"
			if id != "" {
				track = f.episodeJSON(id, true)
				// Like Spotify: without it, an episode comes in the shape
				// of a track, which has no release date of its own.
				if !strings.Contains(r.URL.Query().Get("additional_types"), "episode") {
					track = strings.Replace(track, `"release_date"`, `"track_release_date"`, 1)
				}
			}
			items = append(items, fmt.Sprintf(`{"added_at":"2026-01-01T00:00:00Z","track":%s}`, track))
		}
		next := "null"
		if end < len(f.playlist) {
			next = `"https://api.spotify.com/v1/playlists/target/tracks?offset=next"`
		}
		page := fmt.Sprintf(`{"items":[%s],"total":%d,"offset":%d,"limit":%d,"next":%s}`, strings.Join(items, ","), len(f.playlist), offset, limit, next)
		if key == "GET /playlists/target" {
			page = fmt.Sprintf(`{"id":"target","name":"Target","description":"Desc","tracks":%s}`, page)
		}
		writeJSON(w, http.StatusOK, page)
	case "GET /shows/show":
		items := []string{}
		for _, id := range f.showEpisodes {
			items = append(items, f.episodeJSON(id, false))
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":"show","name":"Show","description":"","episodes":{"items":[%s],"total":%d,"offset":0,"limit":50,"next":null}}`,
			strings.Join(items, ","), len(items)))
	case "POST /playlists/target/tracks", "PUT /playlists/target/tracks", "DELETE /playlists/target/tracks":
		var body struct {
			URIs         []string `json:"uris"`
			RangeStart   *int     `json:"range_start"`
			InsertBefore *int     `json:"insert_before"`
			RangeLength  *int     `json:"range_length"`
			Tracks       []struct {
				URI string `json:"uri"`
			} `json:"tracks"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("bad body: %v", err)
		}
		ids := func(uris []string) []string {
			ret := []string{}
			for _, uri := range uris {
				ret = append(ret, strings.TrimPrefix(uri, "spotify:episode:"))
			}
			return ret
		}
		switch {
		case r.Method == http.MethodPost:
			added := ids(body.URIs)
			f.writes = append(f.writes, "POST "+strings.Join(added, ","))
			f.playlist = append(f.playlist, added...)
		case r.Method == http.MethodDelete:
			uris := []string{}
			for _, t := range body.Tracks {
				uris = append(uris, t.URI)
			}
			removed := ids(uris)
			f.writes = append(f.writes, "DELETE "+strings.Join(removed, ","))
			f.playlist = slices.DeleteFunc(f.playlist, func(id string) bool { return slices.Contains(removed, id) })
		case body.RangeStart != nil:
			from, to := *body.RangeStart, *body.InsertBefore
			if body.RangeLength != nil && *body.RangeLength != 1 {
				f.t.Errorf("range_length %d, want 1", *body.RangeLength)
			}
			f.writes = append(f.writes, fmt.Sprintf("MOVE %d->%d", from, to))
			moved := f.playlist[from]
			f.playlist = slices.Delete(f.playlist, from, from+1)
			if to > from {
				to--
			}
			f.playlist = slices.Insert(f.playlist, to, moved)
			if f.onMove != nil {
				f.onMove()
			}
		default:
			f.writes = append(f.writes, "PUT "+strings.Join(ids(body.URIs), ","))
			f.playlist = ids(body.URIs)
		}
		writeJSON(w, http.StatusOK, `{"snapshot_id":"s"}`)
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

// truncatedBody sends the headers and part of the body, then closes the
// connection: reading the body fails (unexpected EOF). Go's transport does
// not retry that by itself, unlike a connection closed before any answer.
func truncatedBody(w http.ResponseWriter, r *http.Request) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"id\":")
	_ = buf.Flush()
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
		truncatedBody,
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

func TestOutOfOrderAndDuplicatedPlaylistIsFixedWithoutReplacing(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.releaseDates = map[string]string{"e1": "2026-01-01", "e2": "2026-01-02"}
	env.fake.playlist = []string{"e2", "e1", "e1"}
	env.fake.showEpisodes = []string{"e1", "e2"}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.playlist, []string{"e1", "e2"}) {
		t.Errorf("playlist = %v, want [e1 e2]", env.fake.playlist)
	}
	if !slices.Equal(env.fake.writes, []string{"DELETE e1", "POST e1", "MOVE 1->0"}) {
		t.Errorf("writes = %v, want the duplicate removed, added back once, then one move", env.fake.writes)
	}
}

func TestOlderEpisodeIsSortedAmongThePlaylistOnes(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.releaseDates = map[string]string{"e1": "2026-01-01", "e2": "2026-01-02", "e3": "2026-01-03"}
	env.fake.playlist = []string{"e2", "e3"}
	env.fake.pageSize = 1 // e3 comes from the second page
	env.fake.showEpisodes = []string{"e3", "e2", "e1"}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.playlist, []string{"e1", "e2", "e3"}) {
		t.Errorf("playlist = %v, want [e1 e2 e3]", env.fake.playlist)
	}
}

func TestDescendingOrderPutsNewestFirst(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		orderBy                      spotify.PlaylistOrder
		playlist, show, want, writes []string
	}{
		{"release date", spotify.PlaylistOrderReleaseDate,
			[]string{"e1", "", "e3"}, []string{"e4", "e3", "e2", "e1"}, []string{"e4", "e3", "e2", "e1", ""}, nil},
		{"already in order", spotify.PlaylistOrderReleaseDate,
			[]string{"e3", "e2", "e1"}, []string{"e3", "e2", "e1"}, []string{"e3", "e2", "e1"}, []string{}},
		{"same date keeps its order", spotify.PlaylistOrderReleaseDate,
			[]string{"s1", "s2"}, []string{"s2", "s1"}, []string{"s1", "s2"}, []string{}},
		// e1 is the oldest release but the latest addition.
		{"added at", spotify.PlaylistOrderAddedAt,
			[]string{"e2", "e3"}, []string{"e3", "e2", "e1"}, []string{"e1", "e2", "e3"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, "valid", "refresh")
			env.fake.releaseDates = map[string]string{"e1": "2026-01-01", "e2": "2026-01-02", "e3": "2026-01-03", "e4": "2026-01-04",
				"s1": "2026-02-01", "s2": "2026-02-01"}
			env.fake.playlist = tc.playlist
			env.fake.showEpisodes = tc.show
			cfg := showFilter()
			cfg.OrderBy = tc.orderBy
			cfg.OrderDirection = spotify.PlaylistOrderDescending

			if err := env.s.UpdatePlaylistFilter(context.Background(), cfg); err != nil {
				t.Fatalf("UpdatePlaylistFilter: %v", err)
			}
			if !slices.Equal(env.fake.playlist, tc.want) {
				t.Errorf("playlist = %q, want %q", env.fake.playlist, tc.want)
			}
			if tc.writes != nil && !slices.Equal(env.fake.writes, tc.writes) {
				t.Errorf("writes = %v, want %v", env.fake.writes, tc.writes)
			}
		})
	}
}

func TestUnavailableEntriesCountInPositions(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.releaseDates = map[string]string{"e1": "2026-01-01", "e2": "2026-01-02"}
	env.fake.playlist = []string{"e2", "", "e1"}
	env.fake.showEpisodes = []string{"e1", "e2"}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.playlist, []string{"e1", "e2", ""}) {
		t.Errorf("playlist = %q, want e1, e2, then the unavailable entry", env.fake.playlist)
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

// reversedPlaylist fills the target with n episodes, newest first.
func reversedPlaylist(env *testEnv, n int) {
	for i := n; i > 0; i-- {
		id := fmt.Sprintf("e%03d", i)
		env.fake.playlist = append(env.fake.playlist, id)
		env.fake.releaseDates[id] = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
	}
}

func noSourceFilter() *spotify.PlaylistFilterConfig {
	return &spotify.PlaylistFilterConfig{
		TargetPlaylistID: "target",
		OrderBy:          spotify.PlaylistOrderReleaseDate,
		Sources:          []*spotify.PlaylistFilterSource{{ShowID: "show", Filters: &spotify.PlaylistFilters{}}},
	}
}

func TestReorderSortsLargePlaylistWithoutReplacing(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	reversedPlaylist(env, 150)
	env.fake.pageSize = 100

	if err := env.s.UpdatePlaylistFilter(context.Background(), noSourceFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if got := env.count("GET /playlists/target/tracks"); got != 1 {
		t.Errorf("second page fetched %d times, want 1", got)
	}
	if len(env.fake.playlist) != 150 || env.fake.playlist[0] != "e001" || env.fake.playlist[149] != "e150" {
		t.Errorf("playlist has %d items (first %s, last %s), want e001..e150", len(env.fake.playlist), env.fake.playlist[0], env.fake.playlist[len(env.fake.playlist)-1])
	}
	for _, w := range env.fake.writes {
		if !strings.HasPrefix(w, "MOVE ") {
			t.Fatalf("write %q: want only moves", w)
		}
	}
}

func TestInterruptedReorderLosesNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt func(env *testEnv, cancel context.CancelFunc)
	}{
		{"failed move", func(env *testEnv, cancel context.CancelFunc) {
			moves := 0
			env.fake.onMove = func() {
				moves++
				if moves == 3 {
					for range 10 {
						env.fake.failures["PUT /playlists/target/tracks"] = append(env.fake.failures["PUT /playlists/target/tracks"],
							status(http.StatusServiceUnavailable, ""))
					}
				}
			}
		}},
		{"cancelled", func(env *testEnv, cancel context.CancelFunc) {
			moves := 0
			env.fake.onMove = func() {
				moves++
				if moves == 3 {
					cancel()
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, "valid", "refresh")
			reversedPlaylist(env, 150)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.interrupt(env, cancel)

			if err := env.s.UpdatePlaylistFilter(ctx, noSourceFilter()); err == nil {
				t.Fatal("want an error from the interrupted reorder")
			}
			got := slices.Clone(env.fake.playlist)
			slices.Sort(got)
			if len(got) != 150 || got[0] != "e001" || got[149] != "e150" || len(slices.Compact(got)) != 150 {
				t.Errorf("playlist has %d distinct items, want all 150", len(slices.Compact(got)))
			}
		})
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
	sortItems(items, spotify.PlaylistOrderReleaseDate, spotify.PlaylistOrderAscending)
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

func TestAppendIsNotRetriedAfterAmbiguousFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(http.ResponseWriter, *http.Request)
	}{
		{"503", status(http.StatusServiceUnavailable, "")},
		{"connection reset", closeConnection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, "valid", "refresh")
			env.fake.showEpisodes = []string{"e1"}
			env.fake.failures["POST /playlists/target/tracks"] = []func(http.ResponseWriter, *http.Request){tc.fail}

			if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err == nil {
				t.Fatal("want an error")
			}
			if got := env.count("POST /playlists/target/tracks"); got != 1 {
				t.Errorf("append attempts = %d, want 1 (a retry could add the items twice)", got)
			}
		})
	}
}

func TestAppendIsRetriedOn429(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.fake.showEpisodes = []string{"e1"}
	env.fake.failures["POST /playlists/target/tracks"] = []func(http.ResponseWriter, *http.Request){
		status(http.StatusTooManyRequests, ""),
	}
	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.playlist, []string{"e1"}) {
		t.Errorf("playlist = %v, want [e1]", env.fake.playlist)
	}
}

func TestAddedAtOrderKeepsNewItemsLast(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	// e2 was released before e1 was added, but Spotify dates it now.
	env.fake.releaseDates = map[string]string{"e1": "2025-12-01", "e2": "2025-06-01"}
	env.fake.playlist = []string{"e1"}
	env.fake.showEpisodes = []string{"e1", "e2"}
	cfg := showFilter()
	cfg.OrderBy = spotify.PlaylistOrderAddedAt

	if err := env.s.UpdatePlaylistFilter(context.Background(), cfg); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if !slices.Equal(env.fake.writes, []string{"POST e2"}) {
		t.Errorf("writes = %v, want only the append of e2", env.fake.writes)
	}
}

func TestInvalidClientIsFatal(t *testing.T) {
	env := newTestEnv(t, "expired", "r1")
	env.fake.tokenHandler = status(http.StatusBadRequest, `{"error":"invalid_client","error_description":"Invalid client secret"}`)

	err := env.s.UpdatePlaylistFilter(context.Background(), showFilter())
	if !errors.Is(err, spotify.ErrInvalidClientCredentials) || !spotify.IsFatal(err) {
		t.Fatalf("err = %v, want ErrInvalidClientCredentials", err)
	}
}

func TestTokenEndpointOutageIsRetried(t *testing.T) {
	env := newTestEnv(t, "expired", "r1")
	env.fake.showEpisodes = []string{"e1"}
	env.fake.failures["POST /api/token"] = []func(http.ResponseWriter, *http.Request){
		status(http.StatusBadGateway, ""), closeConnection,
	}

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	if got := env.count("POST /api/token"); got != 3 {
		t.Errorf("token attempts = %d, want 3", got)
	}
}

func TestBackoffStopsOnCancel(t *testing.T) {
	env := newTestEnv(t, "valid", "refresh")
	env.s.sleep = sleepContext
	env.s.retry.baseDelay = time.Hour
	env.s.retry.maxDelay = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env.fake.failures["GET /playlists/target"] = []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) {
			go func() { time.Sleep(50 * time.Millisecond); cancel() }()
			writeJSON(w, http.StatusServiceUnavailable, "")
		},
	}

	start := time.Now()
	if err := env.s.UpdatePlaylistFilter(ctx, showFilter()); err == nil {
		t.Fatal("want an error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %s, want the backoff to stop on cancel", elapsed)
	}
}

func TestTokenSavedWhenRenameFails(t *testing.T) {
	// A single file bind-mounted in a container cannot be replaced by a
	// rename (EBUSY): the cache is then rewritten in place.
	renameFile = func(string, string) error { return syscall.EBUSY }
	t.Cleanup(func() { renameFile = os.Rename })
	env := newTestEnv(t, "expired", "r1")
	env.fake.showEpisodes = []string{"e1"}
	if err := os.Chmod(env.cacheFile, 0o644); err != nil {
		t.Fatal(err)
	}
	env.fake.tokenHandler = status(http.StatusOK, `{"access_token":"valid","refresh_token":"r2"}`)

	if err := env.s.UpdatePlaylistFilter(context.Background(), showFilter()); err != nil {
		t.Fatalf("UpdatePlaylistFilter: %v", err)
	}
	restarted := newSpotify(context.Background(), "id", "secret", "http://127.0.0.1:8080", 8080, env.cacheFile, endpoints{})
	if restarted.refreshToken != "r2" {
		t.Errorf("after restart: refresh=%q, want r2", restarted.refreshToken)
	}
	if info, _ := os.Stat(env.cacheFile); info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %v, want 0600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(env.cacheFile))
	if len(entries) != 1 {
		t.Errorf("cache dir holds %d files, want no temp file left", len(entries))
	}
}
