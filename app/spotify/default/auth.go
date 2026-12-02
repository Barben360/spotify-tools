package spotifydefault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Barben360/spotify-tools/app/services/logger"
	"github.com/Barben360/spotify-tools/app/spotify"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"go.uber.org/zap"
)

// Login forces a new OAuth authorization flow, clearing any existing tokens first.
func (s *Spotify) Login(ctx context.Context) error {
	s.Logout(ctx)
	s.authLock.Lock()
	defer s.authLock.Unlock()
	code, err := s.requestAuthorizationCode(ctx)
	if err != nil {
		return err
	}
	logger.FromContext(ctx).Debug("got authorization code, requesting token")
	if err := s.requestToken(ctx, code); err != nil {
		return err
	}
	s.saveTokensLocked(ctx)
	return nil
}

// Logout removes all tokens from memory and the cache file.
// It never fails, even if the user is not logged in.
func (s *Spotify) Logout(ctx context.Context) {
	logger.FromContext(ctx).Info("logging out: removing user tokens and config cache file")
	s.authLock.Lock()
	s.accessToken = ""
	s.refreshToken = ""
	s.authLock.Unlock()
	err := os.Remove(s.configCacheFilePath)
	if err != nil && !os.IsNotExist(err) {
		logger.FromContext(ctx).Error("could not remove config cache file, skipping", zap.Error(err))
	}
	logger.FromContext(ctx).Info("logged out successfully")
}

// AuthStatus checks if the user has a refresh token and whether it is still valid.
// Returns (loggedIn bool, err error):
//   - loggedIn=false, err=nil: not logged in (no refresh token present)
//   - loggedIn=true, err=nil: logged in and refresh token is valid
//   - loggedIn=true, err!=nil: tokens present but refresh failed
func (s *Spotify) AuthStatus(ctx context.Context) (bool, error) {
	s.authLock.Lock()
	defer s.authLock.Unlock()
	if s.refreshToken == "" {
		return false, nil
	}
	err := s.requestTokenRefresh(ctx)
	if err != nil {
		return true, err
	}
	return true, nil
}

// refreshAccessToken gets a new access token with the refresh token.
func (s *Spotify) refreshAccessToken(ctx context.Context) error {
	s.authLock.Lock()
	defer s.authLock.Unlock()
	if s.refreshToken == "" {
		return spotify.ErrReauthRequired
	}
	return s.requestTokenRefresh(ctx)
}

func (s *Spotify) requestAuthorizationCode(ctx context.Context) (string, error) {
	state := uuid.New().String()

	url := fmt.Sprintf("https://accounts.spotify.com/authorize?response_type=code&client_id=%s&scope=%s&redirect_uri=%s&state=%s",
		url.PathEscape(s.spotifyAppClientID),
		url.PathEscape(strings.Join([]string{
			"playlist-read-private",
			"playlist-read-collaborative",
			"playlist-modify-private",
			"playlist-modify-public",
		}, " ")),
		url.PathEscape(s.redirectURI),
		url.PathEscape(state),
	)

	timeout := 1 * time.Minute
	logger.FromContext(ctx).Info("Please open this URL in a web browser to authorize the app to access your Spotify account", zap.String("url", url))

	ctxAuth, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Start a web server to listen for the callback
	var code string
	var errReturn string
	errChan := make(chan error, 1)

	e := echo.New()
	e.HideBanner = true
	e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
		AllowOrigins: []string{s.publicAPIEndpoint},
		AllowHeaders: []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept},
	}))
	e.GET("/authorize", func(c echo.Context) error {
		// Reading query parameters "code" and "state"
		code = c.QueryParam("code")
		errReturn = c.QueryParam("error")
		receivedState := c.QueryParam("state")
		if errReturn != "" {
			defer func() {
				errChan <- fmt.Errorf("authorization failed with error: %q", errReturn)
			}()
			return c.String(http.StatusOK, fmt.Sprintf("Authorization failed: error received from Spotify: %q. Please retry", errReturn))
		}
		if receivedState != state {
			defer func() {
				errChan <- errors.New("invalid state received")
			}()
			return c.String(http.StatusOK, "Authorization failed: inconsistent state received. Please retry")
		}
		defer func() {
			errChan <- nil
		}()
		return c.String(http.StatusOK, "Authorization successful! You may close this window now.")
	})

	serverErrChan := make(chan error, 1)
	go func() {
		logger.FromContext(ctx).Info("starting authentication server")
		serverErrChan <- e.Start(fmt.Sprintf(":%d", s.serverListenPort))
		logger.FromContext(ctx).Info("authentication server stopped")
	}()

	stopServer := func(ctx context.Context) error {
		// Stopping server
		logger.FromContext(ctx).Info("stopping authentication server")
		err := e.Shutdown(ctx)
		if err != nil {
			return fmt.Errorf("error while shutting down server: %w", err)
		}
		err = <-serverErrChan
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("error while shutting down server: %w", err)
		}
		return nil
	}

	select {
	case err := <-errChan:
		logger.FromContext(ctx).Debug("authorization flow finished")
		ctx, cancel := context.WithTimeout(logger.FromContext(ctx).ToContext(context.Background()), 5*time.Second)
		defer cancel()
		errStopServer := stopServer(ctx)
		if errStopServer != nil {
			if err != nil {
				return "", errors.Join(err, errStopServer)
			}
			return "", errStopServer
		}
		if err != nil {
			return "", err
		}
		if code == "" {
			return "", errors.New("no authorization code received")
		}
		return code, nil
	case err := <-serverErrChan:
		logger.FromContext(ctx).Debug("authorization flow finished (could not start server)")
		return "", fmt.Errorf("could not start server: %w", err)
	case <-ctxAuth.Done():
		logger.FromContext(ctx).Debug("authorization flow finished (timeout or cancel)")
		ctx, cancel := context.WithTimeout(logger.FromContext(ctx).ToContext(context.Background()), 5*time.Second)
		defer cancel()
		err := stopServer(ctx)
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("error while waiting for authorization code: %w", ctxAuth.Err())
	}
}

type spotifyRequestTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

// requestToken exchanges an authorization code for tokens. The caller holds authLock.
func (s *Spotify) requestToken(ctx context.Context, authorizationCode string) error {
	logger.FromContext(ctx).Info("requesting access and refresh tokens")
	data := url.Values{}
	data.Set("grant_type", "authorization_code")
	data.Set("code", authorizationCode)
	data.Set("redirect_uri", s.redirectURI)
	tokenResponse, err := s.postToken(ctx, data)
	if err != nil {
		return err
	}
	if tokenResponse.AccessToken == "" {
		return errors.New("access token is empty")
	}
	if tokenResponse.RefreshToken == "" {
		return errors.New("refresh token is empty")
	}
	s.accessToken = tokenResponse.AccessToken
	s.refreshToken = tokenResponse.RefreshToken
	logger.FromContext(ctx).Info("got access and refresh tokens")
	return nil
}

// requestTokenRefresh gets a new access token and persists the tokens,
// keeping the new refresh token when Spotify rotates it. The caller holds
// authLock.
func (s *Spotify) requestTokenRefresh(ctx context.Context) error {
	logger.FromContext(ctx).Info("refreshing access token")
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", s.refreshToken)
	tokenResponse, err := s.postToken(ctx, data)
	if err != nil {
		return err
	}
	if tokenResponse.AccessToken == "" {
		return errors.New("refresh access token: access token is empty")
	}
	s.accessToken = tokenResponse.AccessToken
	if tokenResponse.RefreshToken != "" && tokenResponse.RefreshToken != s.refreshToken {
		logger.FromContext(ctx).Info("Spotify rotated the refresh token")
		s.refreshToken = tokenResponse.RefreshToken
	}
	s.saveTokensLocked(ctx)
	logger.FromContext(ctx).Info("got new access token")
	return nil
}

// postToken calls the token endpoint, retrying transient failures. A revoked
// refresh token or rejected client credentials come back as the fatal errors
// of the spotify package.
func (s *Spotify) postToken(ctx context.Context, data url.Values) (*spotifyRequestTokenResponse, error) {
	var respBody []byte
	resp, err := s.doWithRetry(ctx, idempotent, func(ctx context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(data.Encode()))
		if err != nil {
			return nil, fmt.Errorf("could not create request: %w", err)
		}
		req.Header.Set("Authorization", s.authHeader)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := s.httpAuthClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		respBody, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("could not read response body: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return resp, fmt.Errorf("unexpected response status: %s", resp.Status)
		}
		return resp, nil
	})
	if err != nil {
		if resp != nil {
			return nil, tokenError(resp, respBody, err)
		}
		return nil, fmt.Errorf("token request: %w", err)
	}
	var tokenResponse spotifyRequestTokenResponse
	if err := json.Unmarshal(respBody, &tokenResponse); err != nil {
		return nil, fmt.Errorf("could not parse token response body: %w", err)
	}
	logger.FromContext(ctx).Debug("got token response",
		zap.String("token-type", tokenResponse.TokenType),
		zap.Int("expires-in", tokenResponse.ExpiresIn),
		zap.String("scope", tokenResponse.Scope),
	)
	return &tokenResponse, nil
}

// tokenError maps an OAuth error answer ({"error": "invalid_grant",
// "error_description": "..."}) to an error.
func tokenError(resp *http.Response, body []byte, err error) error {
	var payload struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &payload)
	detail := payload.Error
	if payload.ErrorDescription != "" {
		detail += ": " + payload.ErrorDescription
	}
	switch payload.Error {
	case "invalid_grant":
		return fmt.Errorf("%w (%s)", spotify.ErrReauthRequired, detail)
	case "invalid_client":
		return fmt.Errorf("%w (%s)", spotify.ErrInvalidClientCredentials, detail)
	}
	if detail != "" {
		return fmt.Errorf("token request: %s: %s", resp.Status, detail)
	}
	return fmt.Errorf("token request: %w", err)
}

// authExec runs an API call named op: it retries transient failures (see
// callKind), and refreshes the access token once on 401. Errors are
// *APIError, or a fatal error of the spotify package when the authorization
// is gone.
func (s *Spotify) authExec(ctx context.Context, op string, kind callKind, handler func(ctx context.Context) (*http.Response, error)) (*http.Response, error) {
	refreshed := false
	if s.getAccessToken() == "" {
		if err := s.refreshAccessToken(ctx); err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		refreshed = true
	}
	httpResp, err := s.doWithRetry(ctx, kind, handler)
	if err != nil && !refreshed && httpResp != nil && httpResp.StatusCode == http.StatusUnauthorized {
		logger.FromContext(ctx).Info("got unauthorized error, trying to refresh access token")
		if err := s.refreshAccessToken(ctx); err != nil {
			return httpResp, fmt.Errorf("%s: %w", op, err)
		}
		logger.FromContext(ctx).Info("retrying request with new access token")
		httpResp, err = s.doWithRetry(ctx, kind, handler)
	}
	if err != nil {
		return httpResp, newAPIError(op, httpResp, err)
	}
	return httpResp, nil
}
