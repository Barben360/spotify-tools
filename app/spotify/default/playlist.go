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

// playlistItemTypes asks Spotify for episodes as such: by default it sends
// them in the shape of a track, without their release date.
const playlistItemTypes = "track,episode"

func (s *Spotify) GetPlaylist(ctx context.Context, playlistID string) (*spotify.Playlist, error) {
	playlist, _, err := s.getPlaylist(ctx, playlistID)
	return playlist, err
}

// getPlaylist also returns every entry of the playlist in order, with nil
// for an entry that is no longer available (Spotify sends "track": null):
// positions in API calls count those too.
func (s *Spotify) getPlaylist(ctx context.Context, playlistID string) (*spotify.Playlist, []*spotify.Item, error) {
	var resp *spotifyclient.PlaylistObject
	if _, err := s.authExec(ctx, fmt.Sprintf("get playlist %s", playlistID), idempotent, func(ctx context.Context) (*http.Response, error) {
		var err error
		var httpResp *http.Response
		resp, httpResp, err = s.httpOpenAPIClient.PlaylistsApi.GetPlaylist(ctx, playlistID).AdditionalTypes(playlistItemTypes).Execute()
		return httpResp, err
	}); err != nil {
		return nil, nil, err
	}
	tracks := resp.GetTracks()
	entries := make([]*spotify.Item, 0, tracks.GetTotal())
	entries, err := appendPlaylistEntries(ctx, playlistID, entries, tracks.GetItems())
	if err != nil {
		return nil, nil, err
	}
	next := tracks.GetNext()
	offset := tracks.GetOffset()
	limit := tracks.GetLimit()
	for next != "" {
		var page *spotifyclient.PagingPlaylistTrackObject
		pageOffset := offset + limit
		if _, err := s.authExec(ctx, fmt.Sprintf("get items of playlist %s at offset %d", playlistID, pageOffset), idempotent, func(ctx context.Context) (*http.Response, error) {
			var err error
			var httpResp *http.Response
			page, httpResp, err = s.httpOpenAPIClient.PlaylistsApi.GetPlaylistsTracks(ctx, playlistID).AdditionalTypes(playlistItemTypes).Offset(pageOffset).Limit(limit).Execute()
			return httpResp, err
		}); err != nil {
			return nil, nil, err
		}
		next = page.GetNext()
		offset = page.GetOffset()
		if entries, err = appendPlaylistEntries(ctx, playlistID, entries, page.GetItems()); err != nil {
			return nil, nil, err
		}
	}
	items := make([]*spotify.Item, 0, len(entries))
	for _, item := range entries {
		if item != nil {
			item.TryResolveReleaseDate(ctx)
			items = append(items, item)
		}
	}
	return &spotify.Playlist{
		ID:   resp.GetId(),
		Name: resp.GetName(),
		// Spotify HTML-escapes special characters (e.g. ' -> &#x27;) when storing the
		// description. Unescaping here keeps Description as plain text everywhere in the
		// app, so re-submitting it for an update doesn't compound the escaping on every run.
		Description: html.UnescapeString(resp.GetDescription()),
		IsPublic:    resp.GetPublic(),
		Items:       items,
	}, entries, nil
}

func appendPlaylistEntries(ctx context.Context, playlistID string, entries []*spotify.Item, page []spotifyclient.PlaylistTrackObject) ([]*spotify.Item, error) {
	for _, item := range page {
		track, ok := item.GetTrackOk()
		if !ok {
			logger.FromContext(ctx).Warn("track is undefined, this element may not be available any more, skipping.")
			entries = append(entries, nil)
			continue
		}
		switch {
		case track.TrackObject != nil:
			entries = append(entries, &spotify.Item{
				ID:          track.TrackObject.GetId(),
				URI:         track.TrackObject.GetUri(),
				Name:        track.TrackObject.GetName(),
				Type:        spotify.ItemTypeTrack,
				Duration:    time.Duration(track.TrackObject.GetDurationMs()) * time.Millisecond,
				AddedAt:     item.GetAddedAt(),
				ReleaseDate: track.TrackObject.Album.GetReleaseDate(),
			})
		case track.EpisodeObject != nil:
			entries = append(entries, &spotify.Item{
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
	return entries, nil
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
	targetPlaylist, targetEntries, err := s.getPlaylist(ctx, filterConfig.TargetPlaylistID)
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
	sortItems(itemsToAdd, filterConfig.OrderBy, filterConfig.OrderDirection)
	if err := s.playlistAppendItems(ctx, filterConfig.TargetPlaylistID, itemsToAdd, nonIdempotent); err != nil {
		return err
	}
	// Spotify dates the new entries now: mirror it for the added_at order.
	now := time.Now()
	for _, item := range itemsToAdd {
		item.AddedAt = now
	}

	// Even with nothing to add, the playlist may have been reordered by hand
	// or hold duplicates: put it in order with moves, which never remove an
	// item, so an interrupted run leaves it partly sorted, never shorter.
	entries := slices.Concat(targetEntries, itemsToAdd)
	entries, err = s.playlistRemoveDuplicates(ctx, filterConfig.TargetPlaylistID, entries)
	if err != nil {
		return err
	}
	wanted := slices.DeleteFunc(slices.Clone(entries), func(i *spotify.Item) bool { return i == nil })
	sortItems(wanted, filterConfig.OrderBy, filterConfig.OrderDirection)
	if err := s.playlistReorder(ctx, filterConfig.TargetPlaylistID, entries, wanted); err != nil {
		return err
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
func sortItems(items []*spotify.Item, orderBy spotify.PlaylistOrder, direction spotify.PlaylistOrderDirection) {
	key := (*spotify.Item).GetFallbackDate
	if orderBy == spotify.PlaylistOrderReleaseDate {
		key = func(i *spotify.Item) time.Time { return i.ReleaseDateTime }
	}
	slices.SortStableFunc(items, func(a, b *spotify.Item) int {
		if direction == spotify.PlaylistOrderDescending {
			a, b = b, a
		}
		return key(a).Compare(key(b))
	})
}

const playlistBatchSize = 100 // Spotify's limit per call

func (s *Spotify) playlistAppendItems(ctx context.Context, playlistID string, items []*spotify.Item, kind callKind) error {
	for chunk := range slices.Chunk(items, playlistBatchSize) {
		uris := make([]string, len(chunk))
		for i, item := range chunk {
			uris[i] = item.URI
		}
		if _, err := s.authExec(ctx, fmt.Sprintf("add %d items to playlist %s", len(uris), playlistID), kind, func(ctx context.Context) (*http.Response, error) {
			_, httpResp, err := s.httpOpenAPIClient.PlaylistsApi.AddTracksToPlaylist(ctx, playlistID).RequestBody(map[string]interface{}{"uris": uris}).Execute()
			return httpResp, err
		}); err != nil {
			return err
		}
	}
	return nil
}

// playlistRemoveDuplicates keeps one entry per item. Spotify removes items
// by URI only (every copy at once), so each repeated item is removed, then
// added back once at the end; the reorder puts it back in place. Returns the
// entries as they are on Spotify afterwards.
func (s *Spotify) playlistRemoveDuplicates(ctx context.Context, playlistID string, entries []*spotify.Item) ([]*spotify.Item, error) {
	count := map[string]int{}
	duplicates := []*spotify.Item{}
	for _, item := range entries {
		if item == nil {
			continue
		}
		count[item.URI]++
		if count[item.URI] == 2 {
			duplicates = append(duplicates, item)
		}
	}
	for _, item := range duplicates {
		logger.FromContext(ctx).Warn("removing duplicates of an item", zap.String("item_uri", item.URI), zap.String("item_name", item.Name))
		uri := item.URI
		if _, err := s.authExec(ctx, fmt.Sprintf("remove duplicates of %s from playlist %s", uri, playlistID), idempotent, func(ctx context.Context) (*http.Response, error) {
			_, httpResp, err := s.httpOpenAPIClient.PlaylistsApi.RemoveTracksPlaylist(ctx, playlistID).RemoveTracksPlaylistRequest(spotifyclient.RemoveTracksPlaylistRequest{
				Tracks: []spotifyclient.RemoveTracksPlaylistRequestTracksInner{{Uri: &uri}},
			}).Execute()
			return httpResp, err
		}); err != nil {
			return nil, err
		}
		entries = slices.DeleteFunc(entries, func(e *spotify.Item) bool { return e != nil && e.URI == uri })
		// Retried even after an ambiguous failure: a duplicate is better
		// than losing the item.
		if err := s.playlistAppendItems(ctx, playlistID, []*spotify.Item{item}, idempotent); err != nil {
			return nil, fmt.Errorf("item %s was removed from playlist %s to drop its duplicates but could not be added back (the next run adds it again if a source still has it): %w", uri, playlistID, err)
		}
		entries = append(entries, item)
	}
	return entries, nil
}

// playlistReorder moves entries one at a time so that the playlist starts
// with wanted, in order; unavailable entries (nil) end up after them. A move
// never removes anything. entries is the playlist as it is on Spotify.
func (s *Spotify) playlistReorder(ctx context.Context, playlistID string, entries []*spotify.Item, wanted []*spotify.Item) error {
	cur := slices.Clone(entries)
	moves := 0
	for i, item := range wanted {
		if cur[i] != nil && cur[i].URI == item.URI {
			continue
		}
		j := i + 1 + slices.IndexFunc(cur[i+1:], func(e *spotify.Item) bool { return e != nil && e.URI == item.URI })
		if j == i {
			return fmt.Errorf("reorder playlist %s: item %s not found", playlistID, item.URI)
		}
		if _, err := s.authExec(ctx, fmt.Sprintf("move item %d of playlist %s to position %d", j, playlistID, i), idempotent, func(ctx context.Context) (*http.Response, error) {
			_, httpResp, err := s.httpOpenAPIClient.PlaylistsApi.ReorderOrReplacePlaylistsTracks(ctx, playlistID).RequestBody(map[string]interface{}{
				"range_start":   j,
				"insert_before": i,
				"range_length":  1,
			}).Execute()
			return httpResp, err
		}); err != nil {
			return err
		}
		moved := cur[j]
		cur = slices.Insert(slices.Delete(cur, j, j+1), i, moved)
		moves++
	}
	if moves > 0 {
		logger.FromContext(ctx).Info("reordered playlist", zap.Int("moves", moves))
	}
	return nil
}

func (s *Spotify) playlistUpdateDescription(ctx context.Context, playlistID string, description string) error {
	description = strings.TrimSpace(description)
	if _, err := s.authExec(ctx, fmt.Sprintf("update description of playlist %s", playlistID), idempotent, func(ctx context.Context) (*http.Response, error) {
		httpResp, err := s.httpOpenAPIClient.PlaylistsApi.ChangePlaylistDetails(ctx, playlistID).RequestBody(map[string]interface{}{
			"description": description,
		}).Execute()
		return httpResp, err
	}); err != nil {
		return err
	}
	return nil
}
