package hls

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteAfterCloseWrapsErrClosed(t *testing.T) {
	t.Parallel()
	s, err := New(&Config{Codec: newFakeCodec(&fakeCodecOptions{}), SampleRate: 48000, Channels: 1})
	require.NoError(t, err)
	require.NoError(t, s.Close())

	err = s.Write(silence(1024, 1), time.Unix(1, 0))
	require.ErrorIs(t, err, ErrClosed)
	require.NotErrorIs(t, err, ErrFailed)
}

func TestLatchingFailureWrapsErrFailed(t *testing.T) {
	t.Parallel()
	s, err := New(&Config{Codec: newFakeCodec(&fakeCodecOptions{failAfter: 1}), SampleRate: 48000, Channels: 1})
	require.NoError(t, err)

	// Four frames' worth of audio: the first access unit emits, the second
	// trips failAfter, so this Write is the one that latches the stream.
	ts := time.Unix(1, 0)
	err = s.Write(silence(4096, 1), ts)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrFailed)
	assert.True(t, s.Stats().Failed)

	// Every later Write reports the latch too.
	err = s.Write(silence(1024, 1), ts.Add(time.Second))
	require.ErrorIs(t, err, ErrFailed)
	require.NotErrorIs(t, err, ErrClosed)
}

func TestMisalignedPCMDoesNotLatch(t *testing.T) {
	t.Parallel()
	s, err := New(&Config{Codec: newFakeCodec(&fakeCodecOptions{}), SampleRate: 48000, Channels: 2})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	ts := time.Unix(1, 0)
	err = s.Write(make([]byte, 3), ts)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrFailed)
	require.NotErrorIs(t, err, ErrClosed)
	assert.False(t, s.Stats().Failed)

	// The stream is still usable after the rejection.
	require.NoError(t, s.Write(silence(1024, 2), ts))
}

// TestWriteEmptyPCMIsNoOp documents that a zero-length write is accepted and
// changes nothing: a capture loop that hands over an empty buffer must not trip
// the frame-alignment check or advance the timeline.
func TestWriteEmptyPCMIsNoOp(t *testing.T) {
	t.Parallel()
	s, err := New(&Config{Codec: newFakeCodec(&fakeCodecOptions{}), SampleRate: 48000, Channels: 1})
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	require.NoError(t, s.Write(nil, time.Unix(1, 0)))
	require.NoError(t, s.Write([]byte{}, time.Unix(1, 0)))
	assert.Zero(t, s.Stats().Segments, "an empty write must not cut a segment")
}

// TestNewClosesEncoderWhenContainerInitFails proves the half-built-stream
// cleanup path: when the container rejects the writer config after the encoder
// has already been constructed, New must Close that encoder rather than leak it,
// and surface the failure.
func TestNewClosesEncoderWhenContainerInitFails(t *testing.T) {
	t.Parallel()
	var enc *fakeEncoder
	_, err := New(&Config{
		Codec:      newFakeCodec(&fakeCodecOptions{badWriterConfig: true, captured: &enc}),
		SampleRate: 48000,
		Channels:   1,
	})
	require.Error(t, err)
	require.NotNil(t, enc, "the encoder should have been built before the container rejected the config")
	assert.Equal(t, 1, enc.closes, "New must Close the encoder it built when a later step fails")
}

// TestNewClosesEncoderWhenTheCodecPanics: the caller gets no Stream, so nobody
// else can close the encoder.
func TestNewClosesEncoderWhenTheCodecPanics(t *testing.T) {
	t.Parallel()
	var enc *fakeEncoder
	cfg := Config{
		Codec:      newFakeCodec(&fakeCodecOptions{writerErr: errFakeEncoder, panics: true, captured: &enc}),
		SampleRate: 48000,
		Channels:   1,
	}
	require.PanicsWithValue(t, errFakeEncoder, func() { _, _ = New(&cfg) })
	require.NotNil(t, enc, "the encoder should have been built before the panic")
	assert.Equal(t, 1, enc.closes, "the encoder must be released")
}

// TestNewReportsBothErrorsWhenEncoderCloseAlsoFails covers the doubly-unhappy
// path: a later step fails, and closing the encoder to clean up fails too. Both
// causes must appear in the returned error rather than one masking the other.
func TestNewReportsBothErrorsWhenEncoderCloseAlsoFails(t *testing.T) {
	t.Parallel()
	_, err := New(&Config{
		Codec:      newFakeCodec(&fakeCodecOptions{writerErr: errFakeEncoder, closeErr: errFakeClose}),
		SampleRate: 48000,
		Channels:   1,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, errFakeEncoder, "the original failure must be reported")
	require.ErrorIs(t, err, errFakeClose, "the cleanup failure must also be reported")
}

// TestErrorFromEmitIsNotLost: whatever the encoder makes of an error from emit,
// Write and Close must report it, and nothing after the lost audio may be
// published.
func TestErrorFromEmitIsNotLost(t *testing.T) {
	t.Parallel()

	// failNextCut makes one segment cut fail and the later ones succeed.
	failNextCut := func(s *Stream) {
		cut := s.appendSegment
		s.appendSegment = func([]byte) ([]byte, error) {
			s.appendSegment = cut
			return nil, errFakeSegment
		}
	}

	for _, tt := range []struct {
		name      string
		onEmitErr func(error) error
	}{
		{"ignored", func(error) error { return nil }},
		{"replaced", func(error) error { return errFakeEncoder }},
	} {
		t.Run(tt.name+" in Write", func(t *testing.T) {
			t.Parallel()
			s := newTestStream(t, &fakeCodecOptions{onEmitErr: tt.onEmitErr})
			failNextCut(s)

			// Long enough for several segments after the cut that fails.
			err := s.Write(silence(10*testRate, testChannels), testEpoch)
			require.ErrorIs(t, err, ErrFailed)
			require.ErrorIs(t, err, errFakeSegment)
			assert.True(t, s.Stats().Failed)
			assert.Zero(t, s.Stats().Segments)
		})

		t.Run(tt.name+" in Close", func(t *testing.T) {
			t.Parallel()
			var enc *fakeEncoder
			s := newTestStream(t, &fakeCodecOptions{onEmitErr: tt.onEmitErr, tailSamples: aacFrame, captured: &enc})
			// Fill the segment, so that the tail does not fit and forces a cut.
			full := s.targetSamples / aacFrame * aacFrame
			writeSamples(t, s, full, testEpoch)
			require.Equal(t, full, s.pendingSamples)
			failNextCut(s)

			require.ErrorIs(t, s.Close(), errFakeSegment)
			assert.Zero(t, s.Stats().Segments)
			assert.Equal(t, 1, enc.closes, "the encoder must be released once")
		})
	}
}

// TestPanicInWriteLatchesTheStream: a panic leaves the timeline ahead of the
// audio that was encoded, just as an error does.
func TestPanicInWriteLatchesTheStream(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		failAfter int
		failCut   bool
		stall     time.Duration
	}{
		{name: "in the encoder", failAfter: 60},
		{name: "in the cut before a break", failCut: true, stall: 5 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var enc *fakeEncoder
			// With flushErr set, Close fails if it flushes the encoder.
			s := newTestStream(t, &fakeCodecOptions{failAfter: tt.failAfter, panics: true, flushErr: errFakeClose, captured: &enc})
			writeSamples(t, s, testRate, testEpoch)
			if tt.failCut {
				s.appendSegment = func([]byte) ([]byte, error) { panic(errFakeEncoder) }
			}

			at := sampleTime(testRate).Add(tt.stall)
			require.PanicsWithValue(t, errFakeEncoder, func() { _ = s.Write(silence(testRate, testChannels), at) })

			assert.True(t, s.Stats().Failed)
			require.ErrorIs(t, s.Write(silence(testRate, testChannels), at.Add(time.Second)), ErrFailed)
			require.NoError(t, s.Close(), "Close must not flush an encoder that panicked")
			assert.Equal(t, 1, enc.closes, "the encoder must be released")
		})
	}
}

// TestPanicInFlushStillEndsTheStream: the caller of Close gets the panic, but the
// encoder is released and clients stop polling.
func TestPanicInFlushStillEndsTheStream(t *testing.T) {
	t.Parallel()

	var enc *fakeEncoder
	s := newTestStream(t, &fakeCodecOptions{flushErr: errFakeEncoder, panics: true, captured: &enc})
	writeSamples(t, s, testRate, testEpoch)

	require.PanicsWithValue(t, errFakeEncoder, func() { _ = s.Close() })
	assert.Equal(t, 1, enc.closes, "the encoder must be released")
	assert.Contains(t, s.Playlist(), "#EXT-X-ENDLIST")
	assert.False(t, s.Stats().Failed, "Failed is about Write, as after an error from Flush")
	assert.NoError(t, s.Close(), "a second Close has nothing left to do")
}
