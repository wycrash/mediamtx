package recorder

import (
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mcodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/stretchr/testify/require"
)

func TestPartDurationIgnoresAudioPastVideo(t *testing.T) {
	video := &formatFMP4Track{
		initTrack: &fmp4.InitTrack{
			ID:        1,
			TimeScale: 90000,
			Codec:     &mcodecs.H264{},
		},
	}
	audio := &formatFMP4Track{
		initTrack: &fmp4.InitTrack{
			ID:        2,
			TimeScale: 8000,
			Codec: &mcodecs.LPCM{
				BitDepth:     16,
				SampleRate:   8000,
				ChannelCount: 1,
			},
		},
	}

	p := &formatFMP4Part{maxPartSize: 1 << 20}
	p.initialize()

	require.NoError(t, p.write(video, &formatFMP4Sample{
		Sample: &fmp4.Sample{Duration: 90000, Payload: []byte{1}},
	}, 0))
	// 1.2s of LPCM against 1s of video. The timeline must stay on the video.
	require.NoError(t, p.write(audio, &formatFMP4Sample{
		Sample: &fmp4.Sample{Duration: 9600, Payload: []byte{2, 3}},
	}, 0))

	require.Equal(t, time.Second, p.duration())
	require.Equal(t, time.Duration(0), p.timelineStart())
}

func TestPartDurationUsesAudioWhenThereIsNoVideo(t *testing.T) {
	audio := &formatFMP4Track{
		initTrack: &fmp4.InitTrack{
			ID:        1,
			TimeScale: 8000,
			Codec: &mcodecs.LPCM{
				BitDepth:     16,
				SampleRate:   8000,
				ChannelCount: 1,
			},
		},
	}

	p := &formatFMP4Part{maxPartSize: 1 << 20, startDTS: 0}
	p.initialize()
	require.NoError(t, p.write(audio, &formatFMP4Sample{
		Sample: &fmp4.Sample{Duration: 9600, Payload: []byte{1, 2}},
	}, 0))

	require.Equal(t, 1200*time.Millisecond, p.duration())
	require.Equal(t, time.Duration(0), p.timelineStart())
}

func TestSegmentMediaDurationUsesVideo(t *testing.T) {
	s := &formatFMP4Segment{
		startDTS: time.Second,
		endDTS:   3 * time.Second,
		hasVideo: true,
		videoEnd: 2 * time.Second,
	}
	require.Equal(t, time.Second, s.mediaDuration())

	s.hasVideo = false
	require.Equal(t, 2*time.Second, s.mediaDuration())
}

func TestSegmentMediaDurationEndsAtNextStart(t *testing.T) {
	// Video runs 53ms past the next segment's first audio sample.
	s := &formatFMP4Segment{
		startDTS:     0,
		endDTS:       5053 * time.Millisecond,
		hasVideo:     true,
		videoEnd:     5053 * time.Millisecond,
		hasNextStart: true,
		nextStartDTS: 4993 * time.Millisecond,
	}
	require.Equal(t, 4993*time.Millisecond, s.mediaDuration())
}

func TestNextSegmentStartingPosKeepsLaggingVideo(t *testing.T) {
	ntpVideo := time.Date(2026, 11, 3, 9, 56, 56, 0, time.UTC)
	ntpAudio := ntpVideo.Add(-4760 * time.Millisecond)
	video := &formatFMP4Track{
		initTrack:  &fmp4.InitTrack{ID: 1, TimeScale: 90000, Codec: &mcodecs.H264{}},
		nextSample: &formatFMP4Sample{dts: 61240 * 90, ntp: ntpVideo},
	}
	audio := &formatFMP4Track{
		initTrack: &fmp4.InitTrack{
			ID: 2, TimeScale: 16000,
			Codec: &mcodecs.LPCM{BitDepth: 16, SampleRate: 16000, ChannelCount: 1},
		},
		nextSample: &formatFMP4Sample{dts: 66000 * 16, ntp: ntpAudio},
	}

	ntp, dts := nextSegmentStartingPos([]*formatFMP4Track{video, audio}, video)
	require.Equal(t, 61240*time.Millisecond, dts)
	require.Equal(t, ntpVideo, ntp)

	// without the keyframe track the start stays within maxBasetime
	ntp, dts = nextSegmentStartingPos([]*formatFMP4Track{video, audio}, nil)
	require.Equal(t, 66*time.Second, dts)
	require.Equal(t, ntpAudio, ntp)
}

func TestNextSegmentStartingPosOldestWithinBasetime(t *testing.T) {
	ntp0 := time.Date(2026, 11, 3, 16, 16, 37, 0, time.UTC)
	video := &formatFMP4Track{
		initTrack:  &fmp4.InitTrack{ID: 1, TimeScale: 90000, Codec: &mcodecs.H264{}},
		nextSample: &formatFMP4Sample{dts: 5053 * 90, ntp: ntp0.Add(60 * time.Millisecond)},
	}
	audio := &formatFMP4Track{
		initTrack: &fmp4.InitTrack{
			ID: 2, TimeScale: 16000,
			Codec: &mcodecs.LPCM{BitDepth: 16, SampleRate: 16000, ChannelCount: 1},
		},
		nextSample: &formatFMP4Sample{dts: 4993 * 16, ntp: ntp0},
	}

	ntp, dts := nextSegmentStartingPos([]*formatFMP4Track{video, audio}, video)
	require.Equal(t, 4993*time.Millisecond, dts)
	require.Equal(t, ntp0, ntp)
}
