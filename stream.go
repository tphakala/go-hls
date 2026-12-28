package hls

import (
	"cmp"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	m4a "github.com/tphakala/go-m4a"
)

const (
	// bitDepth16 is the PCM sample width this muxer assumes. The muxer is
	// 16-bit end to end.
	//
	// Note this is an assumption, not a check: Config carries no bit depth and
	// Write takes raw bytes, so a wider input is only caught when it happens to
	// break the sample-frame alignment test, which 24- and 32-bit stereo do
	// not. Callers are responsible for delivering 16-bit PCM.
	bitDepth16 = 16

	// bytesPerSample is the width of one sample of one channel at bitDepth16.
	bytesPerSample = bitDepth16 / 8

	// DefaultSegmentDuration is the nominal length of a media segment. Two
	// seconds is the usual live-HLS compromise: short enough to keep join
	// latency low, long enough that per-segment overhead stays negligible.
	DefaultSegmentDuration = 2 * time.Second

	// MinSegmentDuration is the floor a caller may ask for. It keeps
	// SegmentDuration above one sample period, below which every access unit
	// would become its own segment.
	MinSegmentDuration = 100 * time.Millisecond

	// MaxSegmentDuration is the ceiling a caller may ask for. It keeps the
	// segment inside go-m4a's own per-segment limits and keeps the
	// duration-to-samples conversion far from overflow.
	MaxSegmentDuration = 60 * time.Second

	// MaxSampleRate is the highest SampleRate New accepts: the largest rate
	// go-m4a's fragmented MP4 writer accepts for any codec (FLAC STREAMINFO's
	// 20-bit field). A codec may accept a narrower range.
	MaxSampleRate = 1<<20 - 1

	// DefaultWindowSize is the least number of media segments the playlist
	// advertises once that many have been cut. It must stay above hls.js's
	// liveSyncDurationCount (three by default), with headroom for a slow poller.
	DefaultWindowSize = 6

	// MaxWindowSize is the most a caller may ask for. Every cut renders the whole
	// playlist and every client downloads it about once per segment. At this size
	// it is 84 kB, over twice the audio of a two-second segment at 128 kbps.
	MaxWindowSize = 1000

	// defaultStallGapFraction divides the effective segment duration to give
	// the default stall threshold, so the default tracks the configured
	// segment length instead of pinning to the package default.
	//
	// Half a segment is the useful boundary: smaller divergences are absorbed
	// as drift (see maxDriftDivisor), while after a jump larger than this a
	// player that decoded straight through would report a wall-clock time that
	// never happened.
	defaultStallGapFraction = 2

	// maxDriftDivisor sets how fast the timeline follows audio that runs behind
	// or ahead of its timestamps: by at most one thousandth of the audio written
	// (1000 ppm). Only a lead of more than MaxStallGap is cut down to that at once.
	//
	// Without a correction the projection only ever advances by sample count, so
	// any difference between the source's sample clock and wall clock accumulates
	// forever. A commodity 100 ppm crystal reaches a one-second divergence in
	// under three hours, which would then be reported as a stall on a perfectly
	// healthy stream.
	//
	// The limit is what separates drift from loss. 1000 ppm covers a crystal
	// plus the 500 ppm at which ntpd slews the wall clock. Audio that falls
	// behind faster than that is being lost, so its divergence has to keep
	// growing until it reaches the stall threshold and is declared.
	maxDriftDivisor = 1000

	// publishedDriftDivisor and maxPublishedDrift limit how far one segment cut
	// moves the published times to follow the corrections of the timeline: by at
	// most 5% of the segment, and by no more than 250 ms. With two-second segments
	// that makes up for five seconds in under two minutes.
	//
	// The limit can be this wide because the corrections are already limited:
	// only the part of a lead above MaxStallGap enters them at once, the rest
	// at a thousandth. It is there because a correction backwards makes the
	// time ranges of two segments overlap. Between two breaks, the share starts
	// every segment later than the one before it, and the absolute limit keeps
	// the overlap well under a second, which the revision of RFC 8216 allows
	// (draft-pantos-hls-rfc8216bis section 6.2.1).
	//
	// That section also requires a segment to end after the one before it. One
	// that is shorter than the overlap, usually because a break or Close cut
	// it, does not; that is accepted, since the two places where a time can
	// then be found differ by no more than the overlap. A break anchors the new
	// timeline to the timestamp whatever is left of a lead, so its first
	// segment can start before the end of the last one.
	publishedDriftDivisor = 20
	maxPublishedDrift     = 250 * time.Millisecond
)

// Fails to compile if a MaxSegmentDuration segment at MaxSampleRate would not
// fit int32, which the int() sample count in New (32 bits on 32-bit
// platforms) and the uint32 frame duration in appendAccessUnit rely on.
const _ = int32(int64(MaxSegmentDuration) * MaxSampleRate / int64(time.Second))

// Config describes the live stream to be produced. Everything codec-specific
// is carried by Codec, so this stays the same shape whichever codec is used.
type Config struct {
	// Codec supplies the encoder and the container description. Required.
	Codec Codec

	// SampleRate is the output sample rate in Hz. Required. It must lie
	// between 1 and MaxSampleRate; the codec may accept a narrower range.
	//
	// Callers with a resampling stage upstream should pin this to one value
	// (48000 is the safe choice) rather than follow each source, which removes
	// a whole class of rate-mismatch playback bugs.
	SampleRate int

	// Channels is the output channel count, 1 or 2. Required.
	Channels int

	// BitrateKbps is the target bitrate passed to the encoder. Zero leaves the
	// choice to the codec.
	BitrateKbps int

	// SegmentDuration is the maximum media segment length. Segments are cut on
	// access-unit boundaries at or below this, never above it, so the playlist
	// can advertise it as a true target duration. Zero selects
	// DefaultSegmentDuration; a non-zero value must lie between
	// MinSegmentDuration and MaxSegmentDuration.
	SegmentDuration time.Duration

	// WindowSize is the least number of segments the playlist advertises. It
	// advertises more while they last less than three target durations together,
	// which RFC 8216 requires. The stream usually keeps two to four times as much
	// audio in memory; see Stream.Segment. Zero selects DefaultWindowSize; the
	// maximum is MaxWindowSize.
	WindowSize int

	// MaxStallGap is how far the audio may fall behind its timestamps before the
	// stream declares a discontinuity. It also limits how far the timestamps may
	// go back; see Write. Zero selects half the effective SegmentDuration.
	//
	// For audio stamped on arrival, allow for late bursts as well as the usual
	// interval between them. If a burst can arrive with the next one, start
	// with about twice the interval. A limit of one interval can declare a
	// discontinuity even when no audio is missing. A larger limit can hide
	// a longer loss after early audio; see Write.
	//
	// If the source splits packets into writes that each carry their own
	// capture time, keep MaxStallGap longer than a packet.
	MaxStallGap time.Duration
}

// Stats is a point-in-time view of a stream's health, for the caller to log or
// surface. The muxer itself neither logs nor measures anything.
type Stats struct {
	// Segments is how many media segments have been cut for the life of the
	// stream, which is also the sequence number the next one will take.
	Segments uint64

	// Retained is how many segments the playlist currently advertises.
	Retained int

	// Discontinuities is how many timeline breaks have been declared.
	Discontinuities uint64

	// LastSegmentPDT is the wall-clock start of the most recently cut segment,
	// zero before the first cut. It follows the timestamps given to Write, so it
	// jumps when the system clock is stepped. Between bursts it can be several
	// segment durations old even on a healthy stream. To see whether segments
	// are still being cut, watch Segments, which only grows.
	LastSegmentPDT time.Time

	// DriftCorrection is the total adjustment made to the projected sample clock
	// to follow the timestamps. It rises when audio falls behind them and drops
	// when audio arrives early, by at most a thousandth of the audio written. Only
	// a lead of more than MaxStallGap is cut down to that at once. A slow source
	// clock and a small loss now and then look the same here; a source that loses
	// more also shows up in Discontinuities.
	DriftCorrection time.Duration

	// Failed reports that a Write failed or panicked and latched the stream
	// unusable. A failure in Close is reported only to its caller.
	Failed bool
}

// view is the read side's snapshot of everything the segment window determines:
// the rendered playlist, the window itself, and the counters Stats reports from
// it. It is rebuilt once per segment cut and published behind an atomic
// pointer, so reading any of it costs one atomic load.
//
// The alternative, rendering per poll under the stream mutex, is what this
// replaces. Both halves of that were wasteful. The playlist only changes when a
// segment is cut, so every poll in between rebuilt a byte-identical string; and
// it did so holding the mutex Write needs, which puts an HTTP handler in the
// way of the capture goroutine. The asymmetry that makes it worth removing is
// that the encoder is per SOURCE: one muxer serves every viewer of a stream, so
// encode cost is fixed however large the audience grows, while polling is the
// one path that grows with it.
//
// Every field is immutable once stored. served and listed alias the slice
// segmentWindow.push has finished with and will never write into again.
type view struct {
	playlist        string
	served          []Segment
	listed          []Segment
	nextSeq         uint64
	discontinuities uint64
	lastSegmentPDT  time.Time
}

// Stream encodes and muxes one live audio source into HLS media segments and
// the playlist indexing them, holding everything in memory.
//
// Write is called from the audio feed goroutine; the read side (Playlist,
// PlaylistAndStats, Segment, Ready, Stats and InitSegment) is called from HTTP
// handlers. All of them are safe to call concurrently, and the read side takes
// no lock at all: it reads a snapshot
// republished on each segment cut, so an audience of any size can never delay
// the goroutine encoding for it. See the view type.
type Stream struct {
	// view is the read side's snapshot; see the type. Every reader goes through
	// it and nothing else, which is what keeps them all off mu: it is the whole
	// of Playlist, Segment and Ready, and every Stats field except the two
	// below. Stored only from publishView, under mu.
	view atomic.Pointer[view]

	// driftCorrection and failed are the two Stats fields the segment window
	// does not determine, so they cannot live in the view: one moves on every
	// write and the other latches at an arbitrary one. They are atomics so that
	// Stats stays lock free; both are still written only under mu, so the write
	// side needs no compare-and-swap.
	//
	// driftCorrection is Stats.DriftCorrection, in nanoseconds.
	driftCorrection atomic.Int64
	failed          atomic.Bool

	// mu guards everything below it. The critical sections are short: an
	// encode plus a buffer append on the write side, and a render plus a
	// pointer swap on a segment cut. Readers never take it.
	mu sync.Mutex

	codecName string
	enc       FrameEncoder
	frag      *m4a.FragmentWriter
	initSeg   []byte
	segments  *segmentWindow

	// appendSegment flushes the fragment writer into a finished segment. It is
	// a field rather than a direct s.frag call so a test can drive the failure
	// path: go-m4a rejects a segment only on limits a fake encoder cannot
	// reach, which would otherwise leave the error handling in cutSegment and
	// syncTimeline permanently unexercised.
	appendSegment func(dst []byte) ([]byte, error)

	// emit is emitAccessUnit bound to this Stream, built once. Passing the
	// method value directly would build a fresh closure on every Write, which
	// escapes because it crosses an interface call, so it would be one heap
	// allocation per audio frame for a value that never changes.
	emit EmitFunc

	// emitErr is the first error emit returned. It goes before what the encoder
	// returns, because the encoder may ignore it or replace it with its own.
	emitErr error

	// targetSamples is the segment length in samples; a segment is cut before
	// it would exceed this, never after. maxSegmentDuration is the same bound
	// as a duration, and targetDuration is its ceiling in whole seconds.
	targetSamples      int
	maxSegmentDuration time.Duration
	targetDuration     int

	maxStallGap time.Duration
	frameBytes  int

	// segClock converts a cut segment's sample count to its exact duration;
	// inClock does the same for incoming PCM to project the next expected
	// frame timestamp. They are separate because they advance over different
	// quantities, and each carries its own remainder.
	segClock sampleClock
	inClock  sampleClock

	// driftClock gives the drift correction each write may carry; see
	// maxDriftDivisor. It is a clock for the remainder: a thousandth of a very
	// short write is less than the nanosecond a Duration can hold.
	driftClock sampleClock

	// nextSeq is the sequence number the next cut segment will take.
	nextSeq uint64

	// pendingSamples is how many samples are buffered in frag for the segment
	// currently accumulating.
	pendingSamples int

	// segPDT is the wall-clock time of the first sample of the segment
	// currently accumulating; lastSegmentPDT is that of the last one cut.
	segPDT         time.Time
	lastSegmentPDT time.Time

	// pendingDrift is the drift correction not yet applied to segPDT. It waits
	// for a cut, because segPDT belongs to audio that has already arrived.
	pendingDrift time.Duration

	// nextSampleTime is the wall-clock time the next incoming sample is
	// expected to carry. Comparing it against the timestamp that actually
	// arrives is how a source stall is detected.
	nextSampleTime time.Time

	// lastTimestamp is the timestamp of the previous write. followedTime is a
	// second projection of the next one, without the lead of earlier writes: it
	// follows early audio at once, and a stall that a lead hides as well.
	// Together they tell a clock that was set back from audio that arrives early.
	lastTimestamp time.Time
	followedTime  time.Time

	// discontinuities counts the timeline breaks so far, and pendingBreak
	// records that the next segment cut begins a new timeline.
	discontinuities uint64
	pendingBreak    bool

	// segBufHint sizes the buffer each cut segment is built into, tracking the
	// previous segment's length so a steady-state stream stops re-growing.
	segBufHint int

	started bool
	closed  bool
}

// sampleClock converts sample counts to durations without accumulating
// truncation error.
//
// The naive samples*time.Second/rate loses the remainder on every call, and a
// live stream makes that call forever. Carrying the remainder into the next
// conversion makes consecutive durations sum to exactly the duration of the
// total sample count. Computing from a running total instead would be equally
// exact but overflows int64 after about 53 hours at 48 kHz, which a live
// stream reaches.
type sampleClock struct {
	rate  int64
	carry int64
}

// advance converts samples to a duration, folding in the remainder left by
// previous conversions.
func (c *sampleClock) advance(samples int) time.Duration {
	total := int64(samples)*int64(time.Second) + c.carry
	c.carry = total % c.rate
	return time.Duration(total / c.rate)
}

// New creates a live stream. It builds the encoder and the init segment up
// front, so a caller that gets a Stream back has already had the codec
// configuration validated.
func New(cfg *Config) (stream *Stream, err error) {
	if cfg == nil {
		return nil, errors.New("hls: config is nil")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	encCfg := EncoderConfig{
		SampleRate:  cfg.SampleRate,
		Channels:    cfg.Channels,
		BitrateKbps: cfg.BitrateKbps,
	}

	enc, err := cfg.Codec.NewEncoder(encCfg)
	if err != nil {
		return nil, fmt.Errorf("hls: codec %q: %w", cfg.Codec.Name, err)
	}
	if enc == nil {
		return nil, fmt.Errorf("hls: codec %q built a nil encoder", cfg.Codec.Name)
	}
	// Without a Stream the caller cannot close the encoder. Deferred, so that it
	// covers a panic in the codec or the container as well.
	defer func() {
		if stream == nil {
			err = closeEncoderAndWrap(enc, err, cfg.Codec.Name)
		}
	}()

	writerCfg, err := cfg.Codec.WriterConfig(encCfg, enc)
	if err != nil {
		return nil, err
	}

	// Both check the configuration in the same way, so they fail together.
	initSeg, initErr := m4a.InitSegment(writerCfg)
	frag, fragErr := m4a.NewFragmentWriter(writerCfg)
	if err := cmp.Or(initErr, fragErr); err != nil {
		return nil, err
	}

	segmentDuration := cfg.SegmentDuration
	if segmentDuration == 0 {
		segmentDuration = DefaultSegmentDuration
	}
	windowSize := cfg.WindowSize
	if windowSize == 0 {
		windowSize = DefaultWindowSize
	}
	maxStallGap := cfg.MaxStallGap
	if maxStallGap == 0 {
		maxStallGap = segmentDuration / defaultStallGapFraction
	}

	rate := int64(cfg.SampleRate)
	targetSamples := int(int64(segmentDuration) * rate / int64(time.Second))
	// A segment must be able to hold at least one access unit. Without this,
	// a low sample rate or a short segment builds a Stream that looks fine and
	// then rejects every frame the encoder emits, surfacing as a latched
	// failure on the audio goroutine rather than as a configuration error the
	// caller can act on.
	switch {
	case targetSamples < 1:
		return nil, fmt.Errorf("hls: %s at %d Hz is less than one sample per segment",
			segmentDuration, cfg.SampleRate)
	case cfg.Codec.MaxFrameSamples > 0 && targetSamples < cfg.Codec.MaxFrameSamples:
		return nil, fmt.Errorf("hls: %s at %d Hz gives a %d-sample segment, smaller than codec %q's %d-sample access unit",
			segmentDuration, cfg.SampleRate, targetSamples, cfg.Codec.Name, cfg.Codec.MaxFrameSamples)
	}

	s := &Stream{
		codecName:          cfg.Codec.Name,
		enc:                enc,
		frag:               frag,
		initSeg:            initSeg,
		segments:           newSegmentWindow(windowSize, segmentDuration),
		targetSamples:      targetSamples,
		maxSegmentDuration: segmentDuration,
		targetDuration:     ceilSeconds(segmentDuration),
		maxStallGap:        maxStallGap,
		frameBytes:         cfg.Channels * bytesPerSample,
		segClock:           sampleClock{rate: rate},
		inClock:            sampleClock{rate: rate},
		driftClock:         sampleClock{rate: rate * maxDriftDivisor},
	}
	s.emit = s.emitAccessUnit
	s.appendSegment = frag.AppendSegment
	// Publish the first snapshot before the Stream is handed to anyone, so a
	// reader never loads a nil view and a poll arriving before the first
	// segment is cut still learns the init segment from EXT-X-MAP. Nothing may
	// return between the literal above and this call; the readers dereference
	// the view unguarded, so a Stream that escaped without one would panic on
	// the first poll.
	s.publishView(false)
	return s, nil
}

// ceilSeconds rounds a duration up to whole seconds, with a floor of one.
//
// EXT-X-TARGETDURATION is a whole number of seconds that every segment must
// fit within, so the ceiling of the segment bound is the smallest value that
// is always truthful. Rounding to nearest instead would understate a 2.4 s
// bound as 2, which RFC 8216 tolerates on a rounding reading but Apple's
// mediastreamvalidator treats as a segment overrunning its target.
func ceilSeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		return 1
	}
	return secs
}

// closeEncoderAndWrap releases the encoder and wraps the error that ended its use,
// if any, together with the one from closing it.
func closeEncoderAndWrap(enc FrameEncoder, err error, codecName string) error {
	closeErr := enc.Close()
	switch {
	case err == nil && closeErr == nil:
		return nil
	case err == nil:
		err = closeErr
	case closeErr != nil:
		err = fmt.Errorf("%w (also failed to close encoder: %w)", err, closeErr)
	}
	return fmt.Errorf("hls: codec %q: %w", codecName, err)
}

// validate checks the configuration and reports the first problem found.
func (c *Config) validate() error {
	switch {
	case !c.Codec.valid():
		return validationErr("hls: codec is not set")
	case c.SampleRate <= 0:
		return validationErr("hls: sample rate must be positive, got %d", c.SampleRate)
	case c.SampleRate > MaxSampleRate:
		return validationErr("hls: sample rate %d exceeds the maximum of %d", c.SampleRate, MaxSampleRate)
	case c.Channels != 1 && c.Channels != 2:
		return validationErr("hls: channel count must be 1 or 2, got %d", c.Channels)
	case c.BitrateKbps < 0:
		return validationErr("hls: bitrate must not be negative, got %d kbps", c.BitrateKbps)
	case c.SegmentDuration != 0 && c.SegmentDuration < MinSegmentDuration:
		return validationErr("hls: segment duration %s is below the minimum of %s", c.SegmentDuration, MinSegmentDuration)
	case c.SegmentDuration > MaxSegmentDuration:
		return validationErr("hls: segment duration %s exceeds the maximum of %s", c.SegmentDuration, MaxSegmentDuration)
	case c.WindowSize < 0:
		return validationErr("hls: window size must not be negative, got %d", c.WindowSize)
	case c.WindowSize > MaxWindowSize:
		return validationErr("hls: window size %d exceeds the maximum of %d", c.WindowSize, MaxWindowSize)
	case c.MaxStallGap < 0:
		return validationErr("hls: max stall gap must not be negative, got %s", c.MaxStallGap)
	}
	return nil
}

// validationErr builds an error with this package's message prefix, so the many
// validate arms stay readable. One about Config or the arguments of Write never
// latches the stream; the caller's input was rejected before it changed anything.
func validationErr(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

// audioErr wraps a runtime encode or container error with the codec context.
func (s *Stream) audioErr(err error) error {
	return fmt.Errorf("hls: codec %q: %w", s.codecName, err)
}

// Write encodes interleaved PCM and appends the resulting access units to the
// segment being accumulated, cutting a segment whenever the next unit would
// take it past the target duration.
//
// ts is the wall-clock capture time of the first sample in pcm. It is what
// anchors EXT-X-PROGRAM-DATE-TIME to real time. Deriving the time from the
// sample count alone would be wrong for a monitoring system: a source that
// stalls and resumes produces no samples for the gap, so every later timestamp
// would be early by the length of the stall, permanently and silently. When
// the audio falls behind by more than MaxStallGap the stream declares a
// discontinuity, unless there is no audio yet to set apart, and re-anchors to
// ts. Smaller delays are absorbed as clock drift, at up to one thousandth of the
// audio written, so a source that steadily loses more than that reaches
// MaxStallGap and declares a discontinuity too.
//
// Audio that arrives early, like a burst or the backlog after a network stall,
// is missing nothing and declares no discontinuity, as long as MaxStallGap fits
// the source; see Config.MaxStallGap. The next write cuts its lead over the
// timestamps to MaxStallGap, and the rest fades at the same rate unless more early
// audio keeps it up. With repeated bursts, the correction can change direction
// within each burst, so the net adjustment can be much slower. After a backlog,
// a loss is declared only when it exceeds what is left of the lead by more
// than MaxStallGap. That can hide up to twice
// MaxStallGap, and as much more as the last write is long if the source stamps on
// arrival.
//
// The published times run ahead too: by the length of a backlog that follows a
// declared stall or starts the stream, and by up to the interval between bursts
// for as long as the source sends in bursts. They recover by up to 5% of each
// segment, but no more than 250 ms, until they are MaxStallGap ahead. The rest
// fades with the lead of the audio, so a source whose clock is more than a
// thousandth fast keeps them ahead by about MaxStallGap, and one that is fast
// by more than they recover per segment moves them ahead without limit. As long
// as no discontinuity is declared, they can also be behind, by up to
// MaxStallGap, after a loss or a timestamp that was too early. That fades as
// drift.
//
// Only the wall clock reading of ts is used, so setting the system clock forward
// looks like a stall. Setting it back by more than MaxStallGap declares a
// discontinuity too, if ts then goes back by more than the write is long and the
// audio was not late. Late audio hides as much of the step as it is late: by the
// time since the previous write or the interval between bursts, and after a loss
// of up to MaxStallGap or a timestamp that was too early, until the difference has
// been absorbed as drift.
//
// An encode failure latches the stream: the timeline cannot be reconciled with
// audio that was consumed but never encoded, so every later Write is refused
// and the caller must tear the stream down rather than continue with a
// silently shifted timeline. A panic in the codec latches it too, and is passed
// on to the caller.
func (s *Stream) Write(pcm []byte, ts time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case s.closed:
		return ErrClosed
	case s.failed.Load():
		return ErrFailed
	case ts.IsZero():
		return validationErr("hls: write with a zero capture timestamp")
	case len(pcm) == 0:
		return nil
	case len(pcm)%s.frameBytes != 0:
		return validationErr("hls: PCM length %d is not a multiple of the %d-byte sample frame", len(pcm), s.frameBytes)
	}

	// From here on the timeline moves, so a write that does not complete has to
	// latch the stream. Deferred, so that it covers a panic as well.
	completed := false
	defer func() {
		if !completed {
			s.failed.Store(true)
		}
	}()

	samples := len(pcm) / s.frameBytes

	length := s.inClock.advance(samples)

	// Round(0) drops the monotonic reading time.Now attaches. Sub prefers that
	// reading when both times carry one, which would hide a wall clock step.
	ts = ts.Round(0)
	if err := s.syncTimeline(ts, length, s.driftClock.advance(samples)); err != nil {
		return err
	}

	// Project where the following frame should start before encoding, so the
	// projection is unaffected by how the encoder buffers this input.
	s.nextSampleTime = s.nextSampleTime.Add(length)
	s.followedTime = s.followedTime.Add(length)
	s.lastTimestamp = ts

	err := s.enc.EncodeInterleaved(pcm, s.emit)
	if err := cmp.Or(s.emitErr, err); err != nil {
		return fmt.Errorf("%w: codec %q: %w", ErrFailed, s.codecName, err)
	}
	completed = true
	return nil
}

// syncTimeline anchors the stream on its first write and, on later writes,
// decides whether the incoming timestamp represents ordinary drift or a real
// break in the source. length is how long the write is, and driftLimit is how
// much of the difference counts as drift.
func (s *Stream) syncTimeline(ts time.Time, length, driftLimit time.Duration) error {
	if !s.started {
		s.started = true
		s.segPDT = ts
		s.nextSampleTime = ts
		s.followedTime = ts
		return nil
	}

	// Negate the limits below, never a difference: a clock that jumps far enough
	// backwards makes Sub saturate at the minimum Duration, and negating that
	// yields the minimum again, which would let the largest possible jump through
	// unnoticed.
	gap := ts.Sub(s.nextSampleTime)

	// Early audio is a break only if the clock was set back, which shows in
	// timestamps that go back. They also do when a source subtracts the length
	// of each write from its arrival, by less than that length, and when it splits
	// packets that arrive together into shorter writes, by less than a packet. So
	// the audio must be early by more than MaxStallGap as well. gap is no help for
	// that: after a burst nextSampleTime leads the timestamps, and any small step
	// back would look large.
	followedGap := ts.Sub(s.followedTime)
	setBack := followedGap < -s.maxStallGap && ts.Sub(s.lastTimestamp) < -length

	// followedTime goes by its own gap only. It is not re-anchored when the
	// timeline breaks, because the late timestamp of a hiccup would become the
	// point that the next one is measured from.
	if followedGap < 0 || followedGap > s.maxStallGap {
		s.followedTime = ts
	} else {
		s.followedTime = s.followedTime.Add(min(followedGap, driftLimit))
	}

	if gap <= s.maxStallGap && !setBack {
		// No break: pull the projection toward the observed time so a steady
		// clock difference cannot accumulate into a false stall.
		//
		// The limit applies to early audio too. Following a burst at once would
		// leave the projection at its end, and the next burst would look late by
		// its whole length.
		correction := min(max(gap, -driftLimit), driftLimit)
		if gap < -s.maxStallGap {
			// A burst or a backlog. Audio lost after it shows only once it
			// outweighs this lead, so the lead must not grow with the backlog.
			correction = min(correction, gap+s.maxStallGap)
		}
		s.nextSampleTime = s.nextSampleTime.Add(correction)
		s.pendingDrift += correction
		s.driftCorrection.Add(int64(correction))
		return nil
	}

	// The timeline broke. Close out whatever belongs to the old one before
	// re-anchoring, so the published segment keeps its correct duration and
	// PDT. Note the encoder may still hold pre-gap audio, a partial access unit
	// and any lookahead, which will be emitted into the first post-gap segment;
	// the container has no way to represent a break inside an access unit.
	if s.pendingSamples > 0 {
		if err := s.cutSegment(); err != nil {
			// The container refused the segment, so the timeline cannot be
			// closed out cleanly. The error makes Write latch the stream: every
			// later segment would be built on a timeline whose break was never
			// published.
			return fmt.Errorf("%w: %w", ErrFailed, err)
		}
	}
	// Before the first segment there is nothing to be discontinuous with.
	s.pendingBreak = s.nextSeq > 0
	s.segPDT = ts
	s.nextSampleTime = ts
	s.pendingDrift = 0
	return nil
}

// emitAccessUnit is the EmitFunc handed to the encoder, so it runs with s.mu
// already held; an implementation that called back into a Stream method from here
// would deadlock.
//
// After an error it takes nothing more. An encoder that ignores the error would
// otherwise have the units after the lost one published as if none were missing.
func (s *Stream) emitAccessUnit(au []byte, samples int) error {
	if s.emitErr == nil {
		s.emitErr = s.appendAccessUnit(au, samples)
	}
	return s.emitErr
}

// appendAccessUnit buffers one coded access unit into the current segment,
// cutting the current segment first when the unit would take it past the
// target.
func (s *Stream) appendAccessUnit(au []byte, samples int) error {
	if samples <= 0 || samples > s.targetSamples {
		return validationErr("hls: encoder emitted an access unit of %d samples, want 1 to %d", samples, s.targetSamples)
	}

	// Cut before overflowing rather than after reaching the target, so a
	// segment never exceeds the duration the playlist advertises.
	if s.pendingSamples > 0 && s.pendingSamples+samples > s.targetSamples {
		if err := s.cutSegment(); err != nil {
			return err
		}
	}

	// WriteFrameDuration rather than WriteFrame: it carries the unit's own
	// duration, so a codec with variable-length frames works unchanged, and
	// go-m4a copies the access unit, which is what makes the borrowed-slice
	// contract on EmitFunc safe to honour without copying here.
	if err := s.frag.WriteFrameDuration(au, uint32(samples)); err != nil { //nolint:gosec // samples is bounded by targetSamples above
		return s.audioErr(err)
	}
	s.pendingSamples += samples
	return nil
}

// cutSegment flushes the buffered access units into a finished media segment
// and publishes it. It must be called with s.mu held and with at least one
// access unit buffered.
func (s *Stream) cutSegment() error {
	// A fresh destination every time: a published segment's bytes are handed
	// out to HTTP handlers that may still be writing them to a client, so the
	// arena must never be reused underneath them. Sized from the previous
	// segment, which in a constant-bitrate stream is within a few percent, so
	// the build stops re-growing after the first cut.
	data, err := s.appendSegment(make([]byte, 0, s.segBufHint))
	if err != nil {
		return s.audioErr(err)
	}
	s.segBufHint = len(data) + len(data)/16

	duration := s.segClock.advance(s.pendingSamples)
	// Count the break before publishing: a segment preceded by
	// EXT-X-DISCONTINUITY has the predecessor's discontinuity sequence number
	// plus one (RFC 8216 section 6.2.1). Assigning the predecessor's value and
	// deferring the increment would make the number a client computes for a
	// given segment change as the window scrolls, which is precisely what
	// EXT-X-DISCONTINUITY-SEQUENCE exists to keep stable.
	if s.pendingBreak {
		s.discontinuities++
	}
	s.segments.push(&Segment{
		Seq: s.nextSeq,
		// Capacity clipped to length for the same reason segmentWindow.push
		// allocates the exact length: segBufHint deliberately over-sizes the
		// arena, so an unclipped slice would let a handler's append write into
		// bytes another handler is still streaming.
		Data:             data[:len(data):len(data)],
		Samples:          s.pendingSamples,
		Duration:         duration,
		PDT:              s.segPDT,
		Discontinuity:    s.pendingBreak,
		DiscontinuitySeq: s.discontinuities,
	})
	s.pendingBreak = false

	// The next segment starts where this one ended, plus the drift corrected
	// since the last cut. What exceeds the limit waits for the next cuts; see
	// publishedDriftDivisor.
	driftLimit := min(duration/publishedDriftDivisor, maxPublishedDrift)
	drift := min(max(s.pendingDrift, -driftLimit), driftLimit)
	s.pendingDrift -= drift
	s.lastSegmentPDT = s.segPDT
	s.segPDT = s.segPDT.Add(duration + drift)
	s.nextSeq++
	s.pendingSamples = 0

	// Last, once every field the snapshot reads is settled. A cut is the only
	// thing that changes the window while the stream runs, so it is the only
	// render the running stream needs; New seeds the first snapshot and Close
	// republishes the last one.
	s.publishView(false)
	return nil
}

// publishView rebuilds the read-side snapshot and swaps it in.
//
// It must be called with s.mu held, or before the Stream has been handed to any
// other goroutine, and after any change to the segment window or to the
// counters the view carries. Missing one leaves every reader on a stale
// snapshot indefinitely, with no error anywhere. DriftCorrection and Failed are
// deliberately outside the view and so are not among them; see their fields.
//
// ended is passed rather than read from s.closed because the two are not the
// same event. Close sets s.closed before flushing the encoder, so that a Write
// racing the teardown is refused and a second Close cannot re-enter a codec
// that has just panicked. But the flush can still cut a segment, and rendering
// EXT-X-ENDLIST from s.closed at that moment would publish a terminated
// playlist that is missing the very segment the flush is producing. A client
// honouring the tag stops polling and never sees it. Only Close's own final
// publish ends the playlist.
//
// The render costs the capture goroutine roughly 2.4 microseconds and 1 KB once
// per segment, which is the one thing this design trades away: it moves work
// off HTTP handlers onto the real-time thread. Measured against a two-second
// segment on a goroutine that spends single-digit milliseconds per second
// encoding, that is under a thousandth of the budget, and it replaces a render
// per poll per viewer with one render per segment.
func (s *Stream) publishView(ended bool) {
	s.view.Store(&view{
		playlist:        renderPlaylist(s.segments, s.targetDuration, ended),
		served:          s.segments.served,
		listed:          s.segments.listed,
		nextSeq:         s.nextSeq,
		discontinuities: s.discontinuities,
		lastSegmentPDT:  s.lastSegmentPDT,
	})
}

// Close drains the encoder, publishes whatever audio remains as a final
// segment, and marks the playlist ended so clients stop polling. Once the stream
// has failed, it publishes no more audio. If draining the encoder or cutting the
// last segment fails, it returns the error and the audio not yet published is lost.
//
// Closing twice is not an error, so a caller can Close on a deferred cleanup
// path without tracking whether an earlier error path already did. A panic in the
// codec is passed on to the caller, after the encoder is closed and the playlist
// has ended.
func (s *Stream) Close() (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true

	// Deferred, and registered after the unlock so that it runs before it,
	// still holding the mutex.
	//
	// Deferred rather than called inline because the flush below runs codec
	// code that can panic: a defensive caller may well wrap this call in a
	// recover for exactly that reason. An inline publish would be skipped by
	// the unwind, and since
	// s.closed is already set, the second Close returns early and nothing ever
	// publishes again, leaving a dead stream advertising itself as live for as
	// long as the process runs. It also covers the ordinary failure paths, so a
	// stream that could not publish its last segment still stops clients
	// polling.
	defer s.publishView(true)

	// Deferred for the same reason: an encoder that panics in Flush must still be
	// released.
	defer func() { err = closeEncoderAndWrap(s.enc, err, s.codecName) }()

	// A stream that never got audio has nothing to flush. Its encoder may still
	// emit priming, which would become a segment with no capture time. A failed
	// stream must not publish audio its timeline does not cover.
	if !s.started || s.failed.Load() {
		return nil
	}
	flushErr := s.enc.Flush(s.emit)
	if err := cmp.Or(s.emitErr, flushErr); err != nil {
		return err
	}
	if s.pendingSamples > 0 {
		return s.cutSegment()
	}
	return nil
}

// InitSegment returns the fragmented-MP4 initialization segment the playlist
// names in EXT-X-MAP. It is fixed for the life of the stream and safe to serve
// repeatedly; callers must not modify it.
//
// No lock: initSeg is written once in New before the Stream is published and
// never again.
func (s *Stream) InitSegment() []byte {
	return s.initSeg
}

// Segment returns the media segment with the given sequence number. It reports
// false before the segment is cut and some time after it left the playlist, which
// is what a client that fell too far behind should see as a 404.
//
// A segment that leaves the playlist stays available for its own duration plus
// that of the longest playlist that listed it, as RFC 8216 section 6.2.2 requires.
// The stream reads no clock, so it goes by the audio cut since then. Audio that
// arrives in one piece longer than SegmentDuration, such as a burst or the backlog
// after a stall, shortens that time by about the difference.
func (s *Stream) Segment(seq uint64) (Segment, bool) {
	return findSegment(s.view.Load().served, seq)
}

// Playlist returns the current HLS media playlist.
//
// It is the snapshot taken when the last segment was cut rather than a fresh
// render, because nothing between two cuts can change a byte of it. See the
// view type for why that matters more than the render cost alone suggests.
func (s *Stream) Playlist() string {
	return s.view.Load().playlist
}

// Ready reports whether the playlist advertises at least n media segments.
//
// Callers should wait for more than one before advertising the stream: hls.js
// holds off starting playback until it has several fragments, so a player
// handed a one-segment playlist spends a full reload cycle waiting, which is
// audible as a delayed start.
func (s *Stream) Ready(n int) bool {
	return len(s.view.Load().listed) >= n
}

// Stats returns a point-in-time view of the stream's health.
//
// Segments, Retained, Discontinuities and LastSegmentPDT all come from one
// snapshot and so agree with each other. DriftCorrection and Failed are sampled
// separately, because neither is determined by a segment cut: one moves on
// every write and the other latches at an arbitrary one. They can therefore be
// a generation ahead of the other four, which is what a caller wants from them
// anyway, since both report the liveness of the write side rather than the
// contents of the playlist.
//
// Retained is the number of segments the playlist advertises, but only for the
// playlist rendered from the SAME snapshot. A separate Playlist call may land
// either side of a cut; use PlaylistAndStats when the two have to agree.
func (s *Stream) Stats() Stats {
	return s.statsFrom(s.view.Load())
}

// PlaylistAndStats returns the media playlist together with the stats
// describing that exact playlist, from a single snapshot load.
//
// This is what a caller reporting on the playlist it is about to serve wants:
// Retained is then exactly the number of segments in the returned playlist,
// rather than a count from a neighbouring instant that has to be reasoned about
// as a bound.
func (s *Stream) PlaylistAndStats() (playlist string, stats Stats) {
	v := s.view.Load()
	return v.playlist, s.statsFrom(v)
}

// statsFrom builds the Stats a given snapshot describes, plus the two fields
// the snapshot does not determine.
func (s *Stream) statsFrom(v *view) Stats {
	return Stats{
		Segments:        v.nextSeq,
		Retained:        len(v.listed),
		Discontinuities: v.discontinuities,
		LastSegmentPDT:  v.lastSegmentPDT,
		DriftCorrection: time.Duration(s.driftCorrection.Load()),
		Failed:          s.failed.Load(),
	}
}
