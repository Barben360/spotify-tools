package cli

import (
	"context"
	"fmt"

	"github.com/Barben360/spotify-tools/app"
	"github.com/Barben360/spotify-tools/app/spotify"
	"github.com/spf13/cobra"
)

func (c *CLI) authStatusHandler(ctx context.Context, appInstance *app.App, args []string) error {
	return appInstance.AuthStatus(ctx)
}

func (c *CLI) authLoginHandler(ctx context.Context, appInstance *app.App, args []string) error {
	return appInstance.Login(ctx)
}

// authLogoutHandler removes cached tokens directly, without needing app initialization.
// It never fails, even if the user is not logged in or credentials are not provided.
func (c *CLI) authLogoutHandler(cmd *cobra.Command, args []string) error {
	app.LogoutFromDisk(c.effectiveCacheFilePath())
	fmt.Println("Logged out successfully")
	return nil
}

func (c *CLI) getPlaylistHandler(ctx context.Context, appInstance *app.App, args []string) error {
	return appInstance.GetPlaylist(ctx, args[0])
}

func (c *CLI) getShowHandler(ctx context.Context, appInstance *app.App, args []string) error {
	return appInstance.GetShow(ctx, args[0])
}

func (c *CLI) filterPlaylistsHandler(ctx context.Context, appInstance *app.App, args []string) error {
	cfg := spotify.PlaylistFilterConfigSlice{}
	if err := c.getConfig(ctx, &cfg); err != nil {
		return fmt.Errorf("could not read config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	if c.daemonMode {
		return appInstance.RunPlaylistFiltersDaemon(ctx, cfg, c.period)
	}
	return appInstance.PlaylistFilters(ctx, cfg)
}
