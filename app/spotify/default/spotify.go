package spotifydefault

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Barben360/spotify-tools/app/services/logger"
	"github.com/Barben360/spotify-tools/app/spotify"
	spotifyclient "github.com/Barben360/spotify-tools/app/spotify/default/spotifyclient"
	"github.com/Barben360/spotify-tools/app/utils"
	"go.uber.org/zap"
)

//go:generate rm -rf spotifyclient
//go:generate openapi-generator-cli generate -g go --additional-properties=packageName=spotifyclient,isGoSubmodule=true,structPrefix=true -o spotifyclient -i assets/spotify-open-api.yml --git-repo-id=spotify-tools/app/default --git-user-id Barben360
//go:generate rm -rf openapitools.json spotifyclient/go.mod spotifyclient/go.sum spotifyclient/git_push.sh spotifyclient/.openapi-generator/VERSION spotifyclient/test
//go:generate git apply --whitespace=nowarn assets/patches/0001-Make-oneof-less-strict.patch

type Spotify struct {
	// authLock guards accessToken and refreshToken.
	authLock               sync.Mutex
	accessToken            string
	refreshToken           string
	spotifyAppClientID     string
	spotifyAppClientSecret string
	authHeader             string
	redirectURI            string
	publicAPIEndpoint      string
	serverListenPort       uint16
	configCacheFilePath    string
	tokenURL               string
	httpAuthClient         *http.Client
	httpOpenAPIClient      *spotifyclient.APIClient
	retry                  retryPolicy
	sleep                  func(ctx context.Context, d time.Duration) error
}

type spotifyConfig struct {
	Auth authConfig `json:"auth,omitempty"`
}

type authConfig struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

// DefaultConfigCacheFilePath is the default path where auth tokens are cached on disk.
var DefaultConfigCacheFilePath = filepath.Join(os.TempDir(), ".spotify-tools-cache.json")

// httpTimeout bounds one attempt of an HTTP call; retries come on top.
const httpTimeout = 15 * time.Second

type endpoints struct {
	api   string
	token string
}

var spotifyEndpoints = endpoints{
	api:   "https://api.spotify.com/v1",
	token: "https://accounts.spotify.com/api/token",
}

func New(
	ctx context.Context,
	spotifyAppClientID string,
	spotifyAppClientSecret string,
	publicAPIEndpoint string,
	serverListenPort uint16,
	configCacheFilePath string,
) spotify.Spotifier {
	return newSpotify(ctx, spotifyAppClientID, spotifyAppClientSecret, publicAPIEndpoint, serverListenPort, configCacheFilePath, spotifyEndpoints)
}

func newSpotify(
	ctx context.Context,
	spotifyAppClientID string,
	spotifyAppClientSecret string,
	publicAPIEndpoint string,
	serverListenPort uint16,
	configCacheFilePath string,
	ep endpoints,
) *Spotify {
	ret := &Spotify{
		spotifyAppClientID:     spotifyAppClientID,
		spotifyAppClientSecret: spotifyAppClientSecret,
		authHeader: "Basic " + base64.StdEncoding.EncodeToString(
			[]byte(
				fmt.Sprintf("%s:%s",
					spotifyAppClientID,
					spotifyAppClientSecret,
				),
			),
		),
		redirectURI:       strings.TrimSuffix(publicAPIEndpoint, "/") + "/authorize",
		publicAPIEndpoint: publicAPIEndpoint,
		serverListenPort:  serverListenPort,
		httpAuthClient: &http.Client{
			Timeout: httpTimeout,
			Transport: utils.NewTransport(ctx,
				utils.WithLog(logger.FromContext(ctx), zap.DebugLevel)),
		},
		configCacheFilePath: configCacheFilePath,
		tokenURL:            ep.token,
		retry:               defaultRetryPolicy,
		sleep:               sleepContext,
	}

	spotifyClientConfig := spotifyclient.NewConfiguration()
	spotifyClientConfig.Servers = spotifyclient.ServerConfigurations{{URL: ep.api}}
	spotifyClientConfig.HTTPClient = &http.Client{
		Timeout: httpTimeout,
		Transport: utils.NewTransport(ctx,
			utils.WithLog(logger.FromContext(ctx), zap.DebugLevel),
			utils.WithReqTransformer(func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+ret.getAccessToken())
			}),
		),
	}
	ret.httpOpenAPIClient = spotifyclient.NewAPIClient(spotifyClientConfig)

	// Attempting to get the access and refresh tokens from disk
	if f, err := os.Open(ret.configCacheFilePath); err != nil {
		logger.FromContext(ctx).Info("No cache config file detected", zap.String("path", ret.configCacheFilePath))
	} else {
		defer f.Close()
		var config spotifyConfig
		if err := json.NewDecoder(f).Decode(&config); err != nil {
			logger.FromContext(ctx).Warn("Error while decoding cache config file, it might be outdated", zap.Error(err))
		} else {
			ret.accessToken = config.Auth.AccessToken
			ret.refreshToken = config.Auth.RefreshToken
		}
	}
	return ret
}

func (s *Spotify) getAccessToken() string {
	s.authLock.Lock()
	defer s.authLock.Unlock()
	return s.accessToken
}

// saveTokensLocked writes the tokens to the cache file, so that a restart
// keeps the session (Spotify may rotate the refresh token on refresh).
// Failing to write only loses that, so it is logged, not returned.
// The caller holds authLock.
func (s *Spotify) saveTokensLocked(ctx context.Context) {
	data, err := json.Marshal(spotifyConfig{
		Auth: authConfig{
			AccessToken:  s.accessToken,
			RefreshToken: s.refreshToken,
		},
	})
	if err == nil {
		err = writeFileAtomic(s.configCacheFilePath, data, 0o600)
	}
	if err != nil {
		logger.FromContext(ctx).Error("could not write the token cache file: a restart will need the current refresh token to still be valid",
			zap.String("path", s.configCacheFilePath), zap.Error(err))
	}
}

// renameFile is os.Rename, replaceable by tests.
var renameFile = os.Rename

// writeFileAtomic replaces path with data: a crash leaves either the old or
// the new file, never a truncated one. When path cannot be replaced by a
// rename (a single file bind-mounted in a container: EBUSY), it is
// rewritten in place instead.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return writeFileInPlace(path, data, perm)
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()
	if err = tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = renameFile(tmp.Name(), path); err != nil {
		return writeFileInPlace(path, data, perm)
	}
	return nil
}

func writeFileInPlace(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
