package compatapi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mcodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/stretchr/testify/require"
)

func TestBuildRanges(t *testing.T) {
	segDur := 10 * time.Second
	base := time.Unix(1000, 0).UTC()

	segments := []*recordstore.Segment{
		{Start: base},
		{Start: base.Add(10 * time.Second)},
		{Start: base.Add(20 * time.Second)},
		// gap
		{Start: base.Add(60 * time.Second)},
		{Start: base.Add(70 * time.Second)},
	}

	ranges := BuildRanges(segments, segDur)
	require.Equal(t, []RecordingRange{
		{From: 1000, Duration: 30},
		{From: 1060, Duration: 20},
	}, ranges)
}

func TestBuildRangesDoesNotFillRealGaps(t *testing.T) {
	// 1h nominal (MediaMTX default) used to merge holes up to 2h — that makes the
	// DVR player jump across missing video.
	segDur := time.Hour
	base := time.Unix(1_000_000, 0).UTC()
	segments := []*recordstore.Segment{
		{Start: base},
		{Start: base.Add(time.Hour)},
		// 10-minute hole
		{Start: base.Add(2*time.Hour + 10*time.Minute)},
	}
	ranges := BuildRanges(segments, segDur)
	require.Equal(t, []RecordingRange{
		{From: 1_000_000, Duration: 7200},
		{From: 1_000_000 + 2*3600 + 600, Duration: 3600},
	}, ranges)
}

func TestFillSegsMetaDoesNotBridgeArchiveGaps(t *testing.T) {
	nominal := time.Hour
	base := time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC)
	segs := []*IndexedSegment{
		{Start: base},
		{Start: base.Add(2 * time.Hour)}, // same disk after round-robin / a real hole
	}
	fillSegsMeta(segs, nil, nil, nominal, time.Second)
	require.Equal(t, nominal, segs[0].fmp4.Duration)

	var ranges []RecordingRange
	for _, s := range segs {
		ranges = appendRecordingRange(ranges, s.Start, s.fmp4.Duration, nominal)
	}
	require.Len(t, ranges, 2, "a hole larger than segmentDuration must stay a hole in recording_status")
	require.Equal(t, base.Unix(), ranges[0].From)
	require.Equal(t, int64(nominal.Seconds()), ranges[0].Duration)
}

func TestAppendRecordingRangeFillsHoleFromSecondDisk(t *testing.T) {
	nominal := 5 * time.Second
	base := time.Unix(1_000_000, 0).UTC()
	ranges := appendRecordingRange(nil, base, nominal, nominal)
	ranges = appendRecordingRange(ranges, base.Add(10*time.Second), nominal, nominal)
	require.Len(t, ranges, 2)

	ranges = appendRecordingRange(ranges, base.Add(5*time.Second), nominal, nominal)
	require.Len(t, ranges, 1, "a later disk's segment must fill the hole, not be dropped")
	require.Equal(t, base.Unix(), ranges[0].From)
	require.Equal(t, int64(15), ranges[0].Duration)
}

func TestFillSegsMetaRewritesInflatedSnapshotDuration(t *testing.T) {
	nominal := time.Hour
	base := time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC)
	segs := []*IndexedSegment{
		{Start: base, fmp4: fmp4SegMeta{Duration: 2 * time.Hour, Ready: true}},
		{Start: base.Add(2 * time.Hour), fmp4: fmp4SegMeta{Duration: time.Hour, Ready: true}},
	}
	fillSegsMeta(segs, nil, nil, nominal, time.Second)
	require.Equal(t, nominal, segs[0].fmp4.Duration)
}

func TestBuildRangesClampsFutureTail(t *testing.T) {
	now := time.Unix(2000, 0).UTC()
	segs := []timedSeg{
		{Start: time.Unix(1990, 0).UTC(), Duration: time.Hour},
	}
	ranges := buildRanges(segs, time.Hour, now)
	require.Equal(t, []RecordingRange{
		{From: 1990, Duration: 10},
	}, ranges)
}

func TestParseUnixQuery(t *testing.T) {
	v, ok := parseUnixQuery("1786647210000")
	require.True(t, ok)
	require.Equal(t, int64(1786647210), v)

	v, ok = parseUnixQuery("1786647210")
	require.True(t, ok)
	require.Equal(t, int64(1786647210), v)

	_, ok = parseUnixQuery("")
	require.False(t, ok)
}

func TestBuildRangesJSONFilterLimitResolution(t *testing.T) {
	ranges := []RecordingRange{
		{From: 1000, Duration: 20},
		{From: 1030, Duration: 10},
		{From: 2000, Duration: 50},
	}

	q := parseRangesQuery(func(k string) string {
		switch k {
		case "closed_at_gte":
			return "1025"
		case "opened_at_lte":
			return "1040"
		case "limit":
			return "1000"
		case "resolution":
			return "0"
		default:
			return ""
		}
	})
	out := buildRangesJSON(ranges, q)
	require.Equal(t, 1, out.EstimatedCount)
	require.Equal(t, []DVRRange{
		{Duration: 10, From: 1030, OpenedAt: 1030, ClosedAt: 1040},
	}, out.Ranges)

	q = parseRangesQuery(func(k string) string {
		switch k {
		case "closed_at_gte":
			return "1010"
		case "opened_at_lte":
			return "2000"
		case "limit":
			return "1"
		default:
			return ""
		}
	})
	out = buildRangesJSON(ranges, q)
	require.Equal(t, 3, out.EstimatedCount)
	require.Len(t, out.Ranges, 1)
	require.Equal(t, int64(1000), out.Ranges[0].From)

	q = parseRangesQuery(func(k string) string {
		if k == "resolution" {
			return "15"
		}
		return ""
	})
	out = buildRangesJSON(ranges[:2], q)
	require.Equal(t, 1, out.EstimatedCount)
	require.Equal(t, DVRRange{Duration: 40, From: 1000, OpenedAt: 1000, ClosedAt: 1040}, out.Ranges[0])
}

func TestBuildRangesJSONMillisecondsFilter(t *testing.T) {
	ranges := []RecordingRange{
		{From: 1786646565, Duration: 1211},
	}
	q := parseRangesQuery(func(k string) string {
		switch k {
		case "closed_at_gte":
			return "1786647210000"
		case "opened_at_lte":
			return "1786648110000"
		default:
			return ""
		}
	})
	out := buildRangesJSON(ranges, q)
	require.Equal(t, 1, out.EstimatedCount)
	require.Equal(t, DVRRange{
		Duration: 1211,
		From:     1786646565,
		OpenedAt: 1786646565,
		ClosedAt: 1786647776,
	}, out.Ranges[0])
}

func TestGenerateM3U8(t *testing.T) {
	base := time.Unix(1758456000, 0).UTC()
	segments := []*recordstore.Segment{
		{Fpath: filepath.Join("cam", "a.ts"), Start: base},
		{Fpath: filepath.Join("cam", "b.ts"), Start: base.Add(10 * time.Second)},
		{Fpath: filepath.Join("cam", "c.ts"), Start: base.Add(40 * time.Second)}, // discontinuity
	}

	body := GenerateM3U8(segments, 10*time.Second, 180)
	require.Contains(t, body, "#EXT-X-PLAYLIST-TYPE:VOD")
	require.Contains(t, body, "#EXTINF:10.0,")
	require.Contains(t, body, "a.ts")
	require.Contains(t, body, "b.ts")
	require.Contains(t, body, "c.ts")
	require.Contains(t, body, "#EXT-X-DISCONTINUITY")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:2025-09-21T15:00:00.000+03:00")
	// Hole at +40s: PDT is the file start, not origin+2*segment (15:00:20).
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:2025-09-21T15:00:40.000+03:00")
	require.NotContains(t, body, "#EXT-X-PROGRAM-DATE-TIME:2025-09-21T15:00:20.000+03:00")
	require.Contains(t, body, "#EXT-X-ENDLIST")
}

func TestGenerateArchiveM3U8FMP4(t *testing.T) {
	dir := t.TempDir()

	writeSeg := func(name string, moofs int) string {
		t.Helper()
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		require.NoError(t, err)
		defer f.Close()

		init := fmp4.Init{
			Tracks: []*fmp4.InitTrack{
				{
					ID:        1,
					TimeScale: 1000,
					Codec: &mcodecs.H264{
						SPS: []byte{
							0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xa0,
							0x3d, 0xa1, 0x00, 0x00, 0x03, 0x00, 0x01, 0x00,
							0x00, 0x03, 0x00, 0x32, 0x8f, 0x18, 0x32, 0x48,
						},
						PPS: []byte{0x68, 0xee, 0x3c, 0xb0},
					},
				},
			},
		}
		require.NoError(t, init.Marshal(f))
		for i := 0; i < moofs; i++ {
			part := fmp4.Part{
				SequenceNumber: uint32(i),
				Tracks: []*fmp4.PartTrack{
					{
						ID:       1,
						BaseTime: uint64(i * 1000),
						Samples: []*fmp4.Sample{
							{Duration: 1000, Payload: []byte{0, 0, 0, 1, 9, 0xf0}},
						},
					},
				},
			}
			require.NoError(t, part.Marshal(f))
		}
		return path
	}

	a := writeSeg("a.mp4", 2)
	b := writeSeg("b.mp4", 3)

	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: a, Start: base},
		{Fpath: b, Start: base.Add(12 * time.Second)},
	}, 10*time.Second, 0, 0)

	require.Equal(t, 1, strings.Count(body, "#EXT-X-MAP:"))
	require.Contains(t, body, `#EXT-X-MAP:URI="a.mp4?hls=init"`)
	require.NotContains(t, body, `#EXT-X-MAP:URI="b.mp4?hls=init"`)
	require.NotContains(t, body, "#EXT-X-DISCONTINUITY")
	require.NotContains(t, body, "#EXT-X-BYTERANGE")
	require.Contains(t, body, "a.mp4?hls=media&sn=0&td=0")
	require.Contains(t, body, "b.mp4?hls=media&sn=2&td=2000")
	require.Contains(t, body, "#EXTINF:2.000,")
	require.Contains(t, body, "#EXTINF:3.000,")
	require.Contains(t, body, "#EXT-X-TARGETDURATION:3")
	require.NotContains(t, body, "#EXTINF:10.000,")
	require.NotContains(t, body, "#EXTINF:12.000,")
}

func TestGenerateArchiveM3U8FMP4DiscontinuityOnGap(t *testing.T) {
	dir := t.TempDir()

	writeSeg := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		require.NoError(t, err)
		defer f.Close()
		init := fmp4.Init{
			Tracks: []*fmp4.InitTrack{
				{
					ID:        1,
					TimeScale: 90000,
					Codec: &mcodecs.H264{
						SPS: []byte{
							0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xa0,
							0x3d, 0xa1, 0x00, 0x00, 0x03, 0x00, 0x01, 0x00,
							0x00, 0x03, 0x00, 0x32, 0x8f, 0x18, 0x32, 0x48,
						},
						PPS: []byte{0x68, 0xee, 0x3c, 0xb0},
					},
				},
			},
		}
		require.NoError(t, init.Marshal(f))
		part := fmp4.Part{
			SequenceNumber: 0,
			Tracks: []*fmp4.PartTrack{
				{
					ID: 1,
					Samples: []*fmp4.Sample{
						{Duration: 90000, Payload: []byte{0, 0, 0, 1, 9, 0xf0}},
					},
				},
			},
		}
		require.NoError(t, part.Marshal(f))
		return path
	}

	a := writeSeg("a.mp4")
	b := writeSeg("b.mp4")
	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: a, Start: base},
		{Fpath: b, Start: base.Add(60 * time.Second)},
	}, 10*time.Second, 0, 0)
	require.Contains(t, body, "#EXT-X-DISCONTINUITY")
	require.Equal(t, 2, strings.Count(body, "#EXT-X-MAP:"))
	require.Contains(t, body, `#EXT-X-MAP:URI="a.mp4?hls=init"`)
	require.Contains(t, body, `#EXT-X-MAP:URI="b.mp4?hls=init"`)
	require.Contains(t, body, "a.mp4?hls=media&sn=0&td=0")
	require.Contains(t, body, "b.mp4?hls=media&sn=0&td=0")
	require.Contains(t, body, "#EXTINF:1.000,")
	require.NotContains(t, body, "#EXT-X-BYTERANGE")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:40.000+00:00")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:17:40.000+00:00")
	require.NotContains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:41.000+00:00")
}

func TestFormatProgramDateTimeUTC(t *testing.T) {
	ts := time.Unix(0, 0).UTC()
	require.Equal(t, "1970-01-01T00:00:00.000+00:00", formatProgramDateTime(ts, 0))
}

func TestGenerateArchiveM3U8IndexedMPEGTS(t *testing.T) {
	base := time.Unix(1758456000, 0).UTC()
	body := GenerateArchiveM3U8Indexed(conf.RecordFormatMPEGTS, []*IndexedSegment{
		{Rel: "a.ts", Start: base},
		{Rel: "b.ts", Start: base.Add(10 * time.Second)},
		{Rel: "c.ts", Start: base.Add(40 * time.Second)},
		{Rel: "", Start: base.Add(50 * time.Second)},
	}, 10*time.Second, 0, 180, time.Time{})
	require.Contains(t, body, "#EXTINF:10.0,")
	require.Contains(t, body, "a.ts")
	require.NotContains(t, body, "other.ts")
	require.NotContains(t, body, "skip.ts")
	require.Contains(t, body, "#EXT-X-DISCONTINUITY")
	require.Contains(t, body, "#EXT-X-ENDLIST")
}

func TestGenerateTimeshiftM3U8IndexedSlidingLive(t *testing.T) {
	base := time.Unix(1758456000, 0).UTC()
	edge := base.Add(25 * time.Second)
	segs := []*IndexedSegment{
		{Rel: "a.ts", Start: base},
		{Rel: "b.ts", Start: base.Add(5 * time.Second)},
		{Rel: "c.ts", Start: base.Add(10 * time.Second)},
		{Rel: "d.ts", Start: base.Add(15 * time.Second)},
		{Rel: "e.ts", Start: base.Add(20 * time.Second)},
	}
	body := GenerateTimeshiftM3U8Indexed(conf.RecordFormatMPEGTS, segs, 5*time.Second, 0, 0, edge)
	require.NotContains(t, body, "#EXT-X-PLAYLIST-TYPE:VOD")
	require.NotContains(t, body, "#EXT-X-ENDLIST")
	require.Contains(t, body, "#EXT-X-VERSION:3")
	require.Contains(t, body, "#EXT-X-TARGETDURATION:5")
	require.Contains(t, body, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", base.Unix()/5))
	// Single leading PDT (Flussonic-style), not per-segment.
	require.Equal(t, 1, strings.Count(body, "#EXT-X-PROGRAM-DATE-TIME:"))
	require.Contains(t, body, "#EXTINF:5.000,")
	require.Contains(t, body, "a.ts")
	require.Contains(t, body, "e.ts")
	// PDT appears before first EXTINF.
	require.Less(t, strings.Index(body, "#EXT-X-PROGRAM-DATE-TIME:"), strings.Index(body, "#EXTINF:"))

	body2 := GenerateTimeshiftM3U8Indexed(conf.RecordFormatMPEGTS, segs[1:], 5*time.Second, 0, 0, edge)
	require.Contains(t, body2, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", base.Add(5*time.Second).Unix()/5))
	require.NotContains(t, body2, "a.ts")
	require.Contains(t, body2, "b.ts")

	empty := GenerateTimeshiftM3U8Indexed(conf.RecordFormatMPEGTS, nil, 5*time.Second, 0, 0, edge)
	require.NotContains(t, empty, "#EXT-X-ENDLIST")
	require.Contains(t, empty, "#EXT-X-MEDIA-SEQUENCE:0")
}

func TestGenerateTimeshiftM3U8IndexedFMP4(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	edge := base.Add(20 * time.Second)
	body := GenerateTimeshiftM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Rel:   "a.mp4",
			Start: base,
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 2, Ready: true},
		},
		{
			Rel:   "b.mp4",
			Start: base.Add(10 * time.Second),
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 2, Ready: true},
		},
	}, 10*time.Second, 0, 0, edge)
	require.NotContains(t, body, "#EXT-X-PLAYLIST-TYPE:VOD")
	require.NotContains(t, body, "#EXT-X-ENDLIST")
	require.Contains(t, body, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", base.Unix()/10))
	require.Contains(t, body, `#EXT-X-MAP:URI="a.mp4?hls=init"`)
	require.Contains(t, body, "b.mp4?hls=media")
	require.Equal(t, 1, strings.Count(body, "#EXT-X-PROGRAM-DATE-TIME:"))
}

func TestTimeshiftLookback(t *testing.T) {
	require.Equal(t, 20*time.Second, timeshiftLookback(5*time.Second))
	require.Equal(t, 4*time.Hour, timeshiftLookback(time.Hour))
	require.Equal(t, 6*time.Hour, timeshiftLookback(2*time.Hour))
}

func TestTimeshiftTrimsShortTrailingSegment(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	edge := base.Add(10*time.Second + 200*time.Millisecond)
	segs := []*IndexedSegment{
		{Rel: "a.ts", Start: base},
		{Rel: "b.ts", Start: base.Add(5 * time.Second)},
		{Rel: "c.ts", Start: base.Add(10 * time.Second)}, // only 200ms at delayed edge
	}
	body := GenerateTimeshiftM3U8Indexed(conf.RecordFormatMPEGTS, segs, 5*time.Second, 0, 0, edge)
	require.Contains(t, body, "a.ts")
	require.Contains(t, body, "b.ts")
	require.NotContains(t, body, "c.ts")
}

func TestTimeshiftRelRegexp(t *testing.T) {
	m := timeshiftRelRegexp.FindStringSubmatch("F1/mono-timeshift_rel-3582.m3u8")
	require.Equal(t, []string{
		"F1/mono-timeshift_rel-3582.m3u8",
		"F1",
		"3582",
	}, m)
	m = timeshiftRelRegexp.FindStringSubmatch("cam1/timeshift_rel-3600.fmp4.m3u8")
	require.Equal(t, "cam1", m[1])
	require.Equal(t, "3600", m[2])
	m = timeshiftAbsRegexp.FindStringSubmatch("cam1/mono-timeshift_abs-1788675000.m3u8")
	require.Equal(t, "cam1", m[1])
	require.Equal(t, "1788675000", m[2])
}

func TestGenerateArchiveM3U8IndexedFMP4NoDisk(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Rel:   "from-memory.mp4",
			Start: base,
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 2, Ready: true},
		},
		{
			Rel:   "b.mp4",
			Start: base.Add(12 * time.Second),
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 3, Ready: true},
		},
		{
			Rel:   "",
			Start: base.Add(22 * time.Second),
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 1, Ready: true},
		},
	}, 10*time.Second, 0, 0, time.Time{})

	require.Equal(t, 1, strings.Count(body, "#EXT-X-MAP:"))
	require.Contains(t, body, `#EXT-X-MAP:URI="from-memory.mp4?hls=init"`)
	require.Contains(t, body, "from-memory.mp4?hls=media&sn=0&td=0")
	require.Contains(t, body, "b.mp4?hls=media&sn=2&td=10000")
	require.NotContains(t, body, "other.mp4")
	require.NotContains(t, body, "skip.mp4")
	require.NotContains(t, body, "#EXT-X-DISCONTINUITY")
	require.NotContains(t, body, "#EXT-X-START")
	// 2s hole: PDT is the file start (preview time), not origin+EXTINF.
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:40.000+00:00")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:52.000+00:00")
	require.NotContains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:50.000+00:00")
}

func TestGenerateArchiveM3U8IndexedFMP4UsesExactDuration(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Start: base,
			Rel:   "a.mp4",
			fmp4:  fmp4SegMeta{Duration: 4010 * time.Millisecond, MoofCount: 4, Ready: true},
		},
		{
			Start: base.Add(4010 * time.Millisecond),
			Rel:   "b.mp4",
			fmp4:  fmp4SegMeta{Duration: 3990 * time.Millisecond, MoofCount: 4, Ready: true},
		},
	}, 10*time.Second, 0, 0, time.Time{})

	require.Contains(t, body, "#EXTINF:4.010,")
	require.Contains(t, body, "#EXTINF:3.990,")
	require.Contains(t, body, "#EXT-X-TARGETDURATION:5")
	require.NotContains(t, body, "#EXTINF:10.000,")
	require.Contains(t, body, "b.mp4?hls=media&sn=4&td=4010")
}

func TestGenerateArchiveM3U8IndexedStartOffsetAndMonotonicPDT(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Rel:   "a.mp4",
			Start: base,
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 2, Ready: true},
		},
		{
			Rel:   "b.mp4",
			Start: base.Add(8 * time.Second), // overlap: Start goes backwards vs EXTINF
			fmp4:  fmp4SegMeta{Duration: 10 * time.Second, MoofCount: 2, Ready: true},
		},
	}, 10*time.Second, 0, 0, base.Add(4*time.Second))

	require.Contains(t, body, "#EXT-X-START:TIME-OFFSET=4.000")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:40.000+00:00")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:50.000+00:00")
	require.NotContains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:48.000+00:00")
	require.NotContains(t, body, "#EXT-X-DISCONTINUITY")
	require.Contains(t, body, "a.mp4?hls=media&sn=0&td=0")
	require.Contains(t, body, "b.mp4?hls=media&sn=2&td=10000")
}

func TestGenerateArchiveWindowM3U8IndexedTrimsChunks(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	var chunks []hlsMediaChunk
	for i := 0; i < 12; i++ {
		chunks = append(chunks, hlsMediaChunk{
			Off:       int64(100 + i*100),
			N:         2,
			Duration:  5 * time.Second,
			PTSStart:  time.Duration(i) * 5 * time.Second,
			PTSEnd:    time.Duration(i+1) * 5 * time.Second,
			MoofCount: 2,
		})
	}
	segs := []*IndexedSegment{{
		Rel:   "a.mp4",
		Start: base,
		fmp4:  fmp4SegMeta{Duration: time.Minute, MoofCount: 24, Ready: true, Chunks: chunks},
	}}
	from := base.Add(22 * time.Second)

	body := GenerateArchiveWindowM3U8Indexed(conf.RecordFormatFMP4, segs, time.Minute, 5*time.Second,
		0, from, from.Add(10*time.Second))

	require.Equal(t, 3, strings.Count(body, "#EXTINF:"))
	require.Contains(t, body, "#EXT-X-START:TIME-OFFSET=2.000,PRECISE=YES")
	require.Equal(t, 1, strings.Count(body, "#EXT-X-MAP:"))
	require.Contains(t, body, "a.mp4?hls=media&off=500&n=2&sn=8&td=-20000")
	require.Contains(t, body, "off=700&n=2&sn=12&td=-20000")
	require.NotContains(t, body, "off=400&")
	require.NotContains(t, body, "off=800&")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:17:00.000+00:00")

	full := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, segs, time.Minute, 5*time.Second, 0, from)
	require.Equal(t, 12, strings.Count(full, "#EXTINF:"))
}

func TestMidnightTailChunkUsesStartAndNegativeTd(t *testing.T) {
	midnight := time.Date(2026, 11, 10, 0, 0, 0, 0, time.Local)
	// 6s chunks from 23:59:40, so one chunk runs 23:59:58–00:00:04 and contains midnight.
	fileStart := midnight.Add(-20 * time.Second)
	var chunks []hlsMediaChunk
	for i := 0; i < 10; i++ {
		chunks = append(chunks, hlsMediaChunk{
			Off:       int64(100 + i*100),
			N:         1,
			Duration:  6 * time.Second,
			PTSStart:  time.Duration(i) * 6 * time.Second,
			PTSEnd:    time.Duration(i+1) * 6 * time.Second,
			MoofCount: 1,
		})
	}
	segs := []*IndexedSegment{
		{
			Rel:   "y.mp4",
			Start: fileStart,
			fmp4:  fmp4SegMeta{Duration: time.Minute, MoofCount: 10, Ready: true, Chunks: chunks},
		},
		{
			Rel:   "t.mp4",
			Start: midnight.Add(36 * time.Second),
			fmp4:  fmp4SegMeta{Duration: time.Minute, MoofCount: 1, Ready: true},
		},
	}

	body := GenerateArchiveWindowM3U8Indexed(conf.RecordFormatFMP4, segs, time.Minute, 6*time.Second,
		0, midnight, midnight.Add(time.Minute))

	require.Contains(t, body, "#EXT-X-START:TIME-OFFSET=2.000,PRECISE=YES")
	require.Contains(t, body, "y.mp4?hls=media&off=400&n=1&sn=3&td=-18000")
	require.NotContains(t, body, "off=100&")
	require.NotContains(t, body, "off=300&")
	require.Contains(t, body, "t.mp4?hls=media")
}

func TestGenerateArchiveM3U8IndexedFMP4PDTJumpsAcrossHole(t *testing.T) {
	base := time.Unix(1000, 0).UTC()
	body := GenerateArchiveM3U8Indexed(conf.RecordFormatFMP4, []*IndexedSegment{
		{
			Rel:   "a.mp4",
			Start: base,
			fmp4:  fmp4SegMeta{Duration: 60 * time.Second, MoofCount: 2, Ready: true},
		},
		{
			Rel:   "b.mp4",
			Start: base.Add(60 * time.Second),
			fmp4:  fmp4SegMeta{Duration: 5 * time.Second, MoofCount: 1, Ready: true},
		},
		{
			// Dropout ends the segment early. The next file starts 50s later —
			// under the discontinuity threshold for a 1 minute segment (90s),
			// but the timeline must not keep summing EXTINF across the hole.
			Rel:   "c.mp4",
			Start: base.Add(115 * time.Second),
			fmp4:  fmp4SegMeta{Duration: 60 * time.Second, MoofCount: 2, Ready: true},
		},
	}, time.Minute, 0, 0, time.Time{})

	require.NotContains(t, body, "#EXT-X-DISCONTINUITY")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:16:40.000+00:00")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:17:40.000+00:00")
	require.Contains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:18:35.000+00:00")
	require.NotContains(t, body, "#EXT-X-PROGRAM-DATE-TIME:1970-01-01T00:17:45.000+00:00")
}

func TestGenerateArchiveM3U8IndexedMatchesDisk(t *testing.T) {
	dir := t.TempDir()
	writeSeg := func(name string, moofs int) string {
		t.Helper()
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		require.NoError(t, err)
		defer f.Close()
		init := fmp4.Init{
			Tracks: []*fmp4.InitTrack{
				{
					ID:        1,
					TimeScale: 1000,
					Codec: &mcodecs.H264{
						SPS: []byte{
							0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xa0,
							0x3d, 0xa1, 0x00, 0x00, 0x03, 0x00, 0x01, 0x00,
							0x00, 0x03, 0x00, 0x32, 0x8f, 0x18, 0x32, 0x48,
						},
						PPS: []byte{0x68, 0xee, 0x3c, 0xb0},
					},
				},
			},
		}
		require.NoError(t, init.Marshal(f))
		for i := 0; i < moofs; i++ {
			part := fmp4.Part{
				SequenceNumber: uint32(i),
				Tracks: []*fmp4.PartTrack{{
					ID:       1,
					BaseTime: uint64(i * 1000),
					Samples:  []*fmp4.Sample{{Duration: 1000, Payload: []byte{0, 0, 0, 1, 9, 0xf0}}},
				}},
			}
			require.NoError(t, part.Marshal(f))
		}
		return path
	}

	a := writeSeg("a.mp4", 2)
	b := writeSeg("b.mp4", 3)
	base := time.Unix(1000, 0).UTC()

	fromDisk := GenerateArchiveM3U8(conf.RecordFormatFMP4, []*recordstore.Segment{
		{Fpath: a, Start: base},
		{Fpath: b, Start: base.Add(12 * time.Second)},
	}, 10*time.Second, 0, 0)

	idx := NewIndex()
	idx.Add("cam1", a, base)
	idx.Add("cam1", b, base.Add(12*time.Second))
	metaA, tracksA, err := inspectFMP4Segment(a)
	require.NoError(t, err)
	metaB, tracksB, err := inspectFMP4Segment(b)
	require.NoError(t, err)
	idx.SetFMP4Meta("cam1", a, metaA, tracksA)
	idx.SetFMP4Meta("cam1", b, metaB, tracksB)

	fromIndex := GenerateArchiveM3U8Indexed(
		conf.RecordFormatFMP4,
		idx.SegmentsInWindow("cam1", base, time.Minute),
		10*time.Second,
		0,
		0,
		time.Time{},
	)
	require.Equal(t, fromDisk, fromIndex)
}

func TestAppendQueryToPlaylistURIs(t *testing.T) {
	body := strings.Join([]string{
		"#EXTM3U",
		`#EXT-X-MAP:URI="a.mp4?hls=init"`,
		"#EXTINF:2.000,",
		"a.mp4?hls=media&sn=0&td=0",
		"b.ts",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")

	got := appendQueryToPlaylistURIs(body, "token=secret")
	require.Contains(t, got, `#EXT-X-MAP:URI="a.mp4?hls=init&token=secret"`)
	require.Contains(t, got, "a.mp4?hls=media&sn=0&td=0&token=secret")
	require.Contains(t, got, "b.ts?token=secret")
	require.NotContains(t, got, "#EXTINF:2.000,?token=")
	require.Equal(t, body, appendQueryToPlaylistURIs(body, ""))
}

func TestRangesNeedRepairOnlyWhenEmpty(t *testing.T) {
	idx := NewIndex()
	idx.paths["cam1"] = &pathIndex{
		complete: true,
		days:     []dvrDayInfo{{Date: "2020-01-01"}, {Date: "2020-01-02"}},
		ranges:   []RecordingRange{{From: 1, Duration: 10}},
	}
	require.False(t, idx.rangesNeedRepair("cam1"), "holes in the archive must not reload every day snapshot")
	idx.paths["cam1"].ranges = nil
	require.True(t, idx.rangesNeedRepair("cam1"))
}
