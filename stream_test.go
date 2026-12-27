package hls

import (
	"bytes"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	m4a "github.com/tphakala/go-m4a"
)

const (
	testRate     = 48000
	testChannels = 1
	testBitrate  = 128
	aacFrame     = 1024

	// testWideWindow is a playlist window nothing scrolls out of, for tests that
	// assert over every segment a run produced.
	testWideWindow = MaxWindowSize
)

// testEpoch is a fixed wall-clock origin so PDT assertions are exact.
var testEpoch = time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)

// newTestStream builds a stream over a fixed-frame fake codec, with the default
// playlist window.
func newTestStream(t *testing.T, opts *fakeCodecOptions) *Stream {
	t.Helper()
	return newTestStreamWithWindow(t, opts, 0)
}

// newTestStreamWithWindow builds a stream whose playlist lists at least
// windowSize segments; zero selects DefaultWindowSize.
//
// It exists so that a test needing a window nothing scrolls out of configures
// one, rather than replacing s.segments after New. Replacing it works today but
// swaps the window a snapshot was already published from without republishing,
// which is exactly the unpublished-mutation shape
// TestPlaylistSnapshotNeverGoesStale exists to forbid.
func newTestStreamWithWindow(t *testing.T, opts *fakeCodecOptions, windowSize int) *Stream {
	t.Helper()
	return newTestStreamWithConfig(t, opts, Config{BitrateKbps: testBitrate, WindowSize: windowSize})
}

// newTestStreamWithConfig builds a stream from cfg over a fake codec, at the
// test rate and channel count.
func newTestStreamWithConfig(t *testing.T, opts *fakeCodecOptions, cfg Config) *Stream {
	t.Helper()
	cfg.Codec = newFakeCodec(opts)
	cfg.SampleRate, cfg.Channels = testRate, testChannels
	s, err := New(&cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// writeSamples feeds n samples timed from the stream's own sample clock, which
// is what a well-behaved source does.
func writeSamples(t *testing.T, s *Stream, n int, at time.Time) {
	t.Helper()
	require.NoError(t, s.Write(silence(n, testChannels), at))
}

// sampleTime returns the wall-clock time of sample n after testEpoch.
func sampleTime(n int) time.Time {
	return testEpoch.Add(time.Duration(n) * time.Second / testRate)
}

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()

	valid := Config{
		Codec:       newFakeCodec(&fakeCodecOptions{}),
		SampleRate:  testRate,
		Channels:    testChannels,
		BitrateKbps: testBitrate,
	}

	tests := []struct {
		name   string
		mutate func(*Config)
		errMsg string
	}{
		{"zero codec", func(c *Config) { c.Codec = Codec{} }, "codec is not set"},
		{"zero sample rate", func(c *Config) { c.SampleRate = 0 }, "sample rate must be positive"},
		{"negative sample rate", func(c *Config) { c.SampleRate = -1 }, "sample rate must be positive"},
		{"sample rate above the ceiling", func(c *Config) { c.SampleRate = MaxSampleRate + 1 }, "sample rate 1048576 exceeds the maximum"},
		{"three channels", func(c *Config) { c.Channels = 3 }, "channel count must be 1 or 2"},
		{"zero channels", func(c *Config) { c.Channels = 0 }, "channel count must be 1 or 2"},
		{"negative bitrate", func(c *Config) { c.BitrateKbps = -1 }, "bitrate must not be negative"},
		{"negative segment duration", func(c *Config) { c.SegmentDuration = -time.Second }, "below the minimum"},
		{"segment duration below the floor", func(c *Config) { c.SegmentDuration = time.Millisecond }, "below the minimum"},
		{"segment duration above the ceiling", func(c *Config) { c.SegmentDuration = time.Hour }, "exceeds the maximum"},
		{"negative window", func(c *Config) { c.WindowSize = -1 }, "window size must not be negative"},
		{"window above the ceiling", func(c *Config) { c.WindowSize = MaxWindowSize + 1 }, "window size 1001 exceeds the maximum"},
		{"negative stall gap", func(c *Config) { c.MaxStallGap = -time.Second }, "max stall gap must not be negative"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := valid
			tt.mutate(&cfg)
			s, err := New(&cfg)
			require.Error(t, err)
			assert.Nil(t, s)
			assert.Contains(t, err.Error(), tt.errMsg)
		})
	}
}

func TestNewClosesEncoderWhenContainerSetupFails(t *testing.T) {
	t.Parallel()

	var enc *fakeEncoder
	codec := newFakeCodec(&fakeCodecOptions{captured: &enc})
	// Fail the container configuration, which happens after the encoder has
	// already been constructed and so is the path that would leak it.
	codec.WriterConfig = func(_ EncoderConfig, _ FrameEncoder) (m4a.WriterConfig, error) {
		return m4a.WriterConfig{}, errFakeEncoder
	}

	_, err := New(&Config{Codec: codec, SampleRate: testRate, Channels: testChannels, BitrateKbps: testBitrate})
	require.Error(t, err)
	require.NotNil(t, enc)
	assert.Equal(t, 1, enc.closes, "encoder must be closed when the stream cannot be built")
}

func TestSegmentsCutOnAccessUnitBoundaries(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	// Six seconds of audio at the default two-second target.
	const total = testRate * 6
	writeSamples(t, s, total, testEpoch)

	segs := s.segments.listed
	require.NotEmpty(t, segs)

	target := s.targetSamples
	for i := range segs {
		// A segment is cut before the next access unit would take it past the
		// target, so it never exceeds the target and is never more than one
		// access unit short of it. Never exceeding matters: the playlist
		// advertises the target as EXT-X-TARGETDURATION, and Apple's
		// validator treats that as an absolute ceiling.
		assert.LessOrEqual(t, segs[i].Samples, target,
			"segment %d exceeds the advertised target duration", segs[i].Seq)
		assert.Greater(t, segs[i].Samples, target-aacFrame,
			"segment %d is more than one access unit short", segs[i].Seq)
		assert.Zero(t, segs[i].Samples%aacFrame,
			"segment %d does not land on an access-unit boundary", segs[i].Seq)
	}
}

func TestDurationsAccumulateWithoutDrift(t *testing.T) {
	t.Parallel()

	// A window large enough to retain every segment produced below, so the
	// sum can be checked against the total sample count.
	s := newTestStreamWithWindow(t, &fakeCodecOptions{
		frameSizes: []int{aacFrame},
	}, testWideWindow)

	const total = testRate * 600 // ten minutes
	writeSamples(t, s, total, testEpoch)

	var sumSamples int
	var sumDuration time.Duration
	for _, seg := range s.segments.listed {
		sumSamples += seg.Samples
		sumDuration += seg.Duration
	}

	// The exact duration of the samples actually segmented. Any per-segment
	// truncation would make the sum fall short of this.
	want := time.Duration(sumSamples) * time.Second / testRate
	assert.Equal(t, want, sumDuration,
		"segment durations must sum to the exact duration of their samples")
}

func TestProgramDateTimeTracksTheSampleTimeline(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	writeSamples(t, s, testRate*10, testEpoch)

	segs := s.segments.listed
	require.Greater(t, len(segs), 1)

	assert.Equal(t, testEpoch, segs[0].PDT, "the first segment starts at the epoch")

	var elapsed time.Duration
	for _, seg := range segs {
		assert.Equal(t, testEpoch.Add(elapsed), seg.PDT,
			"segment %d PDT must equal the epoch plus every preceding duration", seg.Seq)
		elapsed += seg.Duration
	}
}

func TestSourceStallDeclaresDiscontinuityAndReanchorsPDT(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	// Four seconds of well-behaved audio.
	const before = testRate * 4
	writeSamples(t, s, before, testEpoch)

	// The source drops out for five seconds, then resumes. Its frames carry
	// real capture times, so the resume timestamp is five seconds beyond
	// where the sample clock expected it.
	resume := sampleTime(before).Add(5 * time.Second)
	writeSamples(t, s, testRate*4, resume)

	segs := s.segments.listed
	var breakIdx = -1
	for i := range segs {
		if segs[i].Discontinuity {
			breakIdx = i
			break
		}
	}
	require.NotEqual(t, -1, breakIdx, "a stall longer than MaxStallGap must mark a discontinuity")

	assert.Equal(t, resume, segs[breakIdx].PDT,
		"the segment after a stall must be re-anchored to the resume time, not to the sample clock")

	// RFC 8216 section 6.2.1: a segment preceded by EXT-X-DISCONTINUITY has
	// the predecessor's discontinuity sequence number plus one. Numbering it
	// with the predecessor's value would make the number a client computes for
	// this segment change once the earlier ones scroll out of the window.
	require.Positive(t, breakIdx, "the break must not be the first listed segment for this check")
	assert.Equal(t, uint64(0), segs[breakIdx-1].DiscontinuitySeq,
		"segments before the break carry zero")
	assert.Equal(t, uint64(1), segs[breakIdx].DiscontinuitySeq,
		"the segment carrying the break counts it")
	require.Less(t, breakIdx+1, len(segs), "expected a segment after the break")
	assert.Equal(t, uint64(1), segs[breakIdx+1].DiscontinuitySeq,
		"later segments keep the same number until the next break")

	assert.Contains(t, s.Playlist(), "#EXT-X-DISCONTINUITY\n")
}

func TestJitterBelowThresholdIsAbsorbed(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	// Feed in chunks whose timestamps wobble by a few milliseconds, well
	// inside the default one-second threshold. None of it should break the
	// timeline.
	const chunk = testRate / 10
	wobble := []time.Duration{0, 3 * time.Millisecond, -2 * time.Millisecond, 5 * time.Millisecond}
	for i := range 100 {
		at := sampleTime(i * chunk).Add(wobble[i%len(wobble)])
		writeSamples(t, s, chunk, at)
	}

	for _, seg := range s.segments.listed {
		assert.False(t, seg.Discontinuity,
			"ordinary jitter must not break the timeline (segment %d)", seg.Seq)
	}
	assert.NotContains(t, s.Playlist(), "#EXT-X-DISCONTINUITY\n")
}

func TestSegmentWindowEvictsOldestAndAdvancesMediaSequence(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	// Far more than the 28 seconds a default stream keeps.
	writeSamples(t, s, testRate*60, testEpoch)

	segs := s.segments.listed
	require.Len(t, segs, DefaultWindowSize)

	oldest := segs[0].Seq
	assert.Positive(t, oldest, "early segments must have left the playlist")
	assert.Equal(t, oldest, s.segments.mediaSequence())

	_, ok := s.Segment(oldest)
	assert.True(t, ok, "the oldest listed segment must be servable")

	_, ok = s.Segment(oldest - 1)
	assert.True(t, ok, "a segment must stay servable for a while after it leaves the playlist")

	_, ok = s.Segment(0)
	assert.False(t, ok, "a segment that left long ago must be gone")
	assert.Len(t, s.view.Load().served, 15, "this is what decides how much memory a default stream takes")

	assert.Contains(t, s.Playlist(), "#EXT-X-MEDIA-SEQUENCE:"+strconv.FormatUint(oldest, 10))
}

func TestPartialAccessUnitIsBufferedNotEmitted(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	// Less than one access unit of audio.
	writeSamples(t, s, aacFrame-1, testEpoch)

	assert.Empty(t, s.segments.listed, "a partial access unit must not produce a segment")
	assert.False(t, s.Ready(1))
	assert.Zero(t, s.pendingSamples)
}

func TestWriteRejectsMisalignedPCM(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{})

	err := s.Write(make([]byte, 3), testEpoch) // 3 bytes is 1.5 mono samples
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a multiple")
}

func TestWriteAfterCloseFails(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{})
	require.NoError(t, s.Close())

	err := s.Write(silence(aacFrame, testChannels), testEpoch)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrClosed)
}

func TestCloseFlushesTailAndEndsPlaylist(t *testing.T) {
	t.Parallel()

	var enc *fakeEncoder
	s := newTestStream(t, &fakeCodecOptions{
		frameSizes:  []int{aacFrame},
		tailSamples: aacFrame,
		captured:    &enc,
	})

	// Half a segment's worth, so nothing has been cut yet.
	writeSamples(t, s, testRate, testEpoch)
	require.Empty(t, s.segments.listed)

	require.NoError(t, s.Close())

	assert.NotEmpty(t, s.segments.listed, "Close must publish the buffered audio as a final segment")
	require.NotNil(t, enc)
	assert.Equal(t, 1, enc.closes, "Close must release the encoder")

	playlist := s.Playlist()
	assert.Contains(t, playlist, "#EXT-X-ENDLIST", "a closed stream must stop clients polling")
}

func TestCloseIsIdempotent(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{})
	require.NoError(t, s.Close())
	require.NoError(t, s.Close(), "closing twice must not error")
}

func TestEncoderFailurePropagates(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}, failAfter: 2})

	err := s.Write(silence(testRate, testChannels), testEpoch)
	require.Error(t, err)
	assert.ErrorIs(t, err, errFakeEncoder)
}

// TestCodecNeutrality is the structural check that nothing in the muxer
// assumes AAC-LC's shape. The codec here has variable frame sizes that are not
// 1024 and no priming delay at all, which is exactly what a hardcoded frame
// size or an assumed non-zero encoder delay would trip over.
func TestCodecNeutrality(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{
		name:       "variable",
		frameSizes: []int{4096, 2048, 512, 4096},
		delay:      0,
		// Declared as variable: the muxer must record each unit's own
		// duration rather than a fragment-wide default.
	}, testWideWindow)

	writeSamples(t, s, testRate*10, testEpoch)

	segs := s.segments.listed
	require.NotEmpty(t, segs)

	const largestFrame = 4096
	target := s.targetSamples
	var sumSamples int
	for _, seg := range segs {
		// Same invariant as the fixed-frame case, and it must hold with
		// irregular frame sizes too: never over the advertised target, and
		// never more than the largest frame short of it.
		assert.LessOrEqual(t, seg.Samples, target)
		assert.Greater(t, seg.Samples, target-largestFrame)
		sumSamples += seg.Samples
	}

	// The timeline must still be exact with irregular frame sizes.
	var sumDuration time.Duration
	for _, seg := range segs {
		sumDuration += seg.Duration
	}
	assert.Equal(t, time.Duration(sumSamples)*time.Second/testRate, sumDuration)
}

func TestInitSegmentIsStableAndNonEmpty(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{})

	init := s.InitSegment()
	require.NotEmpty(t, init, "the init segment must carry the moov the player needs")
	assert.Same(t, &init[0], &s.InitSegment()[0], "the init segment is fixed for the life of the stream")

	// It must be a real ISO-BMFF init segment: ftyp first, then moov.
	assert.Contains(t, string(init[:16]), "ftyp")
	assert.Contains(t, string(init), "moov")
}

func TestAccessUnitsAreCopiedNotAliased(t *testing.T) {
	t.Parallel()

	// The fake encoder reuses one scratch buffer and stamps every sample of
	// each access unit with a distinct byte, recording the stamps it used. If
	// the muxer retained the borrowed slice instead of relying on go-m4a to
	// copy it, every unit in the segment would carry the LAST unit's stamp.
	//
	// Counting distinct bytes would not detect that: the styp/moof/trun
	// headers alone contribute dozens of distinct values, so any threshold low
	// enough to state is far below the container's own noise. The check has to
	// be against what the encoder actually emitted, per unit.
	var enc *fakeEncoder
	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}, captured: &enc})

	writeSamples(t, s, testRate*2+aacFrame, testEpoch)

	segs := s.segments.listed
	require.NotEmpty(t, segs)
	require.NotNil(t, enc)

	seg := segs[0]
	unitsInSegment := seg.Samples / aacFrame
	require.GreaterOrEqual(t, len(enc.stamps), unitsInSegment)

	// Each access unit occupies aacFrame*fakeAUBytesPerSample bytes of mdat,
	// laid end to end. Find the payload by locating the first unit's run, then
	// verify every subsequent unit carries its OWN stamp at its own offset.
	unitBytes := aacFrame * fakeAUBytesPerSample
	first := bytes.Repeat([]byte{enc.stamps[0]}, unitBytes)
	start := bytes.Index(seg.Data, first)
	require.GreaterOrEqual(t, start, 0, "first access unit not found intact in the segment payload")

	for i := range unitsInSegment {
		want := bytes.Repeat([]byte{enc.stamps[i]}, unitBytes)
		got := seg.Data[start+i*unitBytes : start+(i+1)*unitBytes]
		assert.Equal(t, want, got,
			"access unit %d carries the wrong bytes; the muxer aliased the encoder's scratch buffer", i)
	}
}

// TestConcurrentWriteAndServe runs the readers against a writer under -race,
// which is the only mechanism that can catch a FUTURE write into a published
// window; the unit tests can only pin the implementation as it stands.
//
// What makes it able to detect that is the readers running until the writer is
// done rather than for a fixed count. Established by reverting push to its old
// in-place shift: with a fixed count the readers retired long before the writer,
// left the interesting cuts unobserved, and the revert survived twenty runs;
// with the unbounded loop it is caught. The segments are the shortest possible
// because a shift writes into a published array only once a cut drops a segment,
// which the run has to reach early enough to leave many such cuts.
func TestConcurrentWriteAndServe(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithConfig(t, &fakeCodecOptions{frameSizes: []int{aacFrame}},
		Config{SegmentDuration: MinSegmentDuration})

	var wg sync.WaitGroup
	const chunks = 200
	const chunk = testRate / 10
	done := make(chan struct{})

	wg.Go(func() {
		defer close(done)
		for i := range chunks {
			if err := s.Write(silence(chunk, testChannels), sampleTime(i*chunk)); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
	})

	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				// These readers spin for the writer's whole run, so yield
				// rather than monopolise a core on a small CI runner.
				runtime.Gosched()
				// Read the segment payloads, not just the counts: Playlist and
				// Ready never touch a window element, so Segment is the only
				// call here that a mutated header could be observed through.
				stats := s.Stats()
				for seq := range stats.Segments {
					if seg, ok := s.Segment(seq); ok {
						_ = len(seg.Data)
					}
				}
				_ = s.Playlist()
				_ = s.InitSegment()
				_ = s.Ready(1)
			}
		})
	}

	wg.Wait()

	_, ok := s.Segment(0)
	assert.False(t, ok, "the run must have dropped segments, or nothing could have been shifted")
}

// TestPlaylistSnapshotNeverGoesStale pins the discipline the lock-free read side
// costs. The playlist is now rendered when a segment is cut rather than when it
// is asked for, so a future path that changes the window without calling
// publishView would serve a playlist that is missing that segment, for as long
// as the stream runs, while every other playlist assertion in this file kept
// passing: they all read the same stale snapshot and would agree with each
// other about it.
func TestPlaylistSnapshotNeverGoesStale(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{
		frameSizes:  []int{aacFrame},
		tailSamples: aacFrame,
	})

	// Quarter-second chunks, so cuts land inside the run rather than only at
	// its edges, and enough of them to scroll the window well past its size.
	// Scrolling matters: until a segment leaves the playlist, Retained is just
	// nextSeq, so the assertions below would agree for the wrong reason.
	const chunk = testRate / 4
	const chunks = 80
	for i := range chunks {
		writeSamples(t, s, chunk, sampleTime(i*chunk))
		requireSnapshotMatchesWindow(t, s, i)
	}
	require.Greater(t, s.nextSeq, uint64(s.segments.size),
		"the window must have scrolled, or Retained went untested")

	// A stall re-anchors the timeline and cuts through a second path into
	// cutSegment, which has its own publish to get wrong.
	stall := sampleTime(chunks * chunk).Add(10 * time.Second)
	require.NoError(t, s.Write(silence(chunk, testChannels), stall))
	requireSnapshotMatchesWindow(t, s, chunks)

	require.NoError(t, s.Close())
	requireSnapshotMatchesWindow(t, s, chunks+1)
	assert.Contains(t, s.Playlist(), "#EXT-X-ENDLIST", "a closed stream must stop clients polling")
}

// requireSnapshotMatchesWindow asserts that every field a reader can see equals
// what the stream's own state says it should be.
//
// It checks all five, not just the playlist, because the three counters are
// exactly the fields cutSegment settles AFTER pushing the segment. Asserting
// only the playlist and Retained would pass against a publish hoisted above
// those updates, which is a way to get the snapshot wrong that no amount of
// playlist comparison detects.
//
// It reads the stream's fields without the mutex, so callers must have no
// concurrent writer. That holds for its only caller and would be a hard data
// race in a test shaped like TestConcurrentWriteAndServe.
func requireSnapshotMatchesWindow(t *testing.T, s *Stream, step int) {
	t.Helper()

	stats := s.Stats()
	require.Equal(t, renderPlaylist(s.segments, s.targetDuration, s.closed), s.Playlist(),
		"the snapshot must equal a fresh render of the window at step %d", step)
	require.Equal(t, len(s.segments.listed), stats.Retained, "Retained at step %d", step)
	require.Equal(t, s.nextSeq, stats.Segments, "Segments at step %d", step)
	require.Equal(t, s.discontinuities, stats.Discontinuities, "Discontinuities at step %d", step)
	require.Equal(t, s.lastSegmentPDT, stats.LastSegmentPDT, "LastSegmentPDT at step %d", step)
}

// TestCloseWithNoPendingAudioEndsPlaylist covers the one path on which Close's
// own publish is the only one: a stream with nothing buffered to cut.
//
// Every other ENDLIST assertion in this file closes a stream that still has
// audio to cut, so each of them would also pass if the tag came from somewhere
// in the cut path. This one cannot: there is nothing to cut, so Close's own
// publish is the only thing that can end the playlist. Without a test here, a
// stream closed on a segment boundary, or one that never received audio, would
// serve a playlist that never ends and a client that polls it forever.
func TestCloseWithNoPendingAudioEndsPlaylist(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	require.NoError(t, s.Close())

	assert.Contains(t, s.Playlist(), "#EXT-X-ENDLIST",
		"a stream closed with nothing buffered must still stop advertising itself as live")
}

// TestCloseDoesNotEndThePlaylistBeforeTheFinalSegment pins the reason
// publishView takes an explicit ended flag rather than reading s.closed.
//
// Close sets s.closed first, so that a racing Write is refused and a second
// Close cannot re-enter a codec that just panicked. A cut triggered by the
// flush therefore runs with s.closed already true, and rendering the tag from
// that would publish a terminated playlist that omits the segment the flush is
// producing. A client honouring EXT-X-ENDLIST stops there and never fetches it.
//
// The bad state is transient, so asserting on the final playlist proves
// nothing: by the time Close returns, both the mid-flush cut and Close's own
// publish have happened and the result is correct either way. The flush hook is
// what makes the intermediate instant observable, and it can call Playlist from
// inside the muxer's own critical section precisely because the read side no
// longer takes the lock.
func TestCloseDoesNotEndThePlaylistBeforeTheFinalSegment(t *testing.T) {
	t.Parallel()

	var s *Stream
	var duringFlush string
	opts := &fakeCodecOptions{
		frameSizes:  []int{aacFrame},
		tailSamples: aacFrame,
	}
	// Runs after the tail unit has forced its cut, and therefore after that
	// cut has published a snapshot.
	opts.flushHook = func() { duringFlush = s.Playlist() }
	s = newTestStream(t, opts)

	// Fill the segment in progress to within one access unit of the target, so
	// that the flushed tail overflows it and forces a cut from inside Close.
	writeSamples(t, s, s.targetSamples, testEpoch)
	require.Positive(t, s.pendingSamples, "the flush must have a partial segment to overflow")

	require.NoError(t, s.Close())

	require.NotEmpty(t, duringFlush, "the flush hook must have run")
	require.Contains(t, duringFlush, "#EXTINF", "the tail must have forced a cut during the flush")
	assert.NotContains(t, duringFlush, "#EXT-X-ENDLIST",
		"the playlist must not declare the stream over while the flush is still producing segments")

	// And the finished playlist is complete and terminated.
	playlist := s.Playlist()
	require.Contains(t, playlist, "#EXT-X-ENDLIST")
	assert.Equal(t, len(s.segments.listed), strings.Count(playlist, "#EXTINF"),
		"the ended playlist must advertise every listed segment")
}

func TestPlaylistBeforeAnySegment(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{})
	playlist := s.Playlist()

	// A player polling during the first segment must still learn the init
	// segment, and must not be told the stream has ended.
	assert.Contains(t, playlist, "#EXTM3U")
	assert.Contains(t, playlist, "#EXT-X-VERSION:7")
	assert.Contains(t, playlist, `#EXT-X-MAP:URI="init.mp4"`)
	assert.Contains(t, playlist, "#EXT-X-TARGETDURATION:")
	assert.NotContains(t, playlist, "#EXTINF")
	assert.NotContains(t, playlist, "#EXT-X-ENDLIST")

	// A zero target duration is rejected outright by players.
	assert.NotContains(t, playlist, "#EXT-X-TARGETDURATION:0")
}

func TestPlaylistHasNoCodecsAttribute(t *testing.T) {
	t.Parallel()

	// CODECS belongs to EXT-X-STREAM-INF in a master playlist. RFC 8216 gives
	// it no place in a media playlist, and emitting it anyway is the kind of
	// thing strict players reject.
	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	writeSamples(t, s, testRate*4, testEpoch)

	playlist := s.Playlist()
	assert.NotContains(t, playlist, "CODECS")
	assert.NotContains(t, playlist, "EXT-X-STREAM-INF")
}

// TestStereoFrameSizing exercises the channel multiplier in frameBytes.
// Dropping it survives a mono-only suite, and the consequence is that every
// segment's sample count, duration and PDT are wrong by a factor of two.
func TestStereoFrameSizing(t *testing.T) {
	t.Parallel()

	const stereo = 2
	s, err := New(&Config{
		Codec:       newFakeCodec(&fakeCodecOptions{frameSizes: []int{aacFrame}}),
		SampleRate:  testRate,
		Channels:    stereo,
		BitrateKbps: testBitrate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Close()) })

	assert.Equal(t, stereo*bytesPerSample, s.frameBytes)

	// Six seconds of stereo audio: twice the bytes of the mono case but the
	// same sample count, so it must cut the same number of segments. Writing
	// mono-sized buffers here would halve the sample count silently, which is
	// exactly the bug this test exists to catch.
	require.NoError(t, s.Write(silence(testRate*6, stereo), testEpoch))
	require.GreaterOrEqual(t, len(s.segments.listed), 2)

	var sum int
	for _, seg := range s.segments.listed {
		sum += seg.Samples
	}
	assert.Greater(t, sum, testRate*3,
		"a stereo stream must account for the same sample count as mono, not half or double it")
	assert.LessOrEqual(t, sum, testRate*6)

	// A single stereo sample frame is 4 bytes, so 2 bytes is misaligned even
	// though it is a whole mono frame.
	require.Error(t, s.Write(make([]byte, 2), testEpoch))
}

// TestInputClockCarryIsExact covers the second sample clock. Every chunk here
// has a sample count whose nanosecond conversion leaves a remainder at 48 kHz,
// so without the carry every projection comes out a little early. The drift
// correction makes up for it on the next write, so only its total shows the
// error; a suite whose chunk sizes all divide evenly never notices.
func TestInputClockCarryIsExact(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	// 1000 samples at 48 kHz is 20833.333... microseconds: never a whole
	// number of nanoseconds.
	const chunk = 1000
	const chunks = 20000
	for i := range chunks {
		writeSamples(t, s, chunk, sampleTime(i*chunk))
	}

	// The projection must land exactly on the sample after the last one
	// written, with no help from the drift correction: that follows the
	// timestamps, so it would hide a truncated projection.
	want := testEpoch.Add(time.Duration(chunk) * chunks * time.Second / testRate)
	assert.Equal(t, want, s.nextSampleTime,
		"the input clock must project the exact sample time, with no accumulated truncation")
	assert.Zero(t, s.Stats().DriftCorrection, "an exact projection needs no correction")

	for _, seg := range s.segments.listed {
		assert.False(t, seg.Discontinuity,
			"an exact sample clock must never look like a stall")
	}
}

// TestStallThresholdBoundary probes both sides of the comparison the stall
// detector actually makes, which the jitter test does not come near.
func TestStallThresholdBoundary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		offset time.Duration
		breaks bool
	}{
		{"exactly at the threshold is absorbed", DefaultSegmentDuration / 2, false},
		{"just past the threshold breaks", DefaultSegmentDuration/2 + time.Nanosecond, true},
		{"exactly at the negative threshold is absorbed", -DefaultSegmentDuration / 2, false},
		{"just past the negative threshold breaks", -DefaultSegmentDuration/2 - time.Nanosecond, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

			// Short writes, so that audio is early only because the clock was set
			// back.
			const interval = 100 * time.Millisecond
			writeArrivals(t, s, interval, 0, time.Second, live)
			writeArrivals(t, s, interval, time.Second, 4*time.Second, func(at time.Duration) time.Duration { return at + tt.offset })

			var sawBreak bool
			for _, seg := range s.segments.listed {
				sawBreak = sawBreak || seg.Discontinuity
			}
			assert.Equal(t, tt.breaks, sawBreak)
		})
	}
}

// TestBackwardClockJumpIsDetected covers the saturating-subtraction case. A
// large enough backwards jump makes Sub clamp to the minimum Duration, and an
// implementation that took the absolute value would negate that back to the
// minimum and read the largest possible jump as no gap at all.
func TestBackwardClockJumpIsDetected(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	writeSamples(t, s, testRate, testEpoch)
	// Far enough back that time.Time.Sub saturates.
	writeSamples(t, s, testRate*3, time.Time{}.Add(time.Hour))

	var sawBreak bool
	for _, seg := range s.segments.listed {
		sawBreak = sawBreak || seg.Discontinuity
	}
	assert.True(t, sawBreak, "a saturating backwards jump must break the timeline")
}

func TestWriteRejectsZeroTimestamp(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{})
	err := s.Write(silence(aacFrame, testChannels), time.Time{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zero capture timestamp")
}

// TestEncodeFailureLatchesTheStream: the timeline has already consumed the
// frame's duration when the encoder fails, so continuing would silently shift
// every later PDT. The stream must refuse instead.
func TestEncodeFailureLatchesTheStream(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}, failAfter: 2})

	require.Error(t, s.Write(silence(testRate, testChannels), testEpoch))
	assert.True(t, s.Stats().Failed)

	err := s.Write(silence(aacFrame, testChannels), sampleTime(testRate))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrFailed)
}

func TestNewRejectsNilConfigAndBadEncoder(t *testing.T) {
	t.Parallel()

	_, err := New(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config is nil")

	base := func(opts *fakeCodecOptions) *Config {
		return &Config{Codec: newFakeCodec(opts), SampleRate: testRate, Channels: testChannels, BitrateKbps: testBitrate}
	}

	_, err = New(base(&fakeCodecOptions{encoderErr: errFakeEncoder}))
	require.ErrorIs(t, err, errFakeEncoder)

	_, err = New(base(&fakeCodecOptions{nilEncoder: true}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil encoder")

	var enc *fakeEncoder
	_, err = New(base(&fakeCodecOptions{writerErr: errFakeEncoder, captured: &enc}))
	require.ErrorIs(t, err, errFakeEncoder)
	require.NotNil(t, enc)
	assert.Equal(t, 1, enc.closes, "a container failure must still release the encoder")
}

func TestCloseReportsFlushAndEncoderErrors(t *testing.T) {
	t.Parallel()

	t.Run("flush error", func(t *testing.T) {
		t.Parallel()
		s := newTestStream(t, &fakeCodecOptions{flushErr: errFakeEncoder})
		writeSamples(t, s, aacFrame, testEpoch)
		require.ErrorIs(t, s.Close(), errFakeEncoder)
	})

	t.Run("the last segment cannot be cut", func(t *testing.T) {
		t.Parallel()
		var enc *fakeEncoder
		s := newTestStream(t, &fakeCodecOptions{captured: &enc})
		writeSamples(t, s, aacFrame, testEpoch)
		s.appendSegment = func([]byte) ([]byte, error) { return nil, errFakeSegment }
		require.ErrorIs(t, s.Close(), errFakeSegment)
		assert.Equal(t, 1, enc.closes, "the encoder must be released once")
		assert.Contains(t, s.Playlist(), "#EXT-X-ENDLIST", "clients must stop polling")
	})

	t.Run("close error", func(t *testing.T) {
		t.Parallel()
		s := newTestStream(t, &fakeCodecOptions{closeErr: errFakeEncoder})
		require.ErrorIs(t, s.Close(), errFakeEncoder)
	})

	t.Run("both errors are reported", func(t *testing.T) {
		t.Parallel()
		// A close error must not be swallowed just because flush also failed:
		// a pooled or cgo-backed encoder failing to release is exactly the
		// leak this reports.
		s := newTestStream(t, &fakeCodecOptions{flushErr: errFakeEncoder, closeErr: errFakeClose})
		writeSamples(t, s, aacFrame, testEpoch)
		err := s.Close()
		require.Error(t, err)
		require.ErrorIs(t, err, errFakeEncoder)
		assert.ErrorIs(t, err, errFakeClose)
	})
}

func TestReadyCountsSegmentsAndStatsTrackHealth(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	assert.False(t, s.Ready(1))
	assert.Equal(t, Stats{}, s.Stats())

	// Slightly over one segment's worth: the cut happens on the access unit
	// that would overflow the target, so exactly one segment's worth of input
	// publishes nothing yet.
	writeSamples(t, s, testRate*3, testEpoch)
	require.True(t, s.Ready(1))
	// hls.js holds off until it has several fragments, so one segment is not
	// enough to advertise the stream as playable.
	assert.False(t, s.Ready(2), "one segment must not satisfy a two-segment readiness check")

	writeSamples(t, s, testRate*2, sampleTime(testRate*3))
	assert.True(t, s.Ready(2))

	st := s.Stats()
	assert.Equal(t, uint64(2), st.Segments)
	assert.Equal(t, 2, st.Retained)
	assert.Zero(t, st.Discontinuities)
	assert.False(t, st.Failed)
	assert.False(t, st.LastSegmentPDT.IsZero(), "a cut segment must advance the health timestamp")
}

// TestDiscontinuitySequenceIsStableAcrossReloads is the end-to-end property
// EXT-X-DISCONTINUITY-SEQUENCE exists to provide: the number a client computes
// for a given segment must not change as the window scrolls. RFC 8216 section
// 6.2.1 defines it as the tag value plus the EXT-X-DISCONTINUITY tags
// preceding the segment, so this recomputes it exactly that way from the
// rendered playlist after every cut.
//
// The regression this guards is subtle: getting Segment.DiscontinuitySeq right
// internally is not enough, because the head segment's own break is emitted as
// a tag AND folded into the tag value, and a client adds both.
func TestDiscontinuitySequenceIsStableAcrossReloads(t *testing.T) {
	t.Parallel()

	s, err := New(&Config{
		Codec:       newFakeCodec(&fakeCodecOptions{frameSizes: []int{aacFrame}}),
		SampleRate:  testRate,
		Channels:    testChannels,
		BitrateKbps: testBitrate,
		WindowSize:  3,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Close()) })

	seen := map[string]uint64{}
	// The defect only manifests when a segment CARRYING a break is the oldest
	// one listed, because that is the only position where the renderer emits
	// its EXT-X-DISCONTINUITY and the tag value must exclude it. A run that
	// never reaches that position would pass with the bug fully restored, so
	// count the visits and require them.
	headBreaks := 0
	at := testEpoch
	// Drive several segments with two stalls, checking the whole playlist
	// after every write so each segment is observed in many window positions.
	for i := range 24 {
		writeSamples(t, s, testRate, at)
		at = at.Add(time.Second)
		if i == 6 || i == 14 {
			at = at.Add(10 * time.Second) // stall
		}

		if w := s.segments.listed; len(w) > 0 && w[0].Discontinuity {
			headBreaks++
		}
		for name, ds := range computeDiscontinuitySeqs(t, s.Playlist()) {
			if prev, ok := seen[name]; ok {
				assert.Equal(t, prev, ds,
					"%s changed discontinuity sequence from %d to %d between reloads", name, prev, ds)
			}
			seen[name] = ds
		}
	}

	require.NotEmpty(t, seen)
	assert.Positive(t, s.Stats().Discontinuities, "the stalls must have produced breaks")
	require.Positive(t, headBreaks,
		"this run never placed a break-carrying segment at the window head, so it "+
			"cannot have exercised the regression it exists to catch")
}

// computeDiscontinuitySeqs derives each segment's discontinuity sequence
// number from a rendered playlist the way a client does.
func computeDiscontinuitySeqs(t *testing.T, playlist string) map[string]uint64 {
	t.Helper()

	out := map[string]uint64{}
	var current uint64
	for line := range strings.SplitSeq(playlist, "\n") {
		switch {
		case strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"):
			v, err := strconv.ParseUint(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"), 10, 64)
			require.NoError(t, err)
			current = v
		case line == "#EXT-X-DISCONTINUITY":
			current++
		case strings.HasSuffix(line, segmentNameSuffix):
			out[line] = current
		}
	}
	return out
}

func TestParseSegmentNameRejectsNonCanonicalSpelling(t *testing.T) {
	t.Parallel()

	// ParseUint accepts any number of leading zeros, so without the canonical
	// check an unbounded family of names resolves to one segment. Since this
	// is the only validation applied to the path element, that lets a client
	// mint unlimited distinct cache keys for the same body.
	for _, name := range []string{"segment00.m4s", "segment007.m4s", "segment0000000001.m4s"} {
		_, ok := ParseSegmentName(name)
		assert.False(t, ok, "%q is not the canonical spelling and must be rejected", name)
	}
	// The one legitimate zero still parses.
	seq, ok := ParseSegmentName("segment0.m4s")
	require.True(t, ok)
	assert.Equal(t, uint64(0), seq)
}

// TestOversizedAccessUnitIsRejected covers the bound on what an out-of-tree
// FrameEncoder may emit. Without it the sample count reaches uint32 narrowing
// and a value above the segment target produces a wildly wrong EXTINF.
func TestOversizedAccessUnitIsRejected(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	err := s.appendAccessUnit(make([]byte, 4), s.targetSamples+1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "access unit")
}

// requirePacedPDT feeds chunks of chunk samples, one every pace, and requires
// each segment to carry the capture time of its first sample. A pace other than
// the chunk's own duration models a source whose clock is off, or one that
// loses audio.
func requirePacedPDT(t *testing.T, s *Stream, chunk, chunks int, pace, tolerance time.Duration) {
	t.Helper()
	for i := range chunks {
		writeSamples(t, s, chunk, testEpoch.Add(time.Duration(i)*pace))
	}

	segs := s.segments.listed
	require.NotEmpty(t, segs)
	sample := 0
	for _, seg := range segs {
		captured := sampleTime(sample % chunk).Add(time.Duration(sample/chunk) * pace)
		require.WithinDuration(t, captured, seg.PDT, tolerance, "segment %d", seg.Seq)
		sample += seg.Samples
	}
	assert.Equal(t, segs[len(segs)-1].PDT, s.Stats().LastSegmentPDT)
}

// TestClockErrorReachesProgramDateTime: a steady clock error is absorbed
// without a break, and the published times follow it. Correcting only the
// stall detector would leave every PDT short by the whole accumulated error.
func TestClockErrorReachesProgramDateTime(t *testing.T) {
	t.Parallel()

	const chunks = 2 * 60 * 10 // two minutes

	// Per chunk: 600 ppm, a 100 ppm crystal plus the fastest ntpd slew.
	for name, clockError := range map[string]time.Duration{
		"slow source": 60 * time.Microsecond,
		"fast source": -60 * time.Microsecond,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

			requirePacedPDT(t, s, testRate/10, chunks, 100*time.Millisecond+clockError, 5*time.Millisecond)

			st := s.Stats()
			assert.Zero(t, st.Discontinuities, "clock error must not look like a stall")
			assert.InDelta(t, clockError*chunks, st.DriftCorrection, float64(5*time.Millisecond),
				"the absorbed correction must be observable")
		})
	}
}

// TestSteadyLossIsDeclared: a source that keeps losing a little audio never
// takes one step large enough to look like a stall. Absorbing it as drift would
// hide the loss, so it has to end in a break, with the published times never
// further off than the stall threshold.
func TestSteadyLossIsDeclared(t *testing.T) {
	t.Parallel()

	const maxStallGap = 50 * time.Millisecond
	s, err := New(&Config{
		Codec:       newFakeCodec(&fakeCodecOptions{frameSizes: []int{aacFrame}}),
		SampleRate:  testRate,
		Channels:    testChannels,
		WindowSize:  testWideWindow,
		MaxStallGap: maxStallGap,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// 0.2% is just above the 0.1% that counts as clock error. An access unit
	// that spans a break belongs to the segment after it.
	const tolerance = maxStallGap + aacFrame*time.Second/testRate
	requirePacedPDT(t, s, testRate/10, 1200, 100*time.Millisecond+200*time.Microsecond, tolerance)

	assert.Positive(t, s.Stats().Discontinuities, "steady audio loss must be declared")
}

// writeArrivals feeds the audio captured between from and to in writes of
// interval, each stamped with the time arrival returns for it.
func writeArrivals(t *testing.T, s *Stream, interval, from, to time.Duration, arrival func(at time.Duration) time.Duration) {
	t.Helper()
	samples := int(interval * testRate / time.Second)
	for at := from; at < to; at += interval {
		writeSamples(t, s, samples, testEpoch.Add(arrival(at)))
	}
}

// live is the arrival of audio that is stamped with its capture time.
func live(at time.Duration) time.Duration { return at }

// TestBacklogAfterAStallIsNotAnotherStall: a source that stamps audio on arrival
// delivers it faster than time passes while it catches up. Only the stall
// itself may be declared, and audio lost later must still be.
func TestBacklogAfterAStallIsNotAnotherStall(t *testing.T) {
	t.Parallel()

	// The longest writes are longer than MaxStallGap, so each one of the backlog
	// is early by more than that on its own.
	for _, interval := range []time.Duration{20 * time.Millisecond, 500 * time.Millisecond, 1500 * time.Millisecond} {
		t.Run(interval.String(), func(t *testing.T) {
			t.Parallel()
			s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

			writeArrivals(t, s, interval, 0, 9*time.Second, live)
			// Six seconds without a write, then the backlog at five times real
			// time, in uneven clumps.
			writeArrivals(t, s, interval, 9*time.Second, 30*time.Second, func(at time.Duration) time.Duration {
				caughtUp := 15*time.Second + (at-9*time.Second)/5
				return max(at, caughtUp.Truncate(100*time.Millisecond))
			})
			// The audio is still ahead, which must not make this look like a clock
			// that was set back.
			writeArrivals(t, s, interval, 30*time.Second, 30*time.Second+interval, func(at time.Duration) time.Duration {
				return at - 900*time.Millisecond
			})
			writeArrivals(t, s, interval, 30*time.Second+interval, 33*time.Second, live)
			assert.Equal(t, uint64(1), s.Stats().Discontinuities, "neither the backlog nor a wrong timestamp is missing audio")

			writeArrivals(t, s, interval, 36*time.Second, 45*time.Second, live)
			assert.Equal(t, uint64(2), s.Stats().Discontinuities, "three lost seconds after a backlog must be declared")
		})
	}
}

// TestLeadOfABacklogFades: a backlog leaves the audio ahead of its timestamps,
// which hides a loss and moves the published times ahead. Both must pass, even
// when the source clock is a little fast and keeps pushing the audio ahead.
func TestLeadOfABacklogFades(t *testing.T) {
	t.Parallel()

	const (
		maxStallGap = 50 * time.Millisecond
		interval    = 20 * time.Millisecond
		stall       = 4 * maxStallGap
		end         = 5 * time.Minute
	)
	s, err := New(&Config{
		Codec:       newFakeCodec(&fakeCodecOptions{frameSizes: []int{aacFrame}}),
		SampleRate:  testRate,
		Channels:    testChannels,
		WindowSize:  testWideWindow,
		MaxStallGap: maxStallGap,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// 100 ppm fast, with a backlog that arrives all at once.
	fast := func(at time.Duration) time.Duration { return at - at/10_000 }
	writeArrivals(t, s, interval, 0, 10*time.Second, fast)
	writeArrivals(t, s, interval, 10*time.Second, 10*time.Second+stall, func(time.Duration) time.Duration {
		return fast(10*time.Second + stall)
	})
	writeArrivals(t, s, interval, 10*time.Second+stall, end, fast)
	require.Equal(t, uint64(1), s.Stats().Discontinuities, "only the stall is a break")

	// An access unit that spans the break belongs to the segment after it.
	last, captured := lastSegment(s)
	assert.WithinDuration(t, testEpoch.Add(fast(captured)), last.PDT, aacFrame*time.Second/testRate, "the published times must recover from the whole backlog")
	assert.InDelta(t, fast(end)-end-stall, s.Stats().DriftCorrection, float64(maxStallGap), "the correction must count the whole backlog")

	// Less than the lead the backlog had.
	const loss = maxStallGap * 3 / 2
	writeArrivals(t, s, interval, end+loss, end+5*time.Second, fast)
	assert.Equal(t, uint64(2), s.Stats().Discontinuities, "a loss long after the backlog must be declared")
}

// TestLossRightAfterABacklogIsDeclared: the lead of a backlog hides a loss, but
// with short writes not one that is clearly more than twice MaxStallGap.
func TestLossRightAfterABacklogIsDeclared(t *testing.T) {
	t.Parallel()

	const interval = 20 * time.Millisecond
	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	loss := 2*s.maxStallGap + 100*time.Millisecond

	writeArrivals(t, s, interval, 0, 3*time.Second, live)
	writeArrivals(t, s, interval, 3*time.Second, 9*time.Second, func(time.Duration) time.Duration { return 9 * time.Second })
	require.Equal(t, uint64(1), s.Stats().Discontinuities, "only the stall is a break")

	writeArrivals(t, s, interval, 9*time.Second+loss, 15*time.Second, live)
	assert.Equal(t, uint64(2), s.Stats().Discontinuities)
}

// TestBurstsAreNotStalls: a source that collects audio and sends it in bursts
// stamps every write of a burst on arrival, so within a burst the audio runs
// ahead of its timestamps and between bursts it falls behind them. None of it is
// missing, but audio lost later still has to be declared, and so does a step of
// the clock.
func TestBurstsAreNotStalls(t *testing.T) {
	t.Parallel()

	const interval = 20 * time.Millisecond
	for _, tt := range []struct {
		period time.Duration
		late   time.Duration // how late every 20th burst is
	}{
		{500 * time.Millisecond, 600 * time.Millisecond},
		{900 * time.Millisecond, 150 * time.Millisecond},
		{1200 * time.Millisecond, 0},
		{2 * time.Second, 0},
	} {
		t.Run(tt.period.String(), func(t *testing.T) {
			t.Parallel()
			s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

			var clock time.Duration
			arrival := func(at time.Duration) time.Duration {
				sent := at.Truncate(tt.period) + tt.period
				if at/tt.period%20 == 19 {
					sent += tt.late
				}
				return sent + clock
			}

			writeArrivals(t, s, interval, 0, 2*time.Minute, arrival)
			assert.Zero(t, s.Stats().Discontinuities, "a burst is not missing any audio")

			// The clock step comes after the first write of a burst, which is late.
			step := (150 * time.Second).Truncate(tt.period) + interval
			writeArrivals(t, s, interval, 126*time.Second, step, arrival)
			assert.Equal(t, uint64(1), s.Stats().Discontinuities, "six lost seconds must be declared")

			clock = -2 * s.maxStallGap
			writeArrivals(t, s, interval, step, step+20*time.Second, arrival)
			assert.Equal(t, uint64(2), s.Stats().Discontinuities, "a clock that is set back must be declared")
		})
	}
}

// TestBackdatedWritesAreNotAClockStep: in a backlog the timestamps of a source go
// back without any step of the clock if it subtracts the length of each write from
// its arrival, or splits packets into writes that carry their own capture time.
func TestBackdatedWritesAreNotAClockStep(t *testing.T) {
	t.Parallel()

	const arrival = testRate * 9 // six seconds after the audio before it
	for name, tt := range map[string]struct {
		packets []int // in samples
		writes  int   // how many writes each packet is split into
	}{
		"a long write after a short one": {slices.Repeat([]int{testRate / 20, testRate * 3 / 2}, 4), 1},
		"split packets":                  {slices.Repeat([]int{testRate / 5}, 15), 10},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
			writeSamples(t, s, testRate*3, testEpoch)

			// The whole backlog arrives at once, each packet stamped as if its last
			// sample had just been captured.
			for _, packet := range tt.packets {
				for i := range tt.writes {
					writeSamples(t, s, packet/tt.writes, sampleTime(arrival-packet+i*packet/tt.writes))
				}
			}
			assert.Equal(t, uint64(1), s.Stats().Discontinuities, "only the stall is a break")
		})
	}
}

// TestClockSetBackIsDeclared: the step shows less in the timestamps the longer
// the writes are, and a slow source clock must not hide it over time.
func TestClockSetBackIsDeclared(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		interval, run, step time.Duration
	}{
		"long writes": {500 * time.Millisecond, 10 * time.Second, 1200 * time.Millisecond},
		"long run":    {100 * time.Millisecond, 10 * time.Minute, 1050 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

			slow := func(at time.Duration) time.Duration { return at + at/2000 } // 500 ppm
			writeArrivals(t, s, tt.interval, 0, tt.run, slow)
			require.Zero(t, s.Stats().Discontinuities)
			writeArrivals(t, s, tt.interval, tt.run, tt.run+5*time.Second, func(at time.Duration) time.Duration { return slow(at) - tt.step })
			assert.Equal(t, uint64(1), s.Stats().Discontinuities)
		})
	}
}

// TestClockSetBackAfterAHiddenLossIsDeclared: a loss that the lead of a backlog
// covers leaves the timestamps ahead of the audio. A step of the clock has to be
// measured from where they are now.
func TestClockSetBackAfterAHiddenLossIsDeclared(t *testing.T) {
	t.Parallel()

	const interval = 100 * time.Millisecond
	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	resumed := writeBacklogAndHiddenLoss(t, s, interval)

	writeArrivals(t, s, interval, resumed, resumed+2*time.Second, func(at time.Duration) time.Duration {
		return at - 1050*time.Millisecond
	})
	assert.Equal(t, uint64(2), s.Stats().Discontinuities)
}

// TestHiccupAfterAHiddenLossIsNotAClockStep: the hiccup breaks the timeline,
// because the hidden loss left the audio behind already. Its late timestamp must
// not become the point that the next one is measured from.
func TestHiccupAfterAHiddenLossIsNotAClockStep(t *testing.T) {
	t.Parallel()

	const interval = 100 * time.Millisecond
	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	resumed := writeBacklogAndHiddenLoss(t, s, interval)

	offsets := []time.Duration{900 * time.Millisecond, -150 * time.Millisecond}
	writeArrivals(t, s, interval, resumed, resumed+4*time.Second, func(at time.Duration) time.Duration {
		if i := int((at - resumed) / interval); i < len(offsets) {
			return at + offsets[i]
		}
		return at
	})
	assert.Equal(t, uint64(2), s.Stats().Discontinuities)
}

// writeBacklogAndHiddenLoss feeds a stall whose backlog arrives at once, and then
// a loss of 1.5 s that the lead of the backlog hides. It returns where the audio
// goes on.
func writeBacklogAndHiddenLoss(t *testing.T, s *Stream, interval time.Duration) time.Duration {
	t.Helper()
	const resumed = 12500 * time.Millisecond
	writeArrivals(t, s, interval, 0, 3*time.Second, live)
	writeArrivals(t, s, interval, 3*time.Second, 9*time.Second, func(time.Duration) time.Duration { return 9 * time.Second })
	writeArrivals(t, s, interval, 10500*time.Millisecond, resumed, live)
	require.Equal(t, uint64(1), s.Stats().Discontinuities, "the lead must cover a loss of 1.5 s")
	return resumed
}

// TestWrongTimestampInLatePacketsIsAbsorbed: a source that splits packets into
// shorter writes goes back by almost a packet when two arrive together. A wrong
// timestamp adds to that without being a step of the clock.
func TestWrongTimestampInLatePacketsIsAbsorbed(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	const interval, packet = 20 * time.Millisecond, 500 * time.Millisecond
	start := 3 * time.Second
	writeArrivals(t, s, interval, 0, start, live)
	// The first packet is late by its own length, so it arrives with the second.
	writeArrivals(t, s, interval, start, start+packet, func(at time.Duration) time.Duration { return at + packet })
	writeArrivals(t, s, interval, start+packet, 9*time.Second, func(at time.Duration) time.Duration {
		if at == start+packet {
			return at - 600*time.Millisecond
		}
		return at
	})
	assert.Zero(t, s.Stats().Discontinuities)
}

// TestWrongTimestampAfterAHiccupIsAbsorbed: when the audio of a short hiccup
// arrives in one long write, the end of that write is far ahead of the clock.
// Measured from there, a small step back looks large.
func TestWrongTimestampAfterAHiccupIsAbsorbed(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		hiccup, interval, early time.Duration
	}{
		"then a short write":      {900 * time.Millisecond, 20 * time.Millisecond, 500 * time.Millisecond},
		"then another long write": {500 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

			const start = 3 * time.Second
			resumed := start + tt.hiccup
			writeArrivals(t, s, tt.interval, 0, start, live)
			writeArrivals(t, s, tt.hiccup, start, resumed, func(time.Duration) time.Duration { return resumed })
			writeArrivals(t, s, tt.interval, resumed, resumed+tt.interval, func(at time.Duration) time.Duration { return at - tt.early })
			writeArrivals(t, s, tt.interval, resumed+tt.interval, 9*time.Second, live)
			assert.Zero(t, s.Stats().Discontinuities)
		})
	}
}

// TestWrongTimestampDoesNotOutlastItself: a single timestamp that is off, or a
// step of the system clock, must not leave the published times off for the audio
// that follows it with good timestamps.
func TestWrongTimestampDoesNotOutlastItself(t *testing.T) {
	t.Parallel()

	const (
		samples = testRate / 10
		event   = 100 // the write whose timestamp is off
		writes  = 600
	)
	for _, tt := range []struct {
		name   string
		offset time.Duration
		steps  bool // every later timestamp is off as well
		breaks uint64
	}{
		{"one early timestamp", -900 * time.Millisecond, false, 0},
		{"one late timestamp", 1050 * time.Millisecond, false, 2},
		{"clock set back", -1200 * time.Millisecond, true, 1},
		{"clock set forward", 1200 * time.Millisecond, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

			// stamp is the time the source gives a sample, wrong offset included.
			stamp := func(sample int) time.Time {
				write := sample / samples
				if write == event || (tt.steps && write > event) {
					return sampleTime(sample).Add(tt.offset)
				}
				return sampleTime(sample)
			}
			for i := range writes {
				writeSamples(t, s, samples, stamp(i*samples))
			}
			assert.Equal(t, tt.breaks, s.Stats().Discontinuities)

			sample := 0
			for _, seg := range s.segments.listed {
				// The segment that holds the event may carry the wrong time, and an
				// access unit that spans a break belongs to the segment after it.
				if sample > (event+1)*samples || sample+seg.Samples < event*samples {
					assert.WithinDuration(t, stamp(sample), seg.PDT, aacFrame*time.Second/testRate, "segment %d", seg.Seq)
				}
				sample += seg.Samples
			}
		})
	}
}

// TestShortestWritesAreCorrected: one sample at the highest rate lasts less than
// a microsecond, so its share of the correction is a fraction of a nanosecond.
func TestShortestWritesAreCorrected(t *testing.T) {
	t.Parallel()

	s, err := New(&Config{
		Codec:      newFakeCodec(&fakeCodecOptions{frameSizes: []int{aacFrame}}),
		SampleRate: MaxSampleRate,
		Channels:   testChannels,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// Audio falling behind by 1%, ten times what counts as drift.
	const samples = 100_000
	const second = time.Second + 10*time.Millisecond
	for i := range samples {
		writeSamples(t, s, 1, testEpoch.Add(time.Duration(i)*second/MaxSampleRate))
	}

	limit := samples * time.Millisecond / MaxSampleRate
	assert.InDelta(t, limit, s.Stats().DriftCorrection, float64(limit/100))
}

// TestDriftCorrectionIsSpreadOverSegments: one Write can leave more to correct
// than the published times may move at one cut. Charged to the first cut, it would
// make them jump, or move them back past the start of the segment before.
func TestDriftCorrectionIsSpreadOverSegments(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		segment, offset time.Duration
	}{
		"early":               {2 * time.Second, -5 * time.Second},
		"early, long segment": {10 * time.Second, -20 * time.Second},
		"late":                {2 * time.Second, 500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The second access unit does not fit next to the first, so the first cut
			// is a segment of one short unit.
			unit := int(tt.segment * testRate / time.Second)
			s := newTestStreamWithConfig(t, &fakeCodecOptions{frameSizes: []int{aacFrame, unit}},
				Config{SegmentDuration: tt.segment, WindowSize: testWideWindow})

			writeSamples(t, s, aacFrame, testEpoch)
			writeSamples(t, s, testRate*30, sampleTime(aacFrame).Add(tt.offset))

			assert.Zero(t, s.Stats().Discontinuities)
			assert.Equal(t, tt.offset > 0, s.Stats().DriftCorrection > 0)
			segs := s.segments.listed
			require.Greater(t, len(segs), 2)
			assert.Equal(t, testEpoch, segs[0].PDT, "audio that already arrived keeps its time")
			pending := s.Stats().DriftCorrection
			for i, seg := range segs[1:] {
				prev := segs[i]
				limit := min(prev.Duration/20, 250*time.Millisecond)
				step := min(max(pending, -limit), limit)
				assert.Equal(t, prev.PDT.Add(prev.Duration+step), seg.PDT, "segment %d", seg.Seq)
				pending -= step
			}
		})
	}
}

// TestPendingCorrectionEndsWithTheTimeline: what is still to be corrected when the
// timeline breaks must not move the published times after the break.
func TestPendingCorrectionEndsWithTheTimeline(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{}, testWideWindow)
	writeSamples(t, s, aacFrame, testEpoch)
	writeSamples(t, s, testRate*30, sampleTime(aacFrame).Add(-5*time.Second))
	require.Zero(t, s.Stats().Discontinuities)
	require.NotZero(t, s.pendingDrift)

	resume := testEpoch.Add(time.Hour)
	writeSamples(t, s, testRate*5, resume)
	segs := s.segments.listed
	i := slices.IndexFunc(segs, func(seg Segment) bool { return seg.Discontinuity })
	require.Positive(t, i)
	require.Less(t, i+1, len(segs))
	assert.Equal(t, resume, segs[i].PDT)
	assert.Equal(t, resume.Add(segs[i].Duration), segs[i+1].PDT)
}

// TestPublishedTimesRecoverFromABacklog: the published times are ahead by the
// length of a backlog that follows a stall. All but the last MaxStallGap has to be
// gone within minutes, also while a source clock that is 1% fast adds to it.
func TestPublishedTimesRecoverFromABacklog(t *testing.T) {
	t.Parallel()

	const (
		interval = 20 * time.Millisecond
		stalled  = 3 * time.Second
		resumed  = 9 * time.Second
		end      = 3 * time.Minute
	)
	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	fast := func(at time.Duration) time.Duration { return at - at/100 }
	writeArrivals(t, s, interval, 0, stalled, fast)
	writeArrivals(t, s, interval, stalled, resumed, func(time.Duration) time.Duration { return fast(resumed) })
	writeArrivals(t, s, interval, resumed, end, fast)
	require.Equal(t, uint64(1), s.Stats().Discontinuities, "only the stall is a break")

	last, captured := lastSegment(s)
	assert.WithinDuration(t, testEpoch.Add(fast(captured)), last.PDT, s.maxStallGap+aacFrame*time.Second/testRate)
}

// lastSegment returns the newest segment and where in the audio it starts. The
// playlist must still list every segment.
func lastSegment(s *Stream) (seg Segment, at time.Duration) {
	before := s.segments.listed[:len(s.segments.listed)-1]
	return s.segments.listed[len(before)], totalDuration(before)
}

// TestTimelineIgnoresMonotonicClock: Sub compares monotonic readings when both
// times carry one, which hides a step of the wall clock. Go offers no way to
// build a stepped time, so this pins the precondition: the timeline never keeps
// a monotonic reading, whether it anchors, advances or re-anchors.
func TestTimelineIgnoresMonotonicClock(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	now := time.Now()
	require.NotEqual(t, now.Round(0), now, "the input must carry a monotonic reading")

	for _, offset := range []time.Duration{0, time.Hour, -time.Hour} {
		writeSamples(t, s, testRate*3, now.Add(offset))
		assert.Equal(t, s.nextSampleTime.Round(0), s.nextSampleTime)
	}
	assert.Equal(t, uint64(2), s.Stats().Discontinuities)
	for _, seg := range s.segments.listed {
		assert.Equal(t, seg.PDT.Round(0), seg.PDT, "segment %d", seg.Seq)
	}
}

// TestStallBeforeFirstSegmentOnlyReanchors: with nothing published there is
// nothing for the first segment to be discontinuous with.
func TestStallBeforeFirstSegmentOnlyReanchors(t *testing.T) {
	t.Parallel()

	s := newTestStreamWithWindow(t, &fakeCodecOptions{frameSizes: []int{aacFrame}}, testWideWindow)

	writeSamples(t, s, aacFrame-1, testEpoch) // held by the encoder
	resume := testEpoch.Add(5 * time.Second)
	writeSamples(t, s, testRate*4, resume)

	segs := s.segments.listed
	require.NotEmpty(t, segs)
	assert.False(t, segs[0].Discontinuity)
	assert.Equal(t, resume, segs[0].PDT)
	assert.Zero(t, s.Stats().Discontinuities)
}

// TestCloseWithoutAudioPublishesNothing: an encoder with lookahead emits its
// priming when flushed, which would become a segment with no capture time.
func TestCloseWithoutAudioPublishesNothing(t *testing.T) {
	t.Parallel()

	var enc *fakeEncoder
	s := newTestStream(t, &fakeCodecOptions{tailSamples: aacFrame, captured: &enc})
	require.NoError(t, s.Write(nil, testEpoch))
	require.NoError(t, s.Close())

	assert.Zero(t, s.Stats().Segments)
	assert.Contains(t, s.Playlist(), "#EXT-X-ENDLIST")
	assert.Equal(t, 1, enc.closes, "the encoder must still be released")
}

// errFakeSegment is returned by a stream whose segment flush is made to fail.
var errFakeSegment = errors.New("fake segment flush failure")

// TestCutFailureDuringStallIsReported covers the path where the container
// refuses the segment that closes out a stalled timeline. Reporting success
// there would be the worst outcome: the break is never published, the stream
// is latched, and the caller has been told the write landed.
func TestCutFailureDuringStallIsReported(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	// Accumulate a partial segment on the old timeline.
	const before = testRate
	writeSamples(t, s, before, testEpoch)
	require.Positive(t, s.pendingSamples)

	s.appendSegment = func([]byte) ([]byte, error) { return nil, errFakeSegment }

	// A stall now forces a cut, which fails.
	err := s.Write(silence(aacFrame, testChannels), sampleTime(before).Add(5*time.Second))
	require.Error(t, err, "a failed cut must not be reported as a successful write")
	require.ErrorIs(t, err, errFakeSegment)
	assert.True(t, s.Stats().Failed)
}

// TestCutFailureDuringNormalWriteIsReported covers the same flush failure on
// the ordinary path, where the segment is cut because it reached the target
// rather than because the timeline broke.
func TestCutFailureDuringNormalWriteIsReported(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})
	s.appendSegment = func([]byte) ([]byte, error) { return nil, errFakeSegment }

	err := s.Write(silence(testRate*3, testChannels), testEpoch)
	require.Error(t, err)
	require.ErrorIs(t, err, errFakeSegment)
	assert.True(t, s.Stats().Failed)
}

// TestNewRejectsSegmentTargetBelowOneAccessUnit covers the configurations that
// previously built a Stream successfully and then rejected every frame the
// encoder produced, surfacing as a latched failure on the audio goroutine
// instead of an error the caller could act on at construction.
func TestNewRejectsSegmentTargetBelowOneAccessUnit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		rate       int
		segment    time.Duration
		frameSizes []int
		errMsg     string
	}{
		{
			name: "8 kHz with a 100ms segment cannot hold an AAC access unit",
			rate: 8000, segment: 100 * time.Millisecond,
			frameSizes: []int{aacFrame}, errMsg: "smaller than codec",
		},
		{
			name: "a large-frame codec needs a longer segment",
			rate: testRate, segment: 100 * time.Millisecond,
			frameSizes: []int{8192}, errMsg: "smaller than codec",
		},
		{
			name: "a 1 Hz rate yields less than one sample per segment",
			rate: 1, segment: MinSegmentDuration,
			frameSizes: []int{aacFrame}, errMsg: "less than one sample",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var enc *fakeEncoder
			s, err := New(&Config{
				Codec:           newFakeCodec(&fakeCodecOptions{frameSizes: tt.frameSizes, captured: &enc}),
				SampleRate:      tt.rate,
				Channels:        testChannels,
				BitrateKbps:     testBitrate,
				SegmentDuration: tt.segment,
			})
			require.Error(t, err)
			assert.Nil(t, s)
			assert.Contains(t, err.Error(), tt.errMsg)
			require.NotNil(t, enc)
			assert.Equal(t, 1, enc.closes, "a rejected configuration must still release the encoder")
		})
	}
}

// TestNewAcceptsMaxSampleRateAtEverySegmentBound pins the top of the accepted
// range: MaxSampleRate must build a stream at every segment duration validate
// allows, with an exact segment target even at MaxSegmentDuration, on 32-bit
// builds as well as 64-bit.
func TestNewAcceptsMaxSampleRateAtEverySegmentBound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		segment time.Duration
	}{
		{"default segment duration", 0},
		{"minimum segment duration", MinSegmentDuration},
		{"maximum segment duration", MaxSegmentDuration},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := New(&Config{
				Codec:           newFakeCodec(&fakeCodecOptions{}),
				SampleRate:      MaxSampleRate,
				Channels:        testChannels,
				BitrateKbps:     testBitrate,
				SegmentDuration: tt.segment,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			effective := tt.segment
			if effective == 0 {
				effective = DefaultSegmentDuration
			}
			want := int(int64(effective) * MaxSampleRate / int64(time.Second))
			assert.Equal(t, want, s.targetSamples)
		})
	}
}

// TestNewRejectsSampleRateAboveMaxBeforeBuildingEncoder pins that an
// out-of-range rate is refused by validate, so the codec's encoder is never
// built with it.
func TestNewRejectsSampleRateAboveMaxBeforeBuildingEncoder(t *testing.T) {
	t.Parallel()

	var enc *fakeEncoder
	s, err := New(&Config{
		Codec:       newFakeCodec(&fakeCodecOptions{captured: &enc}),
		SampleRate:  MaxSampleRate + 1,
		Channels:    testChannels,
		BitrateKbps: testBitrate,
	})
	require.Error(t, err)
	assert.Nil(t, s)
	assert.Contains(t, err.Error(), "sample rate 1048576 exceeds the maximum of 1048575")
	assert.Nil(t, enc, "validate must reject the rate before the encoder is built")
}

// TestNewAcceptsASegmentThatFitsExactlyOneAccessUnit pins the boundary: the
// check must reject a target below one access unit without also rejecting a
// target that holds exactly one.
func TestNewAcceptsASegmentThatFitsExactlyOneAccessUnit(t *testing.T) {
	t.Parallel()

	// 1024 samples at 48 kHz is 21.333ms, so a 200ms segment holds 9600.
	s, err := New(&Config{
		Codec:           newFakeCodec(&fakeCodecOptions{frameSizes: []int{aacFrame}}),
		SampleRate:      testRate,
		Channels:        testChannels,
		BitrateKbps:     testBitrate,
		SegmentDuration: 200 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	assert.GreaterOrEqual(t, s.targetSamples, aacFrame)

	// And it must actually stream rather than merely construct.
	writeSamples(t, s, testRate, testEpoch)
	assert.True(t, s.Ready(1))
}

// TestPlaylistAndStatsComeFromOneSnapshot pins the reason the accessor exists:
// Retained must be the segment count of the playlist returned beside it, not of
// a neighbouring instant.
func TestPlaylistAndStatsComeFromOneSnapshot(t *testing.T) {
	t.Parallel()

	s := newTestStream(t, &fakeCodecOptions{frameSizes: []int{aacFrame}})

	// Before any cut, and then across several, including once the window has
	// scrolled so Retained stops tracking the total.
	for i := range 40 {
		playlist, stats := s.PlaylistAndStats()
		assert.Equal(t, strings.Count(playlist, "#EXTINF"), stats.Retained,
			"Retained must count the segments in the playlist returned with it, at write %d", i)
		assert.Equal(t, s.Playlist(), playlist, "the playlist must match a plain Playlist call")
		assert.True(t, s.Ready(stats.Retained), "Ready must count the same segments, at write %d", i)
		assert.False(t, s.Ready(stats.Retained+1), "Ready must count the same segments, at write %d", i)
		writeSamples(t, s, testRate/2, sampleTime(i*testRate/2))
	}
	require.Greater(t, s.nextSeq, uint64(s.segments.size), "the window must have scrolled")
}
