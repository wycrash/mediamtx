package compatapi

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mcodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/test"
)

func writeFMP4Parts(t *testing.T, fpath string, n int, idrEvery int) {
	writeFMP4PartsAt(t, fpath, n, idrEvery, 0)
}

func mustLoadParts(t *testing.T, fpath string) []fmp4MediaPart {
	t.Helper()
	parts, err := loadFMP4MediaParts(fpath)
	require.NoError(t, err)
	return parts
}

func writeFMP4PartsAt(t *testing.T, fpath string, n int, idrEvery int, ptsOffset uint64) {
	t.Helper()
	f, err := os.Create(fpath)
	require.NoError(t, err)
	defer f.Close()

	init := fmp4.Init{
		Tracks: []*fmp4.InitTrack{
			{
				ID:        1,
				TimeScale: 1000,
				Codec: &mcodecs.H264{
					SPS: test.FormatH264.SPS,
					PPS: test.FormatH264.PPS,
				},
			},
		},
	}
	require.NoError(t, init.Marshal(f))
	for i := 0; i < n; i++ {
		part := fmp4.Part{
			SequenceNumber: uint32(i),
			Tracks: []*fmp4.PartTrack{{
				ID:       1,
				BaseTime: ptsOffset + uint64(i*1000),
				Samples: []*fmp4.Sample{{
					Duration:        1000,
					IsNonSyncSample: idrEvery > 0 && i%idrEvery != 0,
					Payload:         []byte{0, 0, 0, 1, 9, 0xf0},
				}},
			}},
		}
		require.NoError(t, part.Marshal(f))
	}
}

func TestShouldSliceFMP4(t *testing.T) {
	require.False(t, shouldSliceFMP4(5*time.Second, 5*time.Second))
	require.False(t, shouldSliceFMP4(10*time.Second, 5*time.Second))
	require.False(t, shouldSliceFMP4(15*time.Second, 5*time.Second))
	require.True(t, shouldSliceFMP4(16*time.Second, 5*time.Second))
	require.False(t, shouldSliceFMP4(time.Hour, 0))
	require.True(t, shouldSliceFMP4(20*time.Second, 5*time.Second))
}

func TestArchiveWindowSlicesShortEdgeFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mp4")
	b := filepath.Join(dir, "b.mp4")
	c := filepath.Join(dir, "c.mp4")
	for _, p := range []string{a, b, c} {
		writeFMP4Parts(t, p, 10, 2)
	}
	base := time.Unix(1000, 0).UTC()
	var segs []*IndexedSegment
	for i, p := range []string{a, b, c} {
		segs = append(segs, &IndexedSegment{
			Rel:   p,
			Start: base.Add(time.Duration(i) * 10 * time.Second),
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 10, Ready: true},
		})
	}
	from := base.Add(7 * time.Second)

	body := GenerateArchiveWindowM3U8Indexed(conf.RecordFormatFMP4, segs, 10*time.Second, 2*time.Second,
		0, from, from.Add(20*time.Second))

	require.Contains(t, body, "#EXT-X-START:TIME-OFFSET=1.000,PRECISE=YES")
	require.Contains(t, body, "a.mp4?hls=media&off=")
	require.Contains(t, body, "b.mp4?hls=media&sn=")
	require.Contains(t, body, "c.mp4?hls=media&off=")
	require.Equal(t, 2+1+4, strings.Count(body, "#EXTINF:"))

	full := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, segs, 10*time.Second, 2*time.Second, 0, from)
	require.NotContains(t, full, "off=")
}

func TestArchiveWindowMidFileChunkStartsAtZero(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mp4")
	writeFMP4Parts(t, a, 60, 2)
	base := time.Unix(1000, 0).UTC()
	segs := []*IndexedSegment{{
		Rel:   a,
		Start: base,
		fmp4:  fmp4SegMeta{Duration: time.Minute, MoofCount: 60, Ready: true},
	}}
	from := base.Add(38 * time.Second)

	body := GenerateArchiveWindowM3U8Indexed(conf.RecordFormatFMP4, segs, time.Minute, 2*time.Second,
		0, from, from.Add(10*time.Second))

	var uri string
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "hls=media") {
			uri = line
			break
		}
	}
	require.Contains(t, uri, "td=-38000")

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/cam1/"+uri, nil)
	require.NoError(t, serveFMP4ArchivePart(c, a, nil, "cam1"))
	require.Equal(t, http.StatusOK, w.Code)

	var got fmp4.Parts
	require.NoError(t, got.Unmarshal(w.Body.Bytes()))
	require.NotEmpty(t, got)
	require.Equal(t, uint64(0), got[0].Tracks[0].BaseTime)
}

func TestGroupHLSChunksIDRAligned(t *testing.T) {
	parts := make([]fmp4MediaPart, 20)
	for i := range parts {
		parts[i] = fmp4MediaPart{
			Off:      int64(1000 + i*100),
			Len:      100,
			Duration: time.Second,
			HasIDR:   i%2 == 0,
		}
	}
	chunks := groupHLSChunks(parts, 5*time.Second)
	require.GreaterOrEqual(t, len(chunks), 3)
	off0 := parts[0].Off
	for i, ch := range chunks {
		idx := int((ch.Off - off0) / 100)
		require.GreaterOrEqual(t, idx, 0)
		require.Less(t, idx, len(parts))
		if i > 0 {
			require.True(t, parts[idx].HasIDR, "chunk %d must start on IDR", i)
		}
		if i < len(chunks)-1 {
			require.GreaterOrEqual(t, ch.Duration, 5*time.Second, "chunk %d", i)
		}
	}
}

// Parts are cut by partDuration only, so a long GOP can leave a whole file
// without a single IDR-aligned split candidate. Chunk duration must stay
// bounded anyway: one chunk spanning the file makes players stall.
func TestGroupHLSChunksBoundsDurationWithoutIDRCandidates(t *testing.T) {
	parts := make([]fmp4MediaPart, 60)
	for i := range parts {
		parts[i] = fmp4MediaPart{
			Off:      int64(1000 + i*100),
			Len:      100,
			Duration: time.Second,
			HasIDR:   i == 0,
		}
	}

	chunks := groupHLSChunks(parts, 5*time.Second)
	require.Greater(t, len(chunks), 1)

	var total time.Duration
	for i, ch := range chunks {
		require.LessOrEqual(t, ch.Duration, hlsChunkMaxOvershoot*5*time.Second, "chunk %d", i)
		total += ch.Duration
	}
	require.Equal(t, 60*time.Second, total)
}

func TestGenerateArchiveM3U8SlicesLongFMP4(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.mp4")
	writeFMP4Parts(t, path, 20, 2)
	base := time.Unix(1000, 0).UTC()

	whole := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: path, Start: base},
	}, time.Hour, 0, 0)
	require.Contains(t, whole, "#EXTINF:20.000,")
	require.Contains(t, whole, "long.mp4?hls=media&sn=0&td=0")
	require.NotContains(t, whole, "off=")
	require.NotContains(t, whole, "#EXT-X-BYTERANGE")

	sliced := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: path, Start: base},
	}, time.Hour, 5*time.Second, 0)
	require.NotContains(t, sliced, "#EXTINF:20.000,")
	require.Contains(t, sliced, "off=")
	require.Contains(t, sliced, "&n=")
	require.NotContains(t, sliced, "#EXT-X-BYTERANGE")
	require.GreaterOrEqual(t, strings.Count(sliced, "hls=media&off="), 3)
	require.Equal(t, 1, strings.Count(sliced, "#EXT-X-MAP:"))
	require.Contains(t, sliced, "td=0")
	require.Contains(t, sliced, "#EXT-X-TARGETDURATION:")
}

func TestGenerateArchiveM3U8KeepsShortFMP4Whole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "short.mp4")
	writeFMP4Parts(t, path, 10, 1)
	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: path, Start: base},
	}, 10*time.Second, 5*time.Second, 0)
	require.Contains(t, body, "#EXTINF:10.000,")
	require.Contains(t, body, "short.mp4?hls=media&sn=0&td=0")
	require.NotContains(t, body, "off=")
}

func TestGenerateTimeshiftM3U8IndexedFiltersSlicedChunks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hour.mp4")
	writeFMP4Parts(t, path, 60, 1)
	base := time.Unix(1_000_000, 0).UTC()
	edge := base.Add(60 * time.Second)
	body := GenerateTimeshiftM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Rel:    filepath.Base(path),
			common: dir,
			Start:  base,
			fmp4: fmp4SegMeta{
				Duration:  60 * time.Second,
				MoofCount: 60,
				Ready:     true,
				Chunks:    groupHLSChunks(mustLoadParts(t, path), 5*time.Second),
			},
		},
	}, 60*time.Second, 5*time.Second, 0, edge)
	require.NotContains(t, body, "#EXTINF:60.000,")
	require.Contains(t, body, "off=")
	require.LessOrEqual(t, strings.Count(body, "hls=media&off="), 6)
	require.GreaterOrEqual(t, strings.Count(body, "hls=media&off="), 3)
}

func TestServeFMP4ArchivePartSlice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.mp4")
	writeFMP4Parts(t, path, 20, 1)
	parts, err := loadFMP4MediaParts(path)
	require.NoError(t, err)
	require.Len(t, parts, 20)

	chunks := groupHLSChunks(parts, 5*time.Second)
	require.GreaterOrEqual(t, len(chunks), 2)

	ch := chunks[0]
	w := serveHLSPart(t, path, "hls=media&sn=0&td=0&off="+strconv.FormatInt(ch.Off, 10)+"&n="+strconv.Itoa(ch.N))
	require.Equal(t, http.StatusOK, w.Code)
	var got fmp4.Parts
	require.NoError(t, got.Unmarshal(w.Body.Bytes()))
	require.Len(t, got, ch.N)

	w2 := serveHLSPart(t, path, "hls=media&sn=0&td=0")
	require.Equal(t, http.StatusOK, w2.Code)
	var all fmp4.Parts
	require.NoError(t, all.Unmarshal(w2.Body.Bytes()))
	require.Len(t, all, 20)

	bad := serveHLSPart(t, path, "hls=media&off=1")
	require.Equal(t, http.StatusBadRequest, bad.Code)
}

func TestGenerateArchiveM3U8FMP4TdFollowsLastPTS(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mp4")
	b := filepath.Join(dir, "b.mp4")
	writeFMP4PartsAt(t, a, 20, 2, 80)
	writeFMP4PartsAt(t, b, 2, 1, 0)
	base := time.Unix(1000, 0).UTC()

	body := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: a, Start: base},
		{Fpath: b, Start: base.Add(20080 * time.Millisecond)},
	}, time.Hour, 5*time.Second, 0)

	require.NotContains(t, body, "#EXT-X-DISCONTINUITY")
	require.NotContains(t, body, "#EXT-X-GAP")
	require.Contains(t, body, "b.mp4?hls=media&sn=20&td=20080")
	require.NotContains(t, body, "td=20000")

	mediaW := serveHLSPart(t, b, "hls=media&sn=20&td=20080")
	require.Equal(t, http.StatusOK, mediaW.Code)
	var parts fmp4.Parts
	require.NoError(t, parts.Unmarshal(mediaW.Body.Bytes()))
	require.NotEmpty(t, parts)
	require.Equal(t, uint64(20080), parts[0].Tracks[0].BaseTime)
}

func TestGenerateArchiveM3U8FMP4TdStopsAtNextFileStart(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mp4")
	b := filepath.Join(dir, "b.mp4")
	// Frames start 80ms into each file, after the first sample of another
	// track, so a's last frame runs 80ms past b's start.
	writeFMP4PartsAt(t, a, 20, 2, 80)
	writeFMP4PartsAt(t, b, 20, 2, 80)
	base := time.Unix(1000, 0).UTC()

	body := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: a, Start: base},
		{Fpath: b, Start: base.Add(20 * time.Second)},
	}, time.Hour, 5*time.Second, 0)

	require.Contains(t, body, "b.mp4?hls=media&off=")
	require.Contains(t, body, "&td=20000")
	require.NotContains(t, body, "td=20080")
}

func TestTrimFileOverlaps(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	infos := []fmp4PlaylistSeg{
		{name: "a.mp4", start: base, duration: 5053 * time.Millisecond},
		{name: "b.mp4", start: base.Add(4993 * time.Millisecond), duration: 5060 * time.Millisecond},
		{name: "c.mp4", start: base.Add(9986 * time.Millisecond), duration: 5 * time.Second},
		// a clock jump is far larger than an audio/video phase
		{name: "d.mp4", start: base.Add(5 * time.Second), duration: 5 * time.Second},
	}
	trimFileOverlaps(infos)
	require.Equal(t, 4993*time.Millisecond, infos[0].duration)
	require.Equal(t, 4993*time.Millisecond, infos[1].duration)
	require.Equal(t, 5*time.Second, infos[2].duration)
	require.Equal(t, 5*time.Second, infos[3].duration)

	chunks := []fmp4PlaylistSeg{
		{name: "a.mp4", start: base, duration: 30 * time.Second, n: 30, ptsEnd: 30080 * time.Millisecond},
		{name: "a.mp4", start: base.Add(30 * time.Second), duration: 30 * time.Second, n: 30, ptsEnd: 60080 * time.Millisecond},
		{name: "b.mp4", start: base.Add(time.Minute), duration: 30 * time.Second, n: 30},
	}
	trimFileOverlaps(chunks)
	require.Equal(t, 30080*time.Millisecond, chunks[0].ptsEnd)
	require.Equal(t, time.Minute, chunks[1].ptsEnd)
	require.Equal(t, 30*time.Second, chunks[1].duration)
}

func TestFitPartDurationsKeepsSamplesInsideFile(t *testing.T) {
	parts := []fmp4MediaPart{
		{Duration: 6 * time.Second, PTSStart: 0},
		{Duration: 6 * time.Second, PTSStart: 6 * time.Second},
	}
	got := fitPartDurations(parts, time.Minute)
	require.Equal(t, parts, got)

	jumped := []fmp4MediaPart{
		{Duration: time.Second, PTSStart: 0},
		{Duration: 5 * time.Hour, PTSStart: time.Second},
		{Duration: time.Second, PTSStart: 2 * time.Second},
	}
	got = fitPartDurations(jumped, time.Minute)
	require.Equal(t, time.Second, got[1].Duration)
	require.Equal(t, 5*time.Hour, jumped[1].Duration)
}

func TestLongSampleDurationUsesFileRecordingLength(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mp4")
	b := filepath.Join(dir, "b.mp4")
	writeFMP4LongJump(t, a)
	writeFMP4Parts(t, b, 2, 1)
	base := time.Unix(1000, 0).UTC()

	body := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: a, Start: base},
		{Fpath: b, Start: base.Add(20 * time.Second)},
	}, time.Hour, 5*time.Second, 0)

	require.NotContains(t, body, "18000")
	require.Contains(t, body, "b.mp4?hls=media&sn=20&td=20000")
	require.NotContains(t, body, "#EXT-X-DISCONTINUITY")
	target := playlistTargetDuration(body)
	require.Greater(t, target, 0)
	require.LessOrEqual(t, target, 15)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "#EXTINF:") {
			continue
		}
		sec, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ","), 64)
		require.NoError(t, err)
		require.Less(t, sec, 30.0)
	}

	cached := mustLoadParts(t, a)
	require.Greater(t, cached[len(cached)-1].Duration, time.Hour)

	idx := NewIndex()
	idx.pathConfs = map[string]*conf.Path{
		"cam1": {RecordSegmentDuration: conf.Duration(time.Hour)},
	}
	idx.Add("cam1", a, base)
	idx.Add("cam1", a+".next", base.Add(20*time.Second))
	idx.SetFMP4Meta("cam1", a, fmp4SegMeta{Duration: 5 * time.Hour, Ready: true})
	idx.SetFMP4Meta("cam1", a+".next", fmp4SegMeta{Duration: time.Second, Ready: true})

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/cam1/a.mp4?hls=media&sn=0&td=0", nil)
	require.NoError(t, serveFMP4ArchivePart(c, a, idx, "cam1"))
	require.Equal(t, http.StatusOK, w.Code)

	raw, err := os.ReadFile(a)
	require.NoError(t, err)
	huge := binary.BigEndian.AppendUint32(nil, 18_000_000)
	require.True(t, bytes.Contains(raw, huge))
	require.False(t, bytes.Contains(w.Body.Bytes(), huge))

	var got fmp4.Parts
	require.NoError(t, got.Unmarshal(w.Body.Bytes()))
	require.Len(t, got, 20)
	last := got[len(got)-1].Tracks[0].Samples
	require.Equal(t, []uint32{1000, 0}, []uint32{last[0].Duration, last[1].Duration})
	require.Equal(t, uint32(1000), got[0].Tracks[0].Samples[0].Duration)
}

func TestIndexedLongChunkUsesRecordingLengthWhenFileMissing(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	chunks := []hlsMediaChunk{
		{Off: 100, N: 4, Duration: 5 * time.Second, PTSEnd: 5 * time.Second, MoofCount: 4},
		{Off: 200, N: 4, Duration: 18000 * time.Second, PTSStart: 5 * time.Second, PTSEnd: 18005 * time.Second, MoofCount: 4},
	}
	body := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Rel:   "gone.mp4",
			Start: base,
			fmp4: fmp4SegMeta{
				Duration:  5 * time.Hour,
				MoofCount: 8,
				Ready:     true,
				Chunks:    chunks,
			},
		},
		{
			Rel:   "b.mp4",
			Start: base.Add(time.Minute),
			fmp4:  fmp4SegMeta{Duration: 5 * time.Second, MoofCount: 1, Ready: true},
		},
	}, time.Minute, 5*time.Second, 0, time.Time{})

	require.NotContains(t, body, "18000")
	require.Contains(t, body, "off=100")
	require.Contains(t, body, "off=200")
	require.Contains(t, body, "#EXTINF:5.000,")
}

func writeFMP4LongJump(t *testing.T, fpath string) {
	t.Helper()
	f, err := os.Create(fpath)
	require.NoError(t, err)
	defer f.Close()

	init := fmp4.Init{
		Tracks: []*fmp4.InitTrack{{
			ID:        1,
			TimeScale: 1000,
			Codec: &mcodecs.H264{
				SPS: test.FormatH264.SPS,
				PPS: test.FormatH264.PPS,
			},
		}},
	}
	require.NoError(t, init.Marshal(f))
	payload := []byte{0, 0, 0, 1, 9, 0xf0}
	for i := 0; i < 20; i++ {
		samples := []*fmp4.Sample{{Duration: 1000, Payload: payload}}
		base := uint64(i * 1000)
		if i == 19 {
			base = 300_000
			samples = []*fmp4.Sample{
				{Duration: 1000, Payload: payload},
				{Duration: 18_000_000, Payload: payload},
			}
		}
		require.NoError(t, (fmp4.Part{
			SequenceNumber: uint32(i),
			Tracks: []*fmp4.PartTrack{{
				ID:       1,
				BaseTime: base,
				Samples:  samples,
			}},
		}).Marshal(f))
	}
}

func playlistTargetDuration(body string) int {
	const prefix = "#EXT-X-TARGETDURATION:"
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			n, _ := strconv.Atoi(strings.TrimPrefix(line, prefix))
			return n
		}
	}
	return 0
}
