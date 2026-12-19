package cache

import (
	"context"
	"errors"
	"log/slog"
)

// ErrDiskLow reports a hydration that fetched nothing, or stopped fetching,
// because the cache volume has less free space than min_free_disk_bytes.
// That is no statement about the scope, so it backs nothing off; the
// request passes through.
var ErrDiskLow = errors.New("cache volume is below its free-space floor")

// SetMinFreeDiskBytes sets the free space the cache volume must keep. Zero
// turns the floor off.
func (s *Store) SetMinFreeDiskBytes(floor int64) {
	if floor < 0 {
		floor = 0
	}
	s.minFreeDisk.Store(floor)
}

// MinFreeDiskBytes reports the configured floor, zero for none.
func (s *Store) MinFreeDiskBytes() int64 { return s.minFreeDisk.Load() }

// diskLow reports whether the cache volume has less free space than its
// floor. Without a floor it never has. A volume whose free space cannot be
// read is not judged low: refusing on an unknown costs more than growing on
// it. Entering and leaving the state are logged once each.
func (s *Store) diskLow() bool {
	floor := s.minFreeDisk.Load()
	if floor <= 0 {
		// Taking the floor away leaves the state too, and says so once.
		if s.diskLowState.Swap(false) {
			s.Git.Logger().LogAttrs(context.Background(), slog.LevelInfo, "cache disk above floor", slog.Int64("min_free_disk_bytes", int64(0)))
		}
		return false
	}
	free, err := freeBytes(s.Root)
	if err != nil {
		return false
	}
	low := free < floor
	if s.diskLowState.Swap(low) != low {
		level, event := slog.LevelInfo, "cache disk above floor"
		if low {
			level, event = slog.LevelWarn, "cache disk below floor"
		}
		s.Git.Logger().LogAttrs(context.Background(), level, event,
			slog.Int64("free_bytes", free), slog.Int64("min_free_disk_bytes", floor))
	}
	return low
}

// floorReached is ErrDiskLow while the volume is below its floor. A stage
// that is still writing — a fetch, a rewrite, an index — asks at every
// growth sample, so a volume that reaches the floor under it stops it.
func (s *Store) floorReached() error {
	if s.diskLow() {
		return ErrDiskLow
	}
	return nil
}
