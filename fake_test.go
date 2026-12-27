package hls

import (
	"encoding/binary"
	"errors"

	m4a "github.com/tphakala/go-m4a"
)

// The fakes below deliberately avoid the real codec. Two reasons: the AAC
// encoder this package will ship with does not exist yet, and testing against
// a codec that is not the production one is the only way to prove the muxer is
// actually codec neutral rather than merely claiming to be.
//
// go-m4a's FLAC path is used for the container side because it is the least
// constrained: it accepts every sample rate Config allows, needs only a valid
// STREAMINFO (see fakeFLACStreamInfo), and has no priming of its own, so the
// test can vary frame size and encoder delay independently of what any real
// codec would do.

const (
	// flacStreamInfoLen is the fixed size of a FLAC STREAMINFO metadata block.
	// go-m4a also checks the sample rate, channel count and bit depth inside it.
	flacStreamInfoLen = 34

	// fakeAUBytesPerSample sizes a fake access unit so segments have a
	// plausible byte size without encoding anything.
	fakeAUBytesPerSample = 2
)

// errFakeEncoder is returned by a fake encoder configured to fail.
var (
	errFakeEncoder = errors.New("fake encoder failure")
	errFakeClose   = errors.New("fake encoder close failure")

	// errFakeClosedTwice is returned by the second Close of a fake encoder, so
	// that every test expecting a clean Close also checks that the stream closes
	// its encoder only once.
	errFakeClosedTwice = errors.New("fake encoder closed twice")
)

// fakeEncoder emits deterministic access units without coding any audio.
//
// It reuses one scratch buffer across every emit, which is what makes it a
// real test of the EmitFunc borrowing contract: if the muxer retained the
// slice instead of letting go-m4a copy it, every access unit in a segment
// would end up with the last unit's contents.
type fakeEncoder struct {
	channels   int
	sampleRate int

	// frameSizes is cycled to determine each access unit's sample count. A
	// single-entry slice models a fixed-frame codec such as AAC-LC.
	frameSizes []int
	frameIdx   int

	// delay is the priming sample count reported to the container.
	delay int

	// pending is the sample count buffered but not yet large enough to emit.
	pending int

	// tailSamples is emitted by Flush, modelling an encoder that holds a
	// lookahead frame back until the stream ends.
	tailSamples int

	// flushHook runs inside Flush, immediately after the tail access unit has
	// been handed to the muxer. That is the one instant at which a test can
	// observe what a reader would see PART WAY through Close: the tail may have
	// forced a segment cut, and that cut publishes a snapshot, while Close has
	// not yet published its own final one. Since the read side takes no lock,
	// the hook can call straight into Playlist or Stats from here even though
	// the stream mutex is held. That is a hard dependency, not a convenience:
	// sync.Mutex is not reentrant, so if any read path ever takes it again this
	// self-deadlocks, and the symptom is a test-binary timeout rather than a
	// failed assertion.
	//
	// It runs only after a tail unit was emitted, so a stream configured with
	// no tail, or one whose flush fails, never calls it. A test relying on the
	// hook must assert that it ran.
	flushHook func()

	// failAfter, when positive, makes the encoder fail once it has emitted
	// that many access units.
	failAfter int

	// flushErr and closeErr make Flush and Close fail, so the stream's
	// teardown error paths are reachable.
	flushErr error
	closeErr error

	// panics makes the encoder panic with the error that failAfter or flushErr
	// would make it return.
	panics bool

	// onEmitErr, when set, decides what the encoder makes of an error from emit.
	// It carries on if that is nil.
	onEmitErr func(error) error

	// stamp is the byte written into every sample of the next access unit,
	// recorded per unit so a test can check the muxer preserved each one
	// rather than aliasing the reused scratch buffer.
	stamps []byte

	emitted int
	closed  bool
	scratch []byte
}

// emitOne hands one access unit of the given sample count to emit, reusing the
// scratch buffer and filling it with a value derived from the emit index so a
// test can tell units apart.
func (f *fakeEncoder) emitOne(samples int, emit EmitFunc) error {
	if f.failAfter > 0 && f.emitted >= f.failAfter {
		return f.fail(errFakeEncoder)
	}
	size := samples * fakeAUBytesPerSample
	if cap(f.scratch) < size {
		f.scratch = make([]byte, size)
	}
	f.scratch = f.scratch[:size]
	// A stamp that is never a plausible container byte, so a test can look for
	// it in the payload without matching box headers by accident. Cycling
	// through the high half keeps consecutive units distinguishable.
	stamp := byte(0x80 + f.emitted%0x7f)
	for i := range f.scratch {
		f.scratch[i] = stamp
	}
	f.stamps = append(f.stamps, stamp)
	f.emitted++
	err := emit(f.scratch, samples)
	if err != nil && f.onEmitErr != nil {
		return f.onEmitErr(err)
	}
	return err
}

// fail returns err, or panics with it if the encoder is configured to.
func (f *fakeEncoder) fail(err error) error {
	if f.panics {
		panic(err)
	}
	return err
}

func (f *fakeEncoder) EncodeInterleaved(pcm []byte, emit EmitFunc) error {
	f.pending += len(pcm) / (f.channels * bytesPerSample)
	for {
		size := f.frameSizes[f.frameIdx%len(f.frameSizes)]
		if f.pending < size {
			return nil
		}
		f.pending -= size
		f.frameIdx++
		if err := f.emitOne(size, emit); err != nil {
			return err
		}
	}
}

func (f *fakeEncoder) Flush(emit EmitFunc) error {
	if f.flushErr != nil {
		return f.fail(f.flushErr)
	}
	if f.tailSamples <= 0 {
		return nil
	}
	samples := f.tailSamples
	f.tailSamples = 0
	if err := f.emitOne(samples, emit); err != nil {
		return err
	}
	if f.flushHook != nil {
		f.flushHook()
	}
	return nil
}

func (f *fakeEncoder) DecoderConfig() []byte { return fakeFLACStreamInfo(f.sampleRate, f.channels) }

// fakeFLACStreamInfo builds a populated 34-byte FLAC STREAMINFO. go-m4a's
// fragmented writer rejects an all-zero block (it cannot defer STREAMINFO and
// needs the finalized block up front), cross-checks the declared sample rate
// and channel count against the WriterConfig, and rejects a bit depth below 4,
// so the fake must hand it a real block that agrees with the configured stream
// and declares its 16-bit depth.
func fakeFLACStreamInfo(sampleRate, channels int) []byte {
	si := make([]byte, flacStreamInfoLen)
	const blockSize = 1024
	binary.BigEndian.PutUint16(si[0:2], blockSize) // min block size
	binary.BigEndian.PutUint16(si[2:4], blockSize) // max block size
	// Packed 8 bytes: sampleRate(20) | channels-1(3) | bitsPerSample-1(5) |
	// totalSamples(36, left zero for an unknown-length live stream).
	const bitsPerSample = 16
	packed := uint64(sampleRate)<<44 | //nolint:gosec // rates in test are within the 20-bit FLAC field
		uint64(channels-1)<<41 | //nolint:gosec // channels is 1 or 2, validated by Config
		uint64(bitsPerSample-1)<<36
	binary.BigEndian.PutUint64(si[10:18], packed)
	return si
}
func (f *fakeEncoder) Delay() int { return f.delay }

func (f *fakeEncoder) Close() error {
	if f.closed {
		return errFakeClosedTwice
	}
	f.closed = true
	return f.closeErr
}

// fakeCodecOptions configures the codec returned by newFakeCodec.
type fakeCodecOptions struct {
	name        string
	frameSizes  []int
	delay       int
	tailSamples int
	failAfter   int
	flushHook   func()

	// flushErr and closeErr make the encoder's teardown fail.
	flushErr error
	closeErr error

	// panics makes the codec panic where failAfter, flushErr or writerErr would
	// make it return an error.
	panics bool

	// onEmitErr decides what the encoder makes of an error from emit; nil
	// returns it as it is.
	onEmitErr func(error) error

	// encoderErr makes construction of the encoder fail; writerErr makes the
	// container configuration fail after the encoder already exists.
	encoderErr error
	writerErr  error

	// nilEncoder makes the constructor return (nil, nil), the shape that would
	// otherwise panic inside New.
	nilEncoder bool

	// badWriterConfig makes writerConfig return successfully but with a
	// STREAMINFO go-m4a rejects, so New fails inside m4a.InitSegment rather
	// than in the codec's own writerConfig. That is the path that must still
	// Close the encoder it already built.
	badWriterConfig bool

	// captured receives the encoder once built, so a test can inspect it.
	captured **fakeEncoder
}

// newFakeCodec builds a Codec backed by fakeEncoder.
func newFakeCodec(opts *fakeCodecOptions) Codec {
	if len(opts.frameSizes) == 0 {
		opts.frameSizes = []int{1024}
	}
	name := opts.name
	if name == "" {
		name = "fake"
	}
	maxFrame := 0
	for _, n := range opts.frameSizes {
		if n > maxFrame {
			maxFrame = n
		}
	}
	return Codec{
		Name:            name,
		MaxFrameSamples: maxFrame,
		NewEncoder: func(cfg EncoderConfig) (FrameEncoder, error) {
			if opts.encoderErr != nil {
				return nil, opts.encoderErr
			}
			if opts.nilEncoder {
				return nil, nil //nolint:nilnil // deliberately the malformed shape New must reject
			}
			enc := &fakeEncoder{
				channels:    cfg.Channels,
				sampleRate:  cfg.SampleRate,
				frameSizes:  opts.frameSizes,
				delay:       opts.delay,
				tailSamples: opts.tailSamples,
				failAfter:   opts.failAfter,
				flushHook:   opts.flushHook,
				flushErr:    opts.flushErr,
				closeErr:    opts.closeErr,
				panics:      opts.panics,
				onEmitErr:   opts.onEmitErr,
			}
			if opts.captured != nil {
				*opts.captured = enc
			}
			return enc, nil
		},
		WriterConfig: func(cfg EncoderConfig, enc FrameEncoder) (m4a.WriterConfig, error) {
			if opts.writerErr != nil {
				return m4a.WriterConfig{}, enc.(*fakeEncoder).fail(opts.writerErr)
			}
			streamInfo := enc.DecoderConfig()
			if opts.badWriterConfig {
				// A STREAMINFO shorter than the fixed 34 bytes: valid to return
				// here, but rejected by go-m4a's fragmented constructors.
				streamInfo = streamInfo[:10]
			}
			return m4a.WriterConfig{
				Codec:        m4a.CodecFLAC,
				SampleRate:   cfg.SampleRate,
				Channels:     cfg.Channels,
				STREAMINFO:   streamInfo,
				EncoderDelay: enc.Delay(),
			}, nil
		},
	}
}

// silence returns samples worth of interleaved 16-bit PCM for channels.
func silence(samples, channels int) []byte {
	return make([]byte, samples*channels*bytesPerSample)
}
