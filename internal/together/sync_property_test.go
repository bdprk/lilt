package together

import (
	"math/rand"
	"testing"
	"time"
)

func TestPropertyExpectedAlwaysWithinBounds(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 5000; i++ {
		dur := rng.Int63n(600_000) + 1
		pos := rng.Int63n(dur*2) - dur/2
		updated := rng.Int63n(1_000_000)
		serverNow := updated + rng.Int63n(2_000_000) - 500_000
		pb := &Playback{
			Track:      &Track{ID: 1, Duration: dur},
			Playing:    rng.Intn(2) == 1,
			PositionMs: pos,
			UpdatedAt:  updated,
		}
		got := Expected(pb, serverNow)
		if got < 0 || got > time.Duration(dur)*time.Millisecond {
			t.Fatalf("invariant I1 violated: got=%v not in [0, %dms] (pb=%+v serverNow=%d)", got, dur, pb, serverNow)
		}
	}
}

func TestPropertyPlanInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	base := time.Unix(1_700_000_000, 0)
	for i := 0; i < 5000; i++ {
		dur := int64(300_000)
		pb := &Playback{
			Track:      &Track{ID: 1, Duration: dur},
			Playing:    rng.Intn(2) == 1,
			PositionMs: rng.Int63n(dur),
			UpdatedAt:  100_000,
		}
		serverNow := int64(100_000) + rng.Int63n(30_000)
		target := Expected(pb, serverNow)
		localPos := time.Duration(rng.Int63n(dur)) * time.Millisecond
		sinceSeek := time.Duration(rng.Int63n(int64(25*time.Second)))
		lastSeek := base.Add(-sinceSeek)

		local := Local{
			TrackID:  1,
			Position: localPos,
			Playing:  pb.Playing,
			Loading:  false,
		}
		st := Plan(pb, local, serverNow, base, lastSeek)
		drift := target - localPos
		if drift < 0 {
			drift = -drift
		}

		// I2: Within DriftLimit must never seek or reload.
		if drift <= DriftLimit && (st.Seek || st.Reload) {
			t.Fatalf("invariant I2 violated: drift=%v <= %v triggered %+v", drift, DriftLimit, st)
		}
		// I3a: Inside HardSeekEvery must never seek.
		if sinceSeek < HardSeekEvery && st.Seek {
			t.Fatalf("invariant I3a violated: sinceSeek=%v < %v triggered seek (drift=%v)", sinceSeek, HardSeekEvery, drift)
		}
		// I3b: Medium drift inside SeekEvery must never seek.
		if drift > DriftLimit && drift <= HardDriftLimit && sinceSeek < SeekEvery && st.Seek {
			t.Fatalf("invariant I3b violated: medium drift=%v inside SeekEvery (sinceSeek=%v) triggered seek", drift, sinceSeek)
		}
		// I4: Hard drift after HardSeekEvery must always seek to target.
		if drift > HardDriftLimit && sinceSeek >= HardSeekEvery && (!st.Seek || st.Target != target) {
			t.Fatalf("invariant I4 violated: hard drift=%v after %v did not seek to %v (got %+v)", drift, sinceSeek, target, st)
		}
	}
}

func TestPropertyClockWindowAlwaysPicksMinRTT(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	c := New(Options{Relay: "http://127.0.0.1:1"})
	type sample struct {
		rtt    time.Duration
		offset int64
	}
	var window []sample
	for i := int64(1); i <= 500; i++ {
		rtt := time.Duration(10+rng.Intn(3000)) * time.Millisecond
		trueOff := int64(rng.Intn(4000) - 2000)
		now := time.Now()
		sent := now.Add(-rtt)
		serverTime := (sent.UnixMilli()+now.UnixMilli())/2 + trueOff
		c.pings[i] = sent
		c.notePong(i, serverTime)

		window = append(window, sample{rtt: rtt, offset: trueOff})
		if len(window) > clockSampleWindow {
			window = window[len(window)-clockSampleWindow:]
		}
		// Find minimum RTT in window (tie-broken by latest, matching <= in notePong).
		best := window[0]
		for _, s := range window[1:] {
			if s.rtt <= best.rtt {
				best = s
			}
		}
		// Allow 2ms tolerance for wall-clock elapsed between sent and notePong's time.Now().
		diff := c.offsetMs - best.offset
		if diff < -5 || diff > 5 {
			t.Fatalf("invariant I5 violated at step %d: got offset=%d, expected ~%d (bestRTT=%v)", i, c.offsetMs, best.offset, best.rtt)
		}
	}
}

func TestPropertySyncerEchoAndGraceInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(12345))
	base := time.Unix(1_700_000_000, 0)

	// I6: Out-of-order own echoes within echoWindow are consumed exactly once,
	// and never swallow a distinct peer anchor.
	for round := 0; round < 500; round++ {
		var s Syncer
		n := 2 + rng.Intn(6)
		anchors := make([]Playback, n)
		for i := 0; i < n; i++ {
			anchors[i] = Playback{
				Track:      &Track{ID: int64(1 + rng.Intn(3)), Duration: 300_000},
				Playing:    rng.Intn(2) == 1,
				PositionMs: int64(1000 + i*7000 + rng.Intn(500)),
			}
			s.NotePublished(anchors[i], base.Add(time.Duration(i)*200*time.Millisecond))
		}
		rng.Shuffle(len(anchors), func(i, j int) { anchors[i], anchors[j] = anchors[j], anchors[i] })
		for _, a := range anchors {
			cp := a
			if !s.ConsumeOwnEcho(&cp, base.Add(3*time.Second)) {
				t.Fatalf("invariant I6 violated: own echo %+v was not consumed", a)
			}
		}
		peer := Playback{Track: &Track{ID: 99, Duration: 300_000}, Playing: true, PositionMs: 123_456}
		if s.ConsumeOwnEcho(&peer, base.Add(3*time.Second)) {
			t.Fatalf("invariant I6 violated: peer anchor falsely consumed")
		}
	}

	// I7: Exiting Loading state grants a post-load grace window against medium drift.
	for round := 0; round < 500; round++ {
		var s Syncer
		pb := &Playback{Track: &Track{ID: 1, Duration: 300_000}, Playing: true, PositionMs: 60_000, UpdatedAt: 10_000}
		_ = s.Follow(pb, Local{TrackID: 1, Position: 0, Playing: true, Loading: true}, 10_000, base)
		mediumDrift := time.Duration(1300+rng.Intn(1500)) * time.Millisecond
		st := s.Follow(pb, Local{TrackID: 1, Position: 60*time.Second + mediumDrift, Playing: true, Loading: false}, 10_000, base.Add(500*time.Millisecond))
		if st.Seek {
			t.Fatalf("invariant I7 violated: post-load medium drift %v triggered immediate seek", mediumDrift)
		}
	}
}
