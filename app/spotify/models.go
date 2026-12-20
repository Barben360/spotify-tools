package spotify

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/go-playground/validator/v10"
)

type PlaylistFilterConfigSlice []*PlaylistFilterConfig

type PlaylistFilterConfig struct {
	TargetPlaylistID string                  `json:"target_playlist_id" validate:"required"`
	Description      string                  `json:"description" validate:"omitempty"`
	Sources          []*PlaylistFilterSource `json:"sources" validate:"required,dive,required"`
	// OrderBy is the order of the items in the target playlist
	// For items having no added time (e.g. shows), the release date is used as fallback
	OrderBy PlaylistOrder `json:"order_by" validate:"omitempty,oneof=added_at release_date"`
	// OrderDirection is ascending (oldest first) by default
	OrderDirection                   PlaylistOrderDirection `json:"order_direction" validate:"omitempty,oneof=asc desc"`
	AddLatestUpdateDateToDescription bool                   `json:"add_latest_update_date_to_description" validate:"-"`
	LatestUpdateDateLocation         string                 `json:"latest_update_date_location" validate:"-"`
}

// Validate checks every target, so that a config error stops the program at
// startup instead of failing each run.
func (s PlaylistFilterConfigSlice) Validate() error {
	if len(s) == 0 {
		return errors.New("no playlist filter configured")
	}
	errs := []error{}
	for i, cfg := range s {
		if err := cfg.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("playlist filter #%d: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

// Validate checks the required fields, that each source names exactly one
// playlist or show, that regexps compile and that the location exists.
func (c *PlaylistFilterConfig) Validate() error {
	if c == nil {
		return errors.New("empty playlist filter")
	}
	if err := validator.New().Struct(c); err != nil {
		var validationErrors validator.ValidationErrors
		if errors.As(err, &validationErrors) {
			errs := make([]error, len(validationErrors))
			for i, validationError := range validationErrors {
				errs[i] = validationError
			}
			return errors.Join(errs...)
		}
		return err
	}
	for _, src := range c.Sources {
		if src.PlaylistID != "" && src.ShowID != "" {
			return fmt.Errorf("source sets both playlist_id %q and show_id %q: set only one", src.PlaylistID, src.ShowID)
		}
		if _, err := src.Filters.Regexp(); err != nil {
			return err
		}
	}
	if _, err := c.Location(); err != nil {
		return err
	}
	return nil
}

// Location is where the latest update date is written in (UTC by default).
func (c *PlaylistFilterConfig) Location() (*time.Location, error) {
	if c.LatestUpdateDateLocation == "" {
		return time.UTC, nil
	}
	location, err := time.LoadLocation(c.LatestUpdateDateLocation)
	if err != nil {
		return nil, fmt.Errorf("invalid location %q: %w", c.LatestUpdateDateLocation, err)
	}
	return location, nil
}

type PlaylistOrder string

const (
	PlaylistOrderAddedAt     PlaylistOrder = "added_at"
	PlaylistOrderReleaseDate PlaylistOrder = "release_date"
)

type PlaylistOrderDirection string

const (
	PlaylistOrderAscending  PlaylistOrderDirection = "asc"
	PlaylistOrderDescending PlaylistOrderDirection = "desc"
)

type PlaylistFilterSource struct {
	PlaylistID string           `json:"playlist_id" validate:"required_without=ShowID"`
	ShowID     string           `json:"show_id" validate:"required_without=PlaylistID"`
	Filters    *PlaylistFilters `json:"filters" validate:"required"`
}

type PlaylistFilters struct {
	ItemNameRegexp string `json:"item_name_regexp" validate:"omitempty"`
	MinDuration    int64  `json:"min_duration" validate:"omitempty"`
	MaxDuration    int64  `json:"max_duration" validate:"omitempty"`
}

// Regexp compiles ItemNameRegexp; nil when no regexp is set.
func (f *PlaylistFilters) Regexp() (*regexp.Regexp, error) {
	if f.ItemNameRegexp == "" {
		return nil, nil
	}
	re, err := regexp.Compile(f.ItemNameRegexp)
	if err != nil {
		return nil, fmt.Errorf("invalid regexp %q: %w", f.ItemNameRegexp, err)
	}
	return re, nil
}

type Playlist struct {
	ID          string  `json:"id,omitempty"`
	Name        string  `json:"name,omitempty"`
	Description string  `json:"description,omitempty"`
	IsPublic    bool    `json:"is_public,omitempty"`
	Items       []*Item `json:"items,omitempty"`
}

type ItemType string

const (
	ItemTypeTrack   ItemType = "track"
	ItemTypeEpisode ItemType = "episode"
)

type Item struct {
	ID       string        `json:"id,omitempty"`
	URI      string        `json:"uri,omitempty"`
	Name     string        `json:"name,omitempty"`
	Type     ItemType      `json:"type,omitempty"`
	Duration time.Duration `json:"duration,omitempty"`
	AddedAt  time.Time     `json:"added_at,omitempty"`
	// Only for episode type
	ReleaseDate string `json:"release_date,omitempty"`
	// For comparison
	ReleaseDateTime time.Time `json:"-"`
}

func (i *Item) TryResolveReleaseDate(ctx context.Context) {
	if i.ReleaseDate == "" {
		return
	}
	t, err := time.Parse("2006-01-02", i.ReleaseDate)
	if err == nil {
		i.ReleaseDateTime = t
		return
	}
	t, err = time.Parse("2006-01", i.ReleaseDate)
	if err == nil {
		i.ReleaseDateTime = t
		return
	}
	t, err = time.Parse("2006", i.ReleaseDate)
	if err == nil {
		i.ReleaseDateTime = t
	}
}

func (i *Item) GetFallbackDate() time.Time {
	if i.AddedAt.IsZero() {
		return i.ReleaseDateTime
	}
	return i.AddedAt
}

type Show struct {
	ID          string  `json:"id,omitempty"`
	Name        string  `json:"name,omitempty"`
	Description string  `json:"description,omitempty"`
	Episodes    []*Item `json:"episodes,omitempty"`
}
