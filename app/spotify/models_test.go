package spotify

import (
	"encoding/json"
	"strings"
	"testing"
)

func validFilter() *PlaylistFilterConfig {
	return &PlaylistFilterConfig{
		TargetPlaylistID:         "target",
		OrderBy:                  PlaylistOrderReleaseDate,
		LatestUpdateDateLocation: "Europe/Paris",
		Sources: []*PlaylistFilterSource{{
			ShowID:  "show",
			Filters: &PlaylistFilters{ItemNameRegexp: "INTÉGRALE"},
		}},
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(c *PlaylistFilterConfig)
		wantErr string
	}{
		{"valid", func(c *PlaylistFilterConfig) {}, ""},
		{"bad regexp", func(c *PlaylistFilterConfig) { c.Sources[0].Filters.ItemNameRegexp = "(" }, "invalid regexp"},
		{"bad location", func(c *PlaylistFilterConfig) { c.LatestUpdateDateLocation = "Mars/Olympus" }, "invalid location"},
		{"no target", func(c *PlaylistFilterConfig) { c.TargetPlaylistID = "" }, "TargetPlaylistID"},
		{"no source", func(c *PlaylistFilterConfig) { c.Sources = nil }, "Sources"},
		{"source without id", func(c *PlaylistFilterConfig) { c.Sources[0].ShowID = "" }, "ShowID"},
		{"both ids", func(c *PlaylistFilterConfig) { c.Sources[0].PlaylistID = "p" }, "set only one"},
		{"bad order", func(c *PlaylistFilterConfig) { c.OrderBy = "name" }, "OrderBy"},
		{"descending", func(c *PlaylistFilterConfig) { c.OrderDirection = "desc" }, ""},
		{"bad direction", func(c *PlaylistFilterConfig) { c.OrderDirection = "down" }, "OrderDirection"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validFilter()
			tt.mutate(c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate = %v, want an error mentioning %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateSlice(t *testing.T) {
	if err := (PlaylistFilterConfigSlice{}).Validate(); err == nil {
		t.Error("empty config: want an error")
	}
	if err := (PlaylistFilterConfigSlice{validFilter(), nil}).Validate(); err == nil || !strings.Contains(err.Error(), "#1") {
		t.Errorf("nil entry: got %v, want an error naming entry #1", err)
	}
	if err := (PlaylistFilterConfigSlice{validFilter()}).Validate(); err != nil {
		t.Errorf("valid config: got %v", err)
	}
}

func TestOrderDirectionIsReadFromTheConfig(t *testing.T) {
	var c PlaylistFilterConfig
	if err := json.Unmarshal([]byte(`{"order_by":"release_date","order_direction":"desc"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.OrderDirection != PlaylistOrderDescending {
		t.Errorf("OrderDirection = %q, want %q", c.OrderDirection, PlaylistOrderDescending)
	}
}
