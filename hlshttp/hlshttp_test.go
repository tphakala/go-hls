package hlshttp_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hls "github.com/tphakala/go-hls"
	"github.com/tphakala/go-hls/aachls"
	"github.com/tphakala/go-hls/hlshttp"
)

// newLiveStream builds a real AAC-LC stream and feeds it enough silence that
// at least segment 0 has been cut.
func newLiveStream(t *testing.T) *hls.Stream {
	t.Helper()
	s, err := hls.New(&hls.Config{
		Codec:       aachls.AACLC(),
		SampleRate:  48000,
		Channels:    1,
		BitrateKbps: 32,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	pcm := make([]byte, 48000*2) // one second of 16-bit mono silence
	ts := time.Unix(1_700_000_000, 0)
	for range 5 {
		require.NoError(t, s.Write(pcm, ts))
		ts = ts.Add(time.Second)
	}
	require.True(t, s.Ready(1))
	return s
}

func do(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, http.NoBody))
	return rec
}

func TestServesPlaylist(t *testing.T) {
	t.Parallel()
	s := newLiveStream(t)
	h := hlshttp.NewHandler(s)

	rec := do(h, http.MethodGet, "/"+hlshttp.PlaylistName)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/vnd.apple.mpegurl", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, s.Playlist(), rec.Body.String())
}

func TestServesInitSegment(t *testing.T) {
	t.Parallel()
	s := newLiveStream(t)
	h := hlshttp.NewHandler(s)

	rec := do(h, http.MethodGet, "/"+hls.InitSegmentName)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "video/mp4", rec.Header().Get("Content-Type"))
	assert.Equal(t, s.InitSegment(), rec.Body.Bytes())
}

func TestServesMediaSegment(t *testing.T) {
	t.Parallel()
	s := newLiveStream(t)
	h := hlshttp.NewHandler(s)

	seg, ok := s.Segment(0)
	require.True(t, ok)
	rec := do(h, http.MethodGet, "/"+hls.SegmentName(0))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "video/iso.segment", rec.Header().Get("Content-Type"))
	assert.Equal(t, seg.Data, rec.Body.Bytes())
}

// doIfNoneMatch is do for a cache that asks whether its copy is still good.
func doIfNoneMatch(h http.Handler, method, path string, etags ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	for _, etag := range etags {
		req.Header.Add("If-None-Match", etag)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Every stream numbers its segments from zero, so the one that replaces it,
// after a restart or a failure, serves other audio under the same URLs.
func TestNextStreamIsNotServedFromCache(t *testing.T) {
	t.Parallel()
	before := hlshttp.NewHandler(newLiveStream(t))
	after := hlshttp.NewHandler(newLiveStream(t))

	for _, path := range []string{"/" + hls.InitSegmentName, "/" + hls.SegmentName(0)} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			cached := do(before, http.MethodGet, path)
			require.Equal(t, http.StatusOK, cached.Code)
			assert.Equal(t, "no-cache", cached.Header().Get("Cache-Control"), "a cache must ask before every reuse")
			etag := cached.Header().Get("ETag")
			require.Regexp(t, `^"[!#-~]+"$`, etag)

			for _, method := range []string{http.MethodGet, http.MethodHead} {
				same := doIfNoneMatch(before, method, path, etag)
				assert.Equal(t, http.StatusNotModified, same.Code, "%s from the same stream", method)
				assert.Zero(t, same.Body.Len())
				assert.Equal(t, etag, same.Header().Get("ETag"))
				assert.Equal(t, "no-cache", same.Header().Get("Cache-Control"))

				next := doIfNoneMatch(after, method, path, etag)
				assert.Equal(t, http.StatusOK, next.Code, "%s from the next stream", method)
				assert.NotEqual(t, etag, next.Header().Get("ETag"))
			}
		})
	}
}

func TestIfNoneMatch(t *testing.T) {
	t.Parallel()
	h := hlshttp.NewHandler(newLiveStream(t))
	path := "/" + hls.SegmentName(0)
	etag := do(h, http.MethodGet, path).Header().Get("ETag")
	require.NotEmpty(t, etag)

	for _, tc := range []struct {
		name  string
		etags []string
		want  int
	}{
		{"weakened by a proxy", []string{"W/" + etag}, http.StatusNotModified},
		{"last of a list", []string{`"other", ` + etag}, http.StatusNotModified},
		{"second header line", []string{`"other"`, etag}, http.StatusNotModified},
		{"any", []string{"*"}, http.StatusNotModified},
		{"another tag", []string{`"other"`}, http.StatusOK},
		{"without its quotes", []string{strings.Trim(etag, `"`)}, http.StatusOK},
		{"empty", []string{""}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, doIfNoneMatch(h, http.MethodGet, path, tc.etags...).Code)
		})
	}

	// Only a response that would be a 200 may become a 304.
	assert.Equal(t, http.StatusNotFound, doIfNoneMatch(h, http.MethodGet, "/"+hls.SegmentName(999999), "*").Code)
	assert.Equal(t, http.StatusOK, doIfNoneMatch(h, http.MethodGet, "/"+hlshttp.PlaylistName, "*").Code)
}

func TestUnknownPathsAre404(t *testing.T) {
	t.Parallel()
	s := newLiveStream(t)
	h := hlshttp.NewHandler(s)

	for _, path := range []string{
		"/",
		"/nope.mp3",
		"/segment01.m4s",     // non-canonical name must not alias segment 1
		"/segment999999.m4s", // valid name, but far ahead of the window
		"/../" + hlshttp.PlaylistName,
	} {
		rec := do(h, http.MethodGet, path)
		assert.Equal(t, http.StatusNotFound, rec.Code, "path %q", path)
		// A 404 may be cached by default, and the segment can exist a moment later.
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "path %q", path)
	}
}

func TestNonGetIs405(t *testing.T) {
	t.Parallel()
	s := newLiveStream(t)
	h := hlshttp.NewHandler(s)

	rec := do(h, http.MethodPost, "/"+hlshttp.PlaylistName)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "GET, HEAD", rec.Header().Get("Allow"))
}

func TestHeadReturnsHeadersOnly(t *testing.T) {
	t.Parallel()
	s := newLiveStream(t)
	h := hlshttp.NewHandler(s)

	rec := do(h, http.MethodHead, "/"+hlshttp.PlaylistName)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, strconv.Itoa(len(s.Playlist())), rec.Header().Get("Content-Length"))
	assert.Zero(t, rec.Body.Len())
}

// FuzzHandlerPath drives the handler with arbitrary request paths against a
// live stream. The handler serves attacker-controlled path strings, so it must
// never panic and must always produce a valid, bounded response: one of the
// three known content types with a 200, or a 404, and never a 5xx or a segment
// body under the wrong name.
func FuzzHandlerPath(f *testing.F) {
	s, err := hls.New(&hls.Config{
		Codec:       aachls.AACLC(),
		SampleRate:  48000,
		Channels:    1,
		BitrateKbps: 32,
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })
	pcm := make([]byte, 48000*2)
	ts := time.Unix(1_700_000_000, 0)
	for range 5 {
		if err := s.Write(pcm, ts); err != nil {
			f.Fatal(err)
		}
		ts = ts.Add(time.Second)
	}
	h := hlshttp.NewHandler(s)

	for _, seed := range []string{
		"/live.m3u8", "/init.mp4", "/segment0.m4s", "/", "/../live.m3u8",
		"/segment0.m4s/../init.mp4", "/%2e%2e/live.m3u8", "/segment0.m4s\x00",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, path string) {
		req, err := http.NewRequest(http.MethodGet, "http://x"+path, http.NoBody)
		if err != nil {
			t.Skip() // not a path this server could ever receive
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		// The request method is always GET, so the handler's only outcomes are
		// serving a known resource (200) or refusing an unknown path (404):
		// never a 5xx, and never a 405 (that needs a non-GET/HEAD method).
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Fatalf("path %q produced status %d, want 200 or 404", path, rec.Code)
		}
		// A 200 must carry one of the three content types the handler serves,
		// so no path can smuggle a body out under an unexpected type.
		if rec.Code == http.StatusOK {
			switch ct := rec.Header().Get("Content-Type"); ct {
			case "application/vnd.apple.mpegurl", "video/mp4", "video/iso.segment":
			default:
				t.Fatalf("path %q served 200 with unexpected content type %q", path, ct)
			}
		}
	})
}
