package compatapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	tscodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/test"
)

func writeTestKeyframeTS(t *testing.T, path string, idrByte byte) {
	t.Helper()
	var buf bytes.Buffer
	track := &mpegts.Track{Codec: &tscodecs.H264{}}
	w := &mpegts.Writer{W: &buf, Tracks: []*mpegts.Track{track}}
	require.NoError(t, w.Initialize())
	require.NoError(t, w.WriteH264(track, 0, 0, [][]byte{
		testPreviewH264SPS,
		{8},          // PPS
		{5, idrByte}, // IDR (unique payload per file)
	}))
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o644))
}

func TestTimelapseDownloadRegexp(t *testing.T) {
	m := timelapseDownloadRegexp.FindStringSubmatch("cam1/timelapse-1786643672-3600.mp4")
	require.Equal(t, []string{
		"cam1/timelapse-1786643672-3600.mp4",
		"cam1",
		"1786643672",
		"3600",
	}, m)

	m = timelapseDownloadRegexp.FindStringSubmatch("group/cam1/timelapse-1000-60.mp4")
	require.Equal(t, "group/cam1", m[1])
	require.Equal(t, "1000", m[2])
	require.Equal(t, "60", m[3])
}

func TestParseTimelapseQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("defaults", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/cam1/timelapse-1-60.mp4", nil)
		interval, fps, err := parseTimelapseQuery(ctx)
		require.NoError(t, err)
		require.Equal(t, time.Second, interval)
		require.Equal(t, 25, fps)
	})

	t.Run("custom", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/cam1/timelapse-1-60.mp4?interval=5&fps=30", nil)
		interval, fps, err := parseTimelapseQuery(ctx)
		require.NoError(t, err)
		require.Equal(t, 5*time.Second, interval)
		require.Equal(t, 30, fps)
	})

	t.Run("invalid interval", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/cam1/timelapse-1-60.mp4?interval=0", nil)
		_, _, err := parseTimelapseQuery(ctx)
		require.Error(t, err)
	})

	t.Run("invalid fps", func(t *testing.T) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/cam1/timelapse-1-60.mp4?fps=99", nil)
		_, _, err := parseTimelapseQuery(ctx)
		require.Error(t, err)
	})
}

func TestBuildTimelapseMP4(t *testing.T) {
	dir := t.TempDir()
	base := time.Unix(1_700_000_000, 0).UTC()

	paths := make([]string, 3)
	for i := 0; i < 3; i++ {
		paths[i] = filepath.Join(dir, "seg"+string(rune('a'+i))+".ts")
		writeTestKeyframeTS(t, paths[i], byte(10+i))
	}

	idx := NewIndex()
	idx.Add("cam1", paths[0], base)
	idx.Add("cam1", paths[1], base.Add(10*time.Second))
	idx.Add("cam1", paths[2], base.Add(20*time.Second))

	mp4, err := BuildTimelapseMP4(idx, "cam1", base, 30*time.Second, 10*time.Second, 25)
	require.NoError(t, err)
	require.Greater(t, len(mp4), 100)
	require.Equal(t, []byte("ftyp"), mp4[4:8])

	_, err = BuildTimelapseMP4(idx, "missing", base, time.Minute, time.Second, 25)
	require.ErrorIs(t, err, errNoVideoKeyframe)
}

func TestBuildTimelapseMP4DedupesSameSegment(t *testing.T) {
	dir := t.TempDir()
	base := time.Unix(1_700_000_100, 0).UTC()
	segPath := filepath.Join(dir, "only.ts")
	writeTestKeyframeTS(t, segPath, 42)

	idx := NewIndex()
	idx.Add("cam1", segPath, base)

	mp4, err := BuildTimelapseMP4(idx, "cam1", base, 5*time.Second, time.Second, 10)
	require.NoError(t, err)
	require.Greater(t, len(mp4), 100)
}

func TestOnTimelapseMP4(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	base := time.Unix(1_700_000_200, 0).UTC()
	segPath := filepath.Join(dir, "a.ts")
	writeTestKeyframeTS(t, segPath, 7)

	idx := NewIndex()
	idx.Add("cam1", segPath, base)

	s := &Server{
		PathConfs: map[string]*conf.Path{
			"cam1": {Name: "cam1"},
		},
		AuthManager: test.NilAuthManager,
		Parent:      test.NilLogger,
		Index:       idx,
	}

	r := gin.New()
	r.NoRoute(s.onRequest)

	req := httptest.NewRequest(http.MethodGet,
		"/cam1/timelapse-1700000200-30.mp4?interval=10&fps=25", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "video/mp4", w.Header().Get("Content-Type"))
	require.Contains(t, w.Header().Get("Content-Disposition"), "timelapse-1700000200-30.mp4")
	require.Greater(t, w.Body.Len(), 100)
	require.Equal(t, []byte("ftyp"), w.Body.Bytes()[4:8])

	req = httptest.NewRequest(http.MethodHead,
		"/cam1/timelapse-1700000200-30.mp4", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 0, w.Body.Len())
}
