package recorder

import (
	"fmt"
	"io"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"

	"github.com/bluenviron/mediamtx/internal/conf"
)

func writePart(
	f io.Writer,
	sequenceNumber uint32,
	partTracks map[*formatFMP4Track]*fmp4.PartTrack,
) (int64, error) {
	fmp4PartTracks := make([]*fmp4.PartTrack, len(partTracks))
	i := 0
	for _, partTrack := range partTracks {
		fmp4PartTracks[i] = partTrack
		i++
	}

	part := &fmp4.Part{
		SequenceNumber: sequenceNumber,
		Tracks:         fmp4PartTracks,
	}

	var buf seekablebuffer.Buffer
	err := part.Marshal(&buf)
	if err != nil {
		return 0, err
	}

	n, err := f.Write(buf.Bytes())
	return int64(n), err
}

type formatFMP4Part struct {
	maxPartSize     conf.StringSize
	segmentStartDTS time.Duration
	number          uint32
	startDTS        time.Duration

	partTracks map[*formatFMP4Track]*fmp4.PartTrack
	size       uint64
	endDTS     time.Duration
	hasVideo   bool
	videoStart time.Duration
	videoEnd   time.Duration
	hasIDR     bool
}

func (p *formatFMP4Part) initialize() {
	p.partTracks = make(map[*formatFMP4Track]*fmp4.PartTrack)
}

func (p *formatFMP4Part) close(w io.Writer) (int64, error) {
	return writePart(w, p.number, p.partTracks)
}

func (p *formatFMP4Part) write(track *formatFMP4Track, sample *formatFMP4Sample, dts time.Duration) error {
	size := uint64(len(sample.Payload))
	if (p.size + size) > uint64(p.maxPartSize) {
		return fmt.Errorf("reached maximum part size")
	}
	p.size += size
	if !p.hasIDR && track.initTrack.Codec.IsVideo() && !sample.IsNonSyncSample {
		p.hasIDR = true
	}

	partTrack, ok := p.partTracks[track]
	if !ok {
		partTrack = &fmp4.PartTrack{
			ID: track.initTrack.ID,
			BaseTime: uint64(multiplyAndDivide(int64(dts-p.segmentStartDTS),
				int64(track.initTrack.TimeScale), int64(time.Second))),
		}
		p.partTracks[track] = partTrack
	}

	partTrack.Samples = append(partTrack.Samples, sample.Sample)

	endDTS := dts + timestampToDuration(int64(sample.Duration), int(track.initTrack.TimeScale))
	if track.initTrack.Codec.IsVideo() {
		if !p.hasVideo || dts < p.videoStart {
			p.videoStart = dts
		}
		if !p.hasVideo || endDTS > p.videoEnd {
			p.videoEnd = endDTS
		}
		p.hasVideo = true
	}
	if endDTS > p.endDTS {
		p.endDTS = endDTS
	}

	return nil
}

// duration is the span used to cut parts and to build the HLS timeline.
// Video wins so an LPCM tail cannot overlap the next part and stretch EXTINF.
func (p *formatFMP4Part) duration() time.Duration {
	if p.hasVideo {
		if p.videoEnd > p.videoStart {
			return p.videoEnd - p.videoStart
		}
		return 0
	}
	if p.endDTS > p.startDTS {
		return p.endDTS - p.startDTS
	}
	return 0
}

// timelineStart is the playlist DTS of this part: the first video sample
// when the part has video, otherwise the first sample of any track.
func (p *formatFMP4Part) timelineStart() time.Duration {
	if p.hasVideo {
		return p.videoStart
	}
	return p.startDTS
}
