// SPDX-License-Identifier: Apache-2.0

package types

import (
	"math"
	"testing"
	"time"
)

// Rules: [SL-2].
func TestSessionServedBytesAndDuration(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := Session{
		CreatedAt:    start,
		UpdatedAt:    start.Add(90 * time.Second),
		Download:     420,
		Upload:       310,
		BaseDownload: 400,
		BaseUpload:   300,
		BaseDuration: int64(time.Hour),
	}

	if got := s.ServedBytes(); got != 30 {
		t.Fatalf("ServedBytes: got %d, want 30", got)
	}
	if got, want := s.Duration(), time.Hour+90*time.Second; got != want {
		t.Fatalf("Duration: got %s, want %s", got, want)
	}

	// A session admitted before this field existed reports as before.
	var old Session
	old.CreatedAt, old.UpdatedAt = start, start.Add(time.Minute)
	if got := old.Duration(); got != time.Minute {
		t.Fatalf("Duration without base: got %s, want 1m", got)
	}
}

// TestCountersSaturateAtTheCounterLimit: the node keeps byte counters as
// int64 and the chain refuses a total past the largest one. A sum that
// wrapped went negative instead: a reported total below the last one, which
// the chain refuses, and a served count that shrank the allocation an
// admission checks.
//
// Rules: [SL-20].
func TestCountersSaturateAtTheCounterLimit(t *testing.T) {
	s := Session{BaseUpload: math.MaxInt64 - 5, BaseDownload: 7, Upload: math.MaxInt64 - 5, Download: 7}
	upload, download, moved := s.Usage(Peer{Upload: 10, Download: 3})
	if upload != math.MaxInt64 || download != 10 || !moved {
		t.Fatalf("Usage: upload %d download %d moved %v, want %d, 10, true", upload, download, moved, int64(math.MaxInt64))
	}

	served := Session{Download: math.MaxInt64, Upload: 1}
	if got := served.ServedBytes(); got != math.MaxInt64 {
		t.Fatalf("ServedBytes: got %d, want %d", got, int64(math.MaxInt64))
	}
}

// TestReadmitGoesOnFromWhatTheRowHeld: a peer that replaces the session's own
// is counted by the service from zero, so the row's totals become its base;
// what the earlier peer served stays counted, the totals reported after it
// never drop, and the duration goes on from the time served: until the
// replacement when the earlier peer was connected, until the row's last write
// when it had gone.
//
// Rules: [SL-23], [SL-2].
func TestReadmitGoesOnFromWhatTheRowHeld(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	row := func() Session {
		return Session{
			CreatedAt: start, UpdatedAt: start.Add(time.Minute),
			Download: 420, Upload: 310, BaseDownload: 400, BaseUpload: 300,
			BaseDuration: int64(time.Hour), ServedBefore: 5,
		}
	}
	now := start.Add(10 * time.Minute)

	for _, c := range []struct {
		name      string
		connected bool
		duration  time.Duration
	}{
		{"the earlier peer connected until now", true, time.Hour + 10*time.Minute},
		{"the earlier peer gone since the last write", false, time.Hour + time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := row()
			s.Readmit(now, c.connected)
			if s.ServedBytes() != 35 || s.ServedBefore != 35 {
				t.Fatalf("served %d (before %d), want the 35 the session had served", s.ServedBytes(), s.ServedBefore)
			}
			if s.BaseDownload != 420 || s.BaseUpload != 310 || !s.CreatedAt.Equal(now) {
				t.Fatalf("base %d/%d from %s, want the totals the row held, from now", s.BaseDownload, s.BaseUpload, s.CreatedAt)
			}
			s.UpdatedAt = now
			if s.Duration() != c.duration {
				t.Fatalf("duration %s, want %s", s.Duration(), c.duration)
			}

			upload, download, moved := s.Usage(Peer{Upload: 7, Download: 3})
			if upload != 317 || download != 423 || !moved {
				t.Fatalf("the new peer's usage reports %d/%d, want 317/423", upload, download)
			}
		})
	}
}
