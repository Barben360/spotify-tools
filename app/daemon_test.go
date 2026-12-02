package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Barben360/spotify-tools/app/services/logger"
	"github.com/Barben360/spotify-tools/app/spotify"
	"go.uber.org/zap"
)

var nopLog = &logger.Logger{Logger: zap.NewNop()}

func TestDaemonKeepsRunningAfterFailedRuns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runs := 0
	err := runDaemon(ctx, nopLog, time.Millisecond, func(ctx context.Context) error {
		runs++
		if runs < 3 {
			return errors.New("get playlist x: 503 Service Unavailable")
		}
		cancel()
		return nil
	})
	if err != nil {
		t.Fatalf("runDaemon = %v, want nil after a shutdown", err)
	}
	if runs != 3 {
		t.Errorf("runs = %d, want 3", runs)
	}
}

func TestDaemonStopsOnFatalError(t *testing.T) {
	// Bounded: a daemon that ignores the fatal error is stopped after a few
	// runs instead of hanging the test.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runs := 0
	err := runDaemon(ctx, nopLog, time.Millisecond, func(ctx context.Context) error {
		runs++
		if runs == 5 {
			cancel()
		}
		return fmt.Errorf("get playlist x: %w", spotify.ErrReauthRequired)
	})
	if !errors.Is(err, spotify.ErrReauthRequired) {
		t.Fatalf("runDaemon = %v, want ErrReauthRequired", err)
	}
	if runs != 1 {
		t.Errorf("runs = %d, want 1", runs)
	}
}

func TestDaemonStopsBetweenRuns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	runs := make(chan struct{}, 10)
	go func() {
		done <- runDaemon(ctx, nopLog, time.Hour, func(ctx context.Context) error {
			runs <- struct{}{}
			return nil
		})
	}()
	<-runs
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runDaemon = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not stop while waiting for the next run")
	}
}

type fakeSpotifier struct {
	spotify.Spotifier
	errs  map[string]error
	calls []string
}

func (f *fakeSpotifier) UpdatePlaylistFilter(ctx context.Context, cfg *spotify.PlaylistFilterConfig) error {
	f.calls = append(f.calls, cfg.TargetPlaylistID)
	return f.errs[cfg.TargetPlaylistID]
}

func TestPlaylistFiltersRunsEveryTarget(t *testing.T) {
	fake := &fakeSpotifier{errs: map[string]error{"a": errors.New("503")}}
	a := &App{log: nopLog, features: &features{spotify: fake}}
	err := a.PlaylistFilters(context.Background(), spotify.PlaylistFilterConfigSlice{
		{TargetPlaylistID: "a"}, {TargetPlaylistID: "b"},
	})
	if err == nil {
		t.Fatal("want the error of target a")
	}
	if len(fake.calls) != 2 {
		t.Errorf("calls = %v, want a and b", fake.calls)
	}
}

func TestPlaylistFiltersStopsOnFatalError(t *testing.T) {
	fake := &fakeSpotifier{errs: map[string]error{"a": spotify.ErrReauthRequired}}
	a := &App{log: nopLog, features: &features{spotify: fake}}
	err := a.PlaylistFilters(context.Background(), spotify.PlaylistFilterConfigSlice{
		{TargetPlaylistID: "a"}, {TargetPlaylistID: "b"},
	})
	if !spotify.IsFatal(err) {
		t.Fatalf("err = %v, want a fatal error", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("calls = %v, want only a", fake.calls)
	}
}

func TestDaemonRejectsNonPositivePeriod(t *testing.T) {
	a := &App{log: nopLog, features: &features{spotify: &fakeSpotifier{}}}
	if err := a.RunPlaylistFiltersDaemon(context.Background(), nil, 0); err == nil {
		t.Fatal("want an error for a zero period")
	}
}
