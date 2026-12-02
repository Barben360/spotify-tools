package spotify

import "errors"

var (
	// ErrReauthRequired means the user's authorization is gone (no refresh
	// token, or Spotify revoked it): only `spotify-tools auth login` fixes it.
	ErrReauthRequired = errors.New("Spotify authorization lost: run 'spotify-tools auth login'")
	// ErrInvalidClientCredentials means Spotify rejected the app's client ID
	// or secret.
	ErrInvalidClientCredentials = errors.New("Spotify rejected the app client ID or secret")
)

// IsFatal reports whether err cannot be fixed by retrying later: a daemon
// should stop on it instead of waiting for the next run.
func IsFatal(err error) bool {
	return errors.Is(err, ErrReauthRequired) || errors.Is(err, ErrInvalidClientCredentials)
}
