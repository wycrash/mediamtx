package compatapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	tscodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

var (
	errPreviewDone     = errors.New("preview extracted")
	errNoVideoKeyframe = errors.New("no video keyframe found in segment")
	errNoVideoTrack    = errors.New("no H264/H265 video track in segment")
)

const previewSampleDuration = 90000 // 1s @ 90kHz
const mp4TimeScale = 90000

// ExtractPreviewMP4 reads a recording segment (mpegts or fmp4) and returns a progressive MP4 with one keyframe.
// at is the offset from the segment start. fMP4 seeks to the last IDR at or before at;
// mpegts always returns the first keyframe of the file.
func ExtractPreviewMP4(segPath string, at time.Duration) ([]byte, error) {
	switch {
	case strings.HasSuffix(strings.ToLower(segPath), ".mp4"):
		return ExtractPreviewFMP4(segPath, at)
	default:
		codec, payload, err := ExtractKeyframeSample(segPath, at)
		if err != nil {
			return nil, err
		}
		return marshalSingleFrameMP4(codec, payload)
	}
}

// ExtractKeyframeSample returns the codec and AVCC payload of one independently
// decodable video keyframe. fMP4 seeks to the last IDR at or before at; mpegts
// always returns the first keyframe of the file.
func ExtractKeyframeSample(segPath string, at time.Duration) (codecs.Codec, []byte, error) {
	switch {
	case strings.HasSuffix(strings.ToLower(segPath), ".mp4"):
		from := int64(0)
		if at > 0 {
			if parts, err := loadFMP4MediaParts(segPath); err == nil {
				if p, ok := previewFMP4PartAt(parts, at); ok {
					from = p.Off
				}
			}
		}
		return extractKeyframeFMP4From(segPath, from)
	default:
		f, err := os.Open(segPath)
		if err != nil {
			return nil, nil, err
		}
		defer f.Close()
		return extractKeyframeMpegtsFromReader(f)
	}
}

func extractKeyframeMpegtsFromReader(r io.Reader) (codecs.Codec, []byte, error) {
	mr := &mpegts.Reader{R: r}
	err := mr.Initialize()
	if err != nil {
		return nil, nil, err
	}

	var (
		gotSample  bool
		codec      codecs.Codec
		payload    []byte
		extractErr error
	)

	setSample := func(c codecs.Codec, p []byte, e error) error {
		codec = c
		payload = p
		extractErr = e
		gotSample = true
		return errPreviewDone
	}

	foundVideo := false

	for _, track := range mr.Tracks() {
		switch track.Codec.(type) {
		case *tscodecs.H264:
			foundVideo = true
			var sps, pps []byte
			mr.OnDataH264(track, func(_ int64, _ int64, au [][]byte) error {
				for _, nalu := range au {
					if len(nalu) == 0 {
						continue
					}
					switch h264.NALUType(nalu[0] & 0x1F) {
					case h264.NALUTypeSPS:
						sps = nalu
					case h264.NALUTypePPS:
						pps = nalu
					}
				}
				if !h264.IsRandomAccess(au) {
					return nil
				}
				if sps == nil || pps == nil {
					return nil
				}
				p, err2 := h264.AVCC(au).Marshal()
				if err2 != nil {
					return setSample(nil, nil, err2)
				}
				return setSample(&codecs.H264{SPS: sps, PPS: pps}, p, nil)
			})

		case *tscodecs.H265:
			foundVideo = true
			var vps, sps, pps []byte
			mr.OnDataH265(track, func(_ int64, _ int64, au [][]byte) error {
				for _, nalu := range au {
					if len(nalu) < 2 {
						continue
					}
					typ := h265.NALUType((nalu[0] >> 1) & 0b111111)
					switch typ {
					case h265.NALUType_VPS_NUT:
						vps = nalu
					case h265.NALUType_SPS_NUT:
						sps = nalu
					case h265.NALUType_PPS_NUT:
						pps = nalu
					}
				}
				if !h265.IsRandomAccess(au) {
					return nil
				}
				if vps == nil || sps == nil || pps == nil {
					return nil
				}
				p, err2 := h264.AVCC(au).Marshal() // same length-prefixed format
				if err2 != nil {
					return setSample(nil, nil, err2)
				}
				return setSample(&codecs.H265{VPS: vps, SPS: sps, PPS: pps}, p, nil)
			})
		}
	}

	if !foundVideo {
		return nil, nil, errNoVideoTrack
	}

	for {
		err = mr.Read()
		if errors.Is(err, errPreviewDone) {
			break
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
	}

	if extractErr != nil {
		return nil, nil, extractErr
	}
	if !gotSample || len(payload) == 0 {
		return nil, nil, errNoVideoKeyframe
	}
	return codec, payload, nil
}

func marshalSingleFrameMP4(codec codecs.Codec, payload []byte) ([]byte, error) {
	return marshalFramesMP4(codec, [][]byte{payload}, 1)
}

func marshalFramesMP4(codec codecs.Codec, payloads [][]byte, fps int) ([]byte, error) {
	if len(payloads) == 0 {
		return nil, errNoVideoKeyframe
	}
	if fps < 1 {
		fps = 1
	}
	sampleDur := uint32(mp4TimeScale / fps)
	if sampleDur == 0 {
		sampleDur = 1
	}
	if fps == 1 {
		sampleDur = previewSampleDuration
	}

	samples := make([]*pmp4.Sample, len(payloads))
	for i := range payloads {
		payload := payloads[i]
		samples[i] = &pmp4.Sample{
			Duration:    sampleDur,
			PayloadSize: uint32(len(payload)),
			GetPayload: func() ([]byte, error) {
				return payload, nil
			},
		}
	}

	pres := &pmp4.Presentation{
		Tracks: []*pmp4.Track{
			{
				ID:        1,
				TimeScale: mp4TimeScale,
				Codec:     codec,
				Samples:   samples,
			},
		},
	}

	var buf bytes.Buffer
	err := pres.Marshal(&buf)
	if err != nil {
		return nil, fmt.Errorf("mp4 marshal: %w", err)
	}
	return buf.Bytes(), nil
}
