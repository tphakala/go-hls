// Package hlshttp serves a live hls.Stream over HTTP.
//
// The handler serves three kinds of resource relative to its mount point: the
// media playlist under PlaylistName, the initialization segment under
// hls.InitSegmentName, and the media segments under the names the playlist
// advertises. Mount it under the directory the playlist URL lives in:
//
//	http.Handle("/live/", http.StripPrefix("/live/", hlshttp.NewHandler(mux)))
//
// It deliberately does nothing else: no auth, no CORS, no logging, no range
// requests, no compression. Wrap it in middleware for any of those; every
// policy decision belongs to the application.
//
// Browsers and proxies may cache the init segment and the media segments, but
// have to check with the handler before each reuse. Every stream numbers its
// segments from zero, so the next stream at the same path serves other audio
// under the same names. The handler's ETag tells them apart.
package hlshttp

import (
	"crypto/rand"
	"net/http"
	"strconv"
	"strings"

	hls "github.com/tphakala/go-hls"
)

// PlaylistName is the path, relative to the handler's mount point, that
// serves the media playlist. Point players at it.
const PlaylistName = "live.m3u8"

const (
	playlistContentType = "application/vnd.apple.mpegurl"
	initContentType     = "video/mp4"
	segmentContentType  = "video/iso.segment"

	// revalidate lets a cache store a response but not reuse it without asking.
	// No max-age is short enough instead: a restart takes seconds, and the new
	// stream then reuses the URLs of the old one.
	revalidate = "no-cache"

	// noStore is for the playlist, which changes on every segment cut, and for
	// a 404, which caches may otherwise keep after the segment has been cut.
	noStore = "no-store"
)

type handler struct {
	s *hls.Stream

	// etag is the entity tag of the init segment and of every media segment.
	// One value is enough, because a tag is only compared with others from the
	// same URL, and there it has to tell one stream from the next.
	etag string
}

// NewHandler returns a handler serving s's playlist, init segment and media
// segments. It is safe for any number of concurrent requests: the Stream read
// side is lock free, so requests never contend with each other or with the
// goroutine writing audio.
//
// Build one handler per stream and keep it. Each has an ETag of its own, so
// what a client cached from one handler is sent again by another.
func NewHandler(s *hls.Stream) http.Handler {
	return handler{s: s, etag: `"` + rand.Text() + `"`}
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	switch name {
	case PlaylistName:
		w.Header().Set("Cache-Control", noStore)
		reply(w, r, []byte(h.s.Playlist()), playlistContentType)
	case hls.InitSegmentName:
		h.replyCacheable(w, r, h.s.InitSegment(), initContentType)
	default:
		// ParseSegmentName accepts only the canonical spelling, so this is
		// the whole of path validation: anything else, including traversal
		// attempts and non-canonical zero-padded names, falls through to 404.
		seq, ok := hls.ParseSegmentName(name)
		if !ok {
			notFound(w, r)
			return
		}
		seg, ok := h.s.Segment(seq)
		if !ok {
			// Evicted from the window, or not yet cut. A client that fell
			// behind treats the 404 as its signal to resync via the playlist.
			notFound(w, r)
			return
		}
		h.replyCacheable(w, r, seg.Data, segmentContentType)
	}
}

func notFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", noStore)
	http.NotFound(w, r)
}

// replyCacheable writes a resource that stays the same for the life of the
// stream, or a 304 if the client already has it.
func (h handler) replyCacheable(w http.ResponseWriter, r *http.Request, body []byte, contentType string) {
	w.Header().Set("Cache-Control", revalidate)
	w.Header().Set("ETag", h.etag)
	if h.cachedBy(r) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	reply(w, r, body, contentType)
}

// cachedBy reports whether the If-None-Match of r names the handler's ETag.
//
// http.ServeContent would evaluate the header too, but it also serves ranges.
// Splitting at every comma is safe although a foreign tag may contain one: a
// tag cannot contain a quote, so no part of it can equal the handler's.
func (h handler) cachedBy(r *http.Request) bool {
	for _, header := range r.Header.Values("If-None-Match") {
		for tag := range strings.SplitSeq(header, ",") {
			tag = strings.TrimSpace(tag)
			// The comparison is the weak one of RFC 9110 section 13.1.2: a proxy
			// that compresses a response marks its tag with W/.
			if tag == "*" || strings.TrimPrefix(tag, "W/") == h.etag {
				return true
			}
		}
	}
	return false
}

// reply writes one complete in-memory resource.
func reply(w http.ResponseWriter, r *http.Request, body []byte, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	// A failed write means the client went away; there is nobody to tell.
	_, _ = w.Write(body)
}
