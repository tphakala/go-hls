package hls

import (
	"strconv"
	"strings"
	"time"
)

const (
	// InitSegmentName is the filename the playlist's EXT-X-MAP points at. It
	// is a name rather than a path because nothing here writes to disk; the
	// HTTP layer maps it back to Stream.InitSegment.
	InitSegmentName = "init.mp4"

	// segmentNamePrefix and segmentNameSuffix bracket a media segment's
	// sequence number. The sequence number is written in full rather than
	// zero padded to a fixed width, because a live stream outlives any fixed
	// width: the FFmpeg path's segment%03d.m4s wraps after 1000 segments,
	// which is a little over half an hour at two seconds each.
	segmentNamePrefix = "segment"
	segmentNameSuffix = ".m4s"
)

// Segment is one fragmented-MP4 media segment together with the timeline facts
// the playlist needs to describe it.
type Segment struct {
	// Seq is the media sequence number, counting from zero for the life of
	// the stream. It names the segment and orders the playlist.
	Seq uint64

	// Data is the complete segment: styp, moof and mdat. It is owned by the
	// stream and must be treated as read only; nothing ever writes into a
	// published segment's backing array.
	Data []byte

	// Samples is the per-channel sample count actually contained, summed over
	// the segment's access units. It is the ground truth from which Duration
	// derives, never the nominal target.
	Samples int

	// Duration is the exact playback duration of Samples at the stream's
	// sample rate. Consecutive durations sum without drift; see the carry
	// arithmetic in Stream.
	Duration time.Duration

	// PDT is the wall-clock time of this segment's first sample, for
	// EXT-X-PROGRAM-DATE-TIME.
	PDT time.Time

	// Discontinuity marks a break in the timeline immediately before this
	// segment: the audio fell more than Config.MaxStallGap behind its timestamps,
	// as after a stall, lost audio or a clock that was set forward, or the
	// timestamps went back, as after a clock that was set back. The playlist
	// emits EXT-X-DISCONTINUITY ahead of it.
	Discontinuity bool

	// DiscontinuitySeq is this segment's own discontinuity sequence number,
	// counting every break up to and including its own. It is not what
	// EXT-X-DISCONTINUITY-SEQUENCE reports directly; see
	// segmentWindow.discontinuitySequence, which subtracts this segment's own
	// break because the renderer emits the tag for it separately.
	DiscontinuitySeq uint64
}

// SegmentName returns the playlist filename for a media sequence number.
func SegmentName(seq uint64) string {
	return segmentNamePrefix + strconv.FormatUint(seq, 10) + segmentNameSuffix
}

// ParseSegmentName recovers the media sequence number from a segment filename
// produced by SegmentName. It reports false for anything else, so an HTTP
// handler can reject a bad request without a second validation rule.
func ParseSegmentName(name string) (seq uint64, ok bool) {
	digits, found := strings.CutPrefix(name, segmentNamePrefix)
	if !found {
		return 0, false
	}
	digits, found = strings.CutSuffix(digits, segmentNameSuffix)
	if !found || digits == "" {
		return 0, false
	}
	// Reject a leading '+' or '-', which ParseUint would otherwise accept for
	// '+'.
	if digits[0] < '0' || digits[0] > '9' {
		return 0, false
	}
	seq, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	// Require the canonical spelling, so exactly one name maps to each
	// sequence number. ParseUint alone would accept any number of leading
	// zeros, giving an unbounded family of names for one segment; since this
	// is the only validation applied to the path element, that would let a
	// client mint unlimited distinct cache keys for the same body.
	if SegmentName(seq) != name {
		return 0, false
	}
	return seq, true
}

// minPlaylistTargets is how many target durations of audio the playlist keeps
// listed: RFC 8216 section 6.2.2 forbids removing a segment from a live playlist
// if that leaves less than three.
const minPlaylistTargets = 3

// segmentWindow holds the media segments a live stream serves, and the newest of
// them that its playlist lists.
//
// How long it keeps a segment goes by the audio that follows, which is what makes
// memory use constant no matter how long a stream runs. It cannot go by a count of
// segments: any break in the timeline cuts one short, down to a single access unit.
// The number of segments is therefore bounded only by how short they are. AAC at
// 48 kHz with the default configuration reaches 282 listed and 1,313 served if a
// break follows every access unit.
//
// It is copy on write: push builds a fresh slice rather than shifting one in
// place, so a slice it has published is never written again. That is what lets
// Stream hand the window straight to readers without a lock; see the view type.
//
// segmentWindow is not safe for concurrent use. Stream serialises the push
// side, and a reader only ever sees a slice that is already final.
type segmentWindow struct {
	// served is every segment a client can still fetch, oldest first. listed is
	// the part of it that the playlist lists, always its newest segments.
	served []Segment
	listed []Segment

	// size and minDuration are how many segments and how much audio must stay
	// listed when a segment leaves the playlist. servedDuration is how much audio
	// has to follow a segment before it is dropped.
	size           int
	minDuration    time.Duration
	servedDuration time.Duration
}

// newSegmentWindow returns a window whose playlist lists at least size segments
// of at most segmentDuration each.
//
// RFC 8216 section 6.2.2 keeps a segment available after it leaves the playlist,
// for its own duration plus that of the longest playlist that listed it. The
// longest one possible is size full segments, or three target durations and the
// segment that crosses that limit. When a segment leaves, at most that much audio
// follows it, and it stays for that much again and its own duration. The second
// segmentDuration is slack for audio that arrives in pieces, since the window goes
// by the audio and not by a clock.
func newSegmentWindow(size int, segmentDuration time.Duration) *segmentWindow {
	minDuration := minPlaylistTargets * time.Duration(ceilSeconds(segmentDuration)) * time.Second
	longest := max(time.Duration(size)*segmentDuration, minDuration+segmentDuration)
	return &segmentWindow{
		size:           size,
		minDuration:    minDuration,
		servedDuration: 2 * (longest + segmentDuration),
	}
}

// push appends s, and drops the segments that have been out of the playlist for
// long enough.
//
// The headers are copied into a fresh slice rather than shifted down in place.
// Shifting is one allocation cheaper, but it writes into an array a reader may be
// walking at that moment, since the window is published to playlist and segment
// lookups without a lock. The slice has the exact length for the same reason:
// with room to spare, a caller's append would write into that array too.
//
// The cost is that a dropped segment's Data is released strictly later than an
// in-place overwrite would release it: its header survives in the previous slice
// until the last reader holding it lets go. In practice that is one extra
// segment, about 34 KB at 128 kbps and the default two-second segments, since a
// reader holds the slice for microseconds; the hard bound is one window, roughly
// 500 KB.
func (w *segmentWindow) push(s *Segment) {
	// first and firstListed are the oldest segments to keep and to list. A segment
	// never returns to the playlist, because what follows it only grows.
	first, firstListed := len(w.served), len(w.served)
	after := s.Duration // the audio that follows segment i
	for i := len(w.served) - 1; i >= 0 && after < w.servedDuration; i-- {
		first = i
		if len(w.served)-i < w.size || after < w.minDuration {
			firstListed = i
		}
		after += w.served[i].Duration
	}

	next := make([]Segment, 0, len(w.served)-first+1)
	next = append(next, w.served[first:]...)
	next = append(next, *s)
	w.served = next
	w.listed = next[firstListed-first:]
}

// findSegment returns the segment with the given sequence number from a window
// slice. It reports false once the segment has been dropped, which a client
// that fell too far behind will see as a 404.
//
// A linear scan, which is free at the 15 segments served by default and stays
// cheap well past them: the scan compares one uint64 per served segment, and a
// window large enough for that to matter would already be holding megabytes of
// audio. See BenchmarkSegmentLookup for where it stops being free.
func findSegment(segments []Segment, seq uint64) (Segment, bool) {
	for i := range segments {
		if segments[i].Seq == seq {
			return segments[i], true
		}
	}
	return Segment{}, false
}

// mediaSequence is the sequence number of the oldest listed segment, which
// is what EXT-X-MEDIA-SEQUENCE reports.
func (w *segmentWindow) mediaSequence() uint64 {
	if len(w.listed) == 0 {
		return 0
	}
	return w.listed[0].Seq
}

// discontinuitySequence is the EXT-X-DISCONTINUITY-SEQUENCE value for the
// current window.
//
// RFC 8216 section 6.2.1 defines a segment's discontinuity sequence number as
// this tag's value plus the number of EXT-X-DISCONTINUITY tags preceding that
// segment in the playlist. Segment.DiscontinuitySeq already counts the
// segment's own break, so when the oldest listed segment carries one, the
// renderer also emits its EXT-X-DISCONTINUITY and the client would add it a
// second time. Subtracting it here is what keeps the number a client computes
// for a given segment identical across reloads as the window scrolls, which is
// the entire purpose of the tag.
func (w *segmentWindow) discontinuitySequence() uint64 {
	if len(w.listed) == 0 {
		return 0
	}
	seq := w.listed[0].DiscontinuitySeq
	if w.listed[0].Discontinuity {
		// cutSegment increments the counter before assigning it, so a segment
		// carrying a break always has DiscontinuitySeq >= 1 and this cannot
		// underflow. Guarding for zero here would paper over a broken
		// invariant rather than report it.
		seq--
	}
	return seq
}
