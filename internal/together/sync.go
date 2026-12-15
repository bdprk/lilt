package together

import "time"

// How far a listener may drift before the app seeks, and how often it may
// seek again: enough to stay together, not enough to keep breaking the
// sound with corrections.
const (
	DriftLimit     = 1200 * time.Millisecond
	HardDriftLimit = 3000 * time.Millisecond
	SeekEvery      = 15 * time.Second
	HardSeekEvery  = 2 * time.Second
)

// Local is what the app's own player is doing, as the sync rules see it.
type Local struct {
	TrackID  int64
	Position time.Duration
	Playing  bool
	Loading  bool
}

// Step is what the app should do to follow the room.
type Step struct {
	// Reload loads the room's track, replacing what plays.
	Reload bool
	// SetPlaying asks for playing or paused when it is not nil.
	SetPlaying *bool
	// Seek moves to Target.
	Seek   bool
	Target time.Duration
}

// Expected is where playback should be at serverNow, from a host anchor.
func Expected(pb *Playback, serverNow int64) time.Duration {
	if pb == nil || pb.Track == nil {
		return 0
	}
	at := time.Duration(pb.PositionMs) * time.Millisecond
	if pb.Playing && serverNow > pb.UpdatedAt {
		at += time.Duration(serverNow-pb.UpdatedAt) * time.Millisecond
	}
	if at < 0 {
		at = 0
	}
	if d := time.Duration(pb.Track.Duration) * time.Millisecond; d > 0 && at > d {
		at = d
	}
	return at
}

// Plan decides how a guest follows pb. A different track reloads; a
// changed play state is applied; a drift over DriftLimit seeks, at most
// once every SeekEvery seconds. While loading, the seek target is kept up
// to date so the player lands where the room is when the stream is ready.
func Plan(pb *Playback, local Local, serverNow int64, now, lastSeek time.Time) Step {
	if pb == nil || pb.Track == nil {
		return Step{}
	}
	target := Expected(pb, serverNow)
	var st Step
	if local.TrackID != pb.Track.ID {
		playing := pb.Playing
		return Step{Reload: true, SetPlaying: &playing, Seek: true, Target: target}
	}
	if local.Playing != pb.Playing {
		playing := pb.Playing
		st.SetPlaying = &playing
	}
	drift := target - local.Position
	if drift < 0 {
		drift = -drift
	}
	switch {
	case local.Loading:
		// The player keeps the seek asked for while it loads; refresh it as
		// the room moves on.
		st.Seek, st.Target = true, target
	case drift > HardDriftLimit && (lastSeek.IsZero() || now.Sub(lastSeek) >= HardSeekEvery):
		// Large jumps come from an explicit seek by another listener; follow
		// without waiting for the long drift cooldown.
		st.Seek, st.Target = true, target
	case drift > DriftLimit && (lastSeek.IsZero() || now.Sub(lastSeek) >= SeekEvery):
		st.Seek, st.Target = true, target
	}
	return st
}

const (
	echoWindow   = 15 * time.Second
	echoCapacity = 16
)

type publishedAnchor struct {
	trackID    int64
	playing    bool
	positionMs int64
	at         time.Time
}

// Syncer encapsulates the stateful playback synchronization rules: own-echo
// filtering, post-load grace window, medium-drift debounce, and seek cooldown.
type Syncer struct {
	lastSeek   time.Time
	driftCount int
	wasLoading bool
	published  []publishedAnchor
}

func (s *Syncer) Reset() {
	*s = Syncer{}
}

func (s *Syncer) ClearSeek() {
	s.lastSeek = time.Time{}
	s.driftCount = 0
}

func (s *Syncer) MarkSeek(now time.Time) {
	s.lastSeek = now
	s.driftCount = 0
}

func (s *Syncer) NotePublished(pb Playback, now time.Time) {
	if pb.Track == nil {
		return
	}
	cutoff := now.Add(-echoWindow)
	kept := s.published[:0]
	for _, p := range s.published {
		if p.at.After(cutoff) {
			kept = append(kept, p)
		}
	}
	kept = append(kept, publishedAnchor{
		trackID:    pb.Track.ID,
		playing:    pb.Playing,
		positionMs: pb.PositionMs,
		at:         now,
	})
	if len(kept) > echoCapacity {
		kept = kept[len(kept)-echoCapacity:]
	}
	s.published = kept
}

func (s *Syncer) ConsumeOwnEcho(pb *Playback, now time.Time) bool {
	if pb == nil || pb.Track == nil || len(s.published) == 0 {
		return false
	}
	cutoff := now.Add(-echoWindow)
	for i, p := range s.published {
		if p.at.Before(cutoff) {
			continue
		}
		if p.trackID == pb.Track.ID && p.playing == pb.Playing && p.positionMs == pb.PositionMs {
			s.published = append(s.published[:i], s.published[i+1:]...)
			return true
		}
	}
	return false
}

func (s *Syncer) Follow(pb *Playback, local Local, serverNow int64, now time.Time) Step {
	if s.wasLoading && !local.Loading {
		s.lastSeek = now
		s.driftCount = 0
	}
	s.wasLoading = local.Loading

	step := Plan(pb, local, serverNow, now, s.lastSeek)
	if step.Reload {
		s.ClearSeek()
		s.wasLoading = true
		return step
	}
	if !step.Seek || local.Loading {
		if !step.Seek {
			s.driftCount = 0
		}
		return step
	}
	drift := step.Target - local.Position
	if drift < 0 {
		drift = -drift
	}
	if drift <= HardDriftLimit {
		s.driftCount++
		if s.driftCount < 2 {
			step.Seek = false
			return step
		}
	}
	s.driftCount = 0
	return step
}
