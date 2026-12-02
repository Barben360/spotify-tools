package spotifydefault

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/spotify-tools/app/services/logger"
	"github.com/Barben360/spotify-tools/app/spotify"
	"github.com/Barben360/spotify-tools/app/spotify/default/spotifyclient"
	"go.uber.org/zap"
)

func (s *Spotify) GetPlaylist(ctx context.Context, playlistID string) (*spotify.Playlist, error) {
	var resp *spotifyclient.PlaylistObject
	if _, err := s.authExec(ctx, fmt.Sprintf("get playlist %s", playlistID), func(ctx context.Context) (*http.Response, error) {
		var err error
		var httpResp *http.Response
		resp, httpResp, err = s.httpOpenAPIClient.PlaylistsApi.GetPlaylist(ctx, playlistID).Execute()
		return httpResp, err
	}); err != nil {
		return nil, err
	}
	tracks := resp.GetTracks()
	itemsRet := make([]*spotify.Item, 0, tracks.GetTotal())
	itemsRet, err := appendPlaylistItems(ctx, playlistID, itemsRet, tracks.GetItems())
	if err != nil {
		return nil, err
	}
	next := tracks.GetNext()
	offset := tracks.GetOffset()
	limit := tracks.GetLimit()
	for next != "" {
		var page *spotifyclient.PagingPlaylistTrackObject
		pageOffset := offset + limit
		if _, err := s.authExec(ctx, fmt.Sprintf("get items of playlist %s at offset %d", playlistID, pageOffset), func(ctx context.Context) (*http.Response, error) {
			var err error
			var httpResp *http.Response
			page, httpResp, err = s.httpOpenAPIClient.PlaylistsApi.GetPlaylistsTracks(ctx, playlistID).Offset(pageOffset).Limit(limit).Execute()
			return httpResp, err
		}); err != nil {
			return nil, err
		}
		next = page.GetNext()
		offset = page.GetOffset()
		if itemsRet, err = appendPlaylistItems(ctx, playlistID, itemsRet, page.GetItems()); err != nil {
			return nil, err
		}
	}
	for _, item := range itemsRet {
		item.TryResolveReleaseDate(ctx)
	}
	return &spotify.Playlist{
		ID:   resp.GetId(),
		Name: resp.GetName(),
		// Spotify HTML-escapes special characters (e.g. ' -> &#x27;) when storing the
		// description. Unescaping here keeps Description as plain text everywhere in the
		// app, so re-submitting it for an update doesn't compound the escaping on every run.
		Description: html.UnescapeString(resp.GetDescription()),
		IsPublic:    resp.GetPublic(),
		Items:       itemsRet,
	}, nil
}

func appendPlaylistItems(ctx context.Context, playlistID string, items []*spotify.Item, page []spotifyclient.PlaylistTrackObject) ([]*spotify.Item, error) {
	for _, item := range page {
		track, ok := item.GetTrackOk()
		if !ok {
			logger.FromContext(ctx).Warn("track is undefined, this element may not be available any more, skipping.")
			continue
		}
		switch {
		case track.TrackObject != nil:
			items = append(items, &spotify.Item{
				ID:          track.TrackObject.GetId(),
				URI:         track.TrackObject.GetUri(),
				Name:        track.TrackObject.GetName(),
				Type:        spotify.ItemTypeTrack,
				Duration:    time.Duration(track.TrackObject.GetDurationMs()) * time.Millisecond,
				AddedAt:     item.GetAddedAt(),
				ReleaseDate: track.TrackObject.Album.GetReleaseDate(),
			})
		case track.EpisodeObject != nil:
			items = append(items, &spotify.Item{
				ID:          track.EpisodeObject.GetId(),
				URI:         track.EpisodeObject.GetUri(),
				Name:        track.EpisodeObject.GetName(),
				Type:        spotify.ItemTypeEpisode,
				Duration:    time.Duration(track.EpisodeObject.GetDurationMs()) * time.Millisecond,
				AddedAt:     item.GetAddedAt(),
				ReleaseDate: track.EpisodeObject.GetReleaseDate(),
			})
		default:
			return nil, fmt.Errorf("get playlist %s: unknown track type", playlistID)
		}
	}
	return items, nil
}

var descriptionLatestUpdateDateRegexp = regexp.MustCompile(`-- Latest update: (?:.*)$`)

func (s *Spotify) UpdatePlaylistFilter(ctx context.Context, filterConfig *spotify.PlaylistFilterConfig) error {
	if err := filterConfig.Validate(); err != nil {
		return err
	}
	location, err := filterConfig.Location()
	if err != nil {
		return err
	}

	logger.FromContext(ctx).Info("applying filter", zap.String("target_playlist_id", filterConfig.TargetPlaylistID), zap.String("filter_description", filterConfig.Description))

	// Get target playlist
	targetPlaylist, err := s.GetPlaylist(ctx, filterConfig.TargetPlaylistID)
	if err != nil {
		return err
	}

	// Making target playlist items map
	targetPlaylistItemsMap := make(map[string]*spotify.Item)
	for _, item := range targetPlaylist.Items {
		targetPlaylistItemsMap[item.ID] = item
	}

	itemsToAdd := make([]*spotify.Item, 0)
	for _, src := range filterConfig.Sources {
		// Copying context in loop scope for contextual logging
		ctx := ctx
		regExp, err := src.Filters.Regexp()
		if err != nil {
			return err
		}
		// Get source playlist or show with all episodes
		var items []*spotify.Item
		if src.PlaylistID != "" {
			playlist, err := s.GetPlaylist(ctx, src.PlaylistID)
			if err != nil {
				return err
			}
			l := &logger.Logger{Logger: logger.FromContext(ctx).With(zap.String("source", playlist.Name), zap.String("source_type", "playlist"))}
			ctx = l.ToContext(ctx)
			items = playlist.Items
		} else {
			show, err := s.GetShow(ctx, src.ShowID)
			if err != nil {
				return err
			}
			l := &logger.Logger{Logger: logger.FromContext(ctx).With(zap.String("source", show.Name), zap.String("source_type", "show"))}
			ctx = l.ToContext(ctx)
			items = show.Episodes
		}

		// Filter episodes and skip episodes already in target playlist
		for _, item := range items {
			l := &logger.Logger{Logger: logger.FromContext(ctx).With(zap.String("item_id", item.ID), zap.String("item_name", item.Name), zap.String("item_type", string(item.Type)))}
			ctx := l.ToContext(ctx)
			// Is it already in target playlist?
			if _, ok := targetPlaylistItemsMap[item.ID]; ok {
				logger.FromContext(ctx).Debug("skipping item already in target playlist")
				continue
			}
			// Is it matching filters?
			if regExp != nil && !regExp.MatchString(item.Name) {
				logger.FromContext(ctx).Debug("skipping item not matching regexp")
				continue
			}
			// Is it matching duration?
			if src.Filters.MinDuration != 0 && item.Duration < time.Duration(src.Filters.MinDuration)*time.Second {
				logger.FromContext(ctx).Debug("skipping item with too short duration")
				continue
			}
			if src.Filters.MaxDuration != 0 && item.Duration > time.Duration(src.Filters.MaxDuration)*time.Second {
				logger.FromContext(ctx).Debug("skipping item with too long duration")
				continue
			}
			// Two sources can yield the same item: add it once.
			targetPlaylistItemsMap[item.ID] = item
			logger.FromContext(ctx).Info("adding item to the list")
			itemsToAdd = append(itemsToAdd, item)
		}
	}

	// Add items at the end of the target playlist, in order
	sortItems(itemsToAdd, filterConfig.OrderBy)
	if err := s.playlistAppendItems(ctx, filterConfig.TargetPlaylistID, itemsToAdd); err != nil {
		return err
	}

	// Even with nothing to add, the playlist may have been reordered by hand
	// or hold duplicates: rewrite it when it differs from the wanted order.
	current := slices.Concat(targetPlaylist.Items, itemsToAdd)
	wanted := dedupeItems(current)
	sortItems(wanted, filterConfig.OrderBy)
	if sameItems(current, wanted) {
		logger.FromContext(ctx).Debug("playlist already in order, not rewriting it")
	} else {
		logger.FromContext(ctx).Info("rewriting playlist in order",
			zap.Int("items", len(wanted)),
			zap.Int("duplicates_removed", len(current)-len(wanted)))
		if err := s.playlistRewrite(ctx, filterConfig.TargetPlaylistID, wanted); err != nil {
			return err
		}
	}

	// If requested, update target playlist description
	if filterConfig.AddLatestUpdateDateToDescription {
		description := targetPlaylist.Description
		descriptionTimestampString := "-- Latest update: " + time.Now().In(location).Format("2006-01-02 15:04")
		// Is there already a timestamp in the description?
		if descriptionLatestUpdateDateRegexp.MatchString(description) {
			// If yes, we replace it
			description = descriptionLatestUpdateDateRegexp.ReplaceAllString(description, descriptionTimestampString)
		} else {
			// If no, we append it
			description = description + " " + descriptionTimestampString
		}

		// Update description
		err = s.playlistUpdateDescription(ctx, filterConfig.TargetPlaylistID, description)
		if err != nil {
			return err
		}
	}
	return nil
}

// sortItems sorts in place, keeping the current order of items with equal
// dates so that the order does not flip from one run to the next.
func sortItems(items []*spotify.Item, orderBy spotify.PlaylistOrder) {
	key := (*spotify.Item).GetFallbackDate
	if orderBy == spotify.PlaylistOrderReleaseDate {
		key = func(i *spotify.Item) time.Time { return i.ReleaseDateTime }
	}
	slices.SortStableFunc(items, func(a, b *spotify.Item) int {
		return key(a).Compare(key(b))
	})
}

// dedupeItems returns items without repeated URIs, first occurrence kept.
func dedupeItems(items []*spotify.Item) []*spotify.Item {
	seen := make(map[string]bool, len(items))
	ret := make([]*spotify.Item, 0, len(items))
	for _, item := range items {
		if seen[item.URI] {
			continue
		}
		seen[item.URI] = true
		ret = append(ret, item)
	}
	return ret
}

func sameItems(a, b []*spotify.Item) bool {
	return slices.EqualFunc(a, b, func(x, y *spotify.Item) bool { return x.URI == y.URI })
}

const playlistBatchSize = 100 // Spotify's limit per call

func batches(items []*spotify.Item) [][]string {
	ret := [][]string{}
	for chunk := range slices.Chunk(items, playlistBatchSize) {
		uris := make([]string, len(chunk))
		for i, item := range chunk {
			uris[i] = item.URI
		}
		ret = append(ret, uris)
	}
	return ret
}

func (s *Spotify) playlistAppendItems(ctx context.Context, playlistID string, items []*spotify.Item) error {
	for _, uris := range batches(items) {
		if _, err := s.authExec(ctx, fmt.Sprintf("add %d items to playlist %s", len(uris), playlistID), func(ctx context.Context) (*http.Response, error) {
			_, httpResp, err := s.httpOpenAPIClient.PlaylistsApi.AddTracksToPlaylist(ctx, playlistID).RequestBody(map[string]interface{}{"uris": uris}).Execute()
			return httpResp, err
		}); err != nil {
			return err
		}
	}
	return nil
}

// playlistRewrite replaces the playlist's content with items: a PUT of the
// first 100, then POSTs of the rest. Between the two the playlist is
// truncated, so the rewrite ignores the caller's cancellation (a shutdown
// waits for it) and only stops on its own timeout.
func (s *Spotify) playlistRewrite(ctx context.Context, playlistID string, items []*spotify.Item) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.rewriteTimeout)
	defer cancel()
	uriBatches := batches(items)
	if len(uriBatches) == 0 {
		uriBatches = [][]string{{}}
	}
	for i, uris := range uriBatches {
		var err error
		if i == 0 {
			_, err = s.authExec(ctx, fmt.Sprintf("replace items of playlist %s", playlistID), func(ctx context.Context) (*http.Response, error) {
				_, httpResp, err := s.httpOpenAPIClient.PlaylistsApi.ReorderOrReplacePlaylistsTracks(ctx, playlistID).RequestBody(map[string]interface{}{"uris": uris}).Execute()
				return httpResp, err
			})
		} else {
			_, err = s.authExec(ctx, fmt.Sprintf("add back items %d-%d of playlist %s", i*playlistBatchSize, i*playlistBatchSize+len(uris)-1, playlistID), func(ctx context.Context) (*http.Response, error) {
				_, httpResp, err := s.httpOpenAPIClient.PlaylistsApi.AddTracksToPlaylist(ctx, playlistID).RequestBody(map[string]interface{}{"uris": uris}).Execute()
				return httpResp, err
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Spotify) playlistUpdateDescription(ctx context.Context, playlistID string, description string) error {
	description = strings.TrimSpace(description)
	if _, err := s.authExec(ctx, fmt.Sprintf("update description of playlist %s", playlistID), func(ctx context.Context) (*http.Response, error) {
		httpResp, err := s.httpOpenAPIClient.PlaylistsApi.ChangePlaylistDetails(ctx, playlistID).RequestBody(map[string]interface{}{
			"description": description,
		}).Execute()
		return httpResp, err
	}); err != nil {
		return err
	}
	return nil
}
