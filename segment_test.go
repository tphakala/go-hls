package hls

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSegmentNameRoundTrip(t *testing.T) {
	t.Parallel()

	for _, seq := range []uint64{0, 1, 9, 10, 999, 1000, 1 << 32, math.MaxUint64} {
		name := SegmentName(seq)
		got, ok := ParseSegmentName(name)
		require.True(t, ok, "%q must parse", name)
		assert.Equal(t, seq, got)
	}
}

func TestParseSegmentNameRejectsJunk(t *testing.T) {
	t.Parallel()

	// The HTTP layer uses this as its only validation of a path element, so
	// anything that is not exactly a name this package emits must be refused.
	bad := []string{
		"", "segment.m4s", "segment", "0.m4s", "init.mp4",
		"segment-1.m4s", "segment+1.m4s", "segment 1.m4s",
		"segment1.ts", "segment1.m4s.m4s", "Segment1.m4s",
		"segment0x10.m4s", "../segment1.m4s", "segment1.m4s/../../etc",
		// One past uint64.
		"segment18446744073709551616.m4s",
	}
	for _, name := range bad {
		_, ok := ParseSegmentName(name)
		assert.False(t, ok, "%q must be rejected", name)
	}
}

// TestSegmentWindowPushLeavesPublishedSliceAlone pins the invariant the
// lock-free read side rests on. Stream hands the window's slices straight to
// playlist renders and segment lookups with no lock held, so if push ever
// went back to shifting headers down in place, a reader walking the previous
// slice would see segments change underneath it: a client could be served one
// segment's bytes under another's sequence number, and no test that only reads
// after writing would notice.
func TestSegmentWindowPushLeavesPublishedSliceAlone(t *testing.T) {
	t.Parallel()

	// More than the window keeps, so that the second round replaces all of it.
	const segments = 20
	w := newSegmentWindow(3, DefaultSegmentDuration)
	pushFrom := func(first uint64) {
		for i := range uint64(segments) {
			seq := first + i
			w.push(&Segment{Seq: seq, Data: []byte{byte(seq)}, Duration: DefaultSegmentDuration})
		}
	}
	pushFrom(0)

	// What a reader would be holding across the next cuts.
	published := w.served
	before := slices.Clone(published)
	require.Positive(t, before[0].Seq, "push must have dropped a segment, or it had nothing to shift")

	pushFrom(segments)

	assert.Equal(t, before, published, "a published window must be immutable once handed out")
}

// TestCeilSeconds pins EXT-X-TARGETDURATION to a true ceiling. Rounding to
// nearest would report a 2.4s bound as 2, which RFC 8216 tolerates on a
// rounding reading of section 4.3.3.1 but Apple's mediastreamvalidator treats
// as a segment overrunning its declared target.
func TestCeilSeconds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		d    time.Duration
		want int
	}{
		{"zero floors at one", 0, 1},
		{"sub-second floors at one", 300 * time.Millisecond, 1},
		{"exactly two seconds", 2 * time.Second, 2},
		{"just over two rounds up", 2001 * time.Millisecond, 3},
		{"well under three still rounds up", 2400 * time.Millisecond, 3},
		{"exactly ten", 10 * time.Second, 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ceilSeconds(tt.d))
		})
	}
}

func TestSampleClockIsExactAcrossManyConversions(t *testing.T) {
	t.Parallel()

	// 1024 samples at 48 kHz is 21.333... ms, which no integer number of
	// nanoseconds represents. Summing many of them is where a lost remainder
	// would show up.
	c := sampleClock{rate: testRate}
	const frames = 100_000
	var total time.Duration
	for range frames {
		total += c.advance(aacFrame)
	}

	want := time.Duration(frames) * aacFrame * time.Second / testRate
	assert.Equal(t, want, total)
}

// TestWindowExposesNoSpareCapacity pins that push allocates the exact length.
//
// With spare capacity, a caller's append would write into slots the array still
// owns, which is the array a concurrent reader is walking. Nothing in the tree
// appends to a published slice today, and that is the point: the first caller
// that does must get its own storage rather than silently reach into a published
// window.
func TestWindowExposesNoSpareCapacity(t *testing.T) {
	t.Parallel()

	w := newSegmentWindow(4, DefaultSegmentDuration)
	w.push(&Segment{Seq: 0})
	w.push(&Segment{Seq: 1})

	for name, published := range map[string][]Segment{"served": w.served, "listed": w.listed} {
		require.Len(t, published, 2, "%s is deliberately left short of the window size", name)
		assert.Equal(t, len(published), cap(published),
			"%s must not hand out capacity into the window's own array", name)
	}
}

// windowSources are streams that differ in how many segments it takes to keep
// three target durations listed. kept is how much audio has to follow a segment
// before the stream drops it. feed calls write once per piece of audio, with its
// length in samples and how much audio was lost before it.
var windowSources = []struct {
	name         string
	config       Config
	frameSamples int
	kept         time.Duration
	feed         func(write func(samples int, lost time.Duration))
}{
	{"steady", Config{}, aacFrame, 28 * time.Second, func(write func(int, time.Duration)) {
		for range 600 {
			write(testRate/10, 0)
		}
	}},
	// Segments of exactly the target duration, so that three are just enough.
	{"window of one", Config{WindowSize: 1}, testRate / 50, 20 * time.Second, func(write func(int, time.Duration)) {
		for range 600 {
			write(testRate/10, 0)
		}
	}},
	{"shortest segments", Config{SegmentDuration: MinSegmentDuration}, aacFrame, 6400 * time.Millisecond, func(write func(int, time.Duration)) {
		for range 1000 {
			write(aacFrame, 0)
		}
	}},
	// Every break cuts a segment short, down to a single access unit.
	{"breaks at random", Config{}, aacFrame, 28 * time.Second, func(write func(int, time.Duration)) {
		rnd := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a fixed seed keeps the run repeatable
		for range 5000 {
			var lost time.Duration
			if rnd.IntN(3) == 0 {
				lost = DefaultSegmentDuration
			}
			write(aacFrame*(1+rnd.IntN(8)), lost)
		}
	}},
	{"breaks for a while", Config{}, aacFrame, 28 * time.Second, func(write func(int, time.Duration)) {
		for i := range 3000 {
			var lost time.Duration
			if i >= 1000 && i < 1400 {
				lost = DefaultSegmentDuration
			}
			write(aacFrame, lost)
		}
	}},
}

// forEachCut feeds every one of windowSources to a stream of its own. It calls
// start with the stream and the kept duration of the source, and the function start
// returns with the view that each cut publishes.
func forEachCut(t *testing.T, start func(t *testing.T, s *Stream, kept time.Duration) (onCut func(*view))) {
	t.Helper()
	for i := range windowSources {
		src := &windowSources[i]
		t.Run(src.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStreamWithConfig(t, &fakeCodecOptions{frameSizes: []int{src.frameSamples}}, src.config)
			onCut := start(t, s, src.kept)
			at, cuts := testEpoch, uint64(0)
			src.feed(func(samples int, lost time.Duration) {
				at = at.Add(lost)
				writeSamples(t, s, samples, at)
				at = at.Add(time.Duration(samples) * time.Second / testRate)
				if v := s.view.Load(); v.nextSeq > cuts {
					cuts++
					require.Equal(t, cuts, v.nextSeq, "a write must not cut twice, or a playlist goes unchecked")
					onCut(v)
				}
			})
			require.Positive(t, s.view.Load().served[0].Seq, "the run must be long enough to drop a segment")
		})
	}
}

func totalDuration(segments []Segment) (sum time.Duration) {
	for i := range segments {
		sum += segments[i].Duration
	}
	return sum
}

// TestPlaylistKeepsThreeTargetDurations: RFC 8216 section 6.2.2 forbids removing
// a segment if that leaves less than three target durations in the playlist.
func TestPlaylistKeepsThreeTargetDurations(t *testing.T) {
	t.Parallel()

	forEachCut(t, func(t *testing.T, s *Stream, _ time.Duration) func(*view) {
		t.Helper()
		size := s.segments.size
		required := 3 * time.Duration(s.targetDuration) * time.Second
		return func(v *view) {
			if v.listed[0].Seq > 0 {
				require.GreaterOrEqual(t, len(v.listed), size)
				require.GreaterOrEqual(t, totalDuration(v.listed), required)
			}
			// Without its oldest segment the list would be too short, so it also
			// shrinks again after a run of short segments.
			rest := v.listed[1:]
			require.True(t, len(rest) < size || totalDuration(rest) < required, "%d segments listed", len(v.listed))
		}
	})
}

// TestSegmentOutlivesThePlaylist: RFC 8216 section 6.2.2 keeps a segment
// available after it leaves the playlist, for its own duration plus that of the
// longest playlist that listed it.
func TestSegmentOutlivesThePlaylist(t *testing.T) {
	t.Parallel()

	forEachCut(t, func(t *testing.T, s *Stream, kept time.Duration) func(*view) {
		t.Helper()
		var (
			now    time.Duration // the audio cut so far
			owed   = map[uint64]time.Duration{}
			left   = map[uint64]time.Duration{} // when a segment left the playlist
			oldest uint64                       // the first one not known to be gone
		)
		return func(v *view) {
			now += v.listed[len(v.listed)-1].Duration
			listed := totalDuration(v.listed)
			for seq := oldest; seq < v.nextSeq; seq++ {
				seg, ok := s.Segment(seq)
				if ok && seq >= v.listed[0].Seq {
					owed[seq] = max(owed[seq], seg.Duration+listed)
					continue
				}
				if _, seen := left[seq]; !seen {
					left[seq] = now
				}
				if !ok {
					// One segment more, because audio can arrive that much at once.
					require.GreaterOrEqual(t, now-left[seq], owed[seq]+s.maxSegmentDuration, "segment %d", seq)
					oldest = seq + 1
				}
			}
			require.Less(t, totalDuration(v.served), kept+s.maxSegmentDuration, "memory must stay bounded")
		}
	})
}
