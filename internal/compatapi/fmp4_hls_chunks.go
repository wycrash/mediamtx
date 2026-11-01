package compatapi

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	amp4 "github.com/abema/go-mp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
)

const (
	hlsChunkWholeFileFloor = 15 * time.Second
	maxHLSSliceParts       = 8192
	// hlsChunkMaxOvershoot caps how far past the target a chunk may grow while
	// waiting for an IDR-carrying part. The recorder cuts parts by
	// partDuration only, so a stream whose keyframes never land on a part
	// boundary offers no split candidate and would collapse into one chunk
	// spanning the whole file.
	hlsChunkMaxOvershoot   = 3
	trunSampleFlagsPresent = 0x000400
	trunFirstSampleFlags   = 0x000004
	// ptsPastRecording matches the longest range-merge tolerance. A chunk PTS
	// this far past the file's recording length is a DTS jump, not media time.
	ptsPastRecording = 5 * time.Second
)

type fmp4MediaPart struct {
	Off      int64
	Len      int64
	Duration time.Duration
	PTSStart time.Duration
	HasIDR   bool
}

func (p fmp4MediaPart) PTSEnd() time.Duration {
	return p.PTSStart + p.Duration
}

type fmp4PartIndex struct {
	size  int64
	parts []fmp4MediaPart
}

type hlsMediaChunk struct {
	Off       int64
	N         int
	Duration  time.Duration
	PTSStart  time.Duration
	PTSEnd    time.Duration
	MoofCount uint32
}

var fmp4PartIndexCache sync.Map // path -> fmp4PartIndex

func forgetFMP4FileCaches(fpath string) {
	fmp4InitSizeCache.Delete(fpath)
	fmp4PartIndexCache.Delete(fpath)
}

func shouldSliceFMP4(fileDuration, chunkDuration time.Duration) bool {
	if chunkDuration <= 0 || fileDuration <= 0 {
		return false
	}
	limit := 2 * chunkDuration
	if limit < hlsChunkWholeFileFloor {
		limit = hlsChunkWholeFileFloor
	}
	return fileDuration > limit
}

func hlsPlaylistStep(segmentDuration, chunkDuration time.Duration) time.Duration {
	if chunkDuration > 0 {
		return chunkDuration
	}
	return segmentDuration
}

func loadFMP4MediaParts(fpath string) ([]fmp4MediaPart, error) {
	fi, err := os.Stat(fpath)
	if err != nil {
		return nil, err
	}
	if v, ok := fmp4PartIndexCache.Load(fpath); ok {
		cached := v.(fmp4PartIndex)
		if cached.size == fi.Size() {
			return cached.parts, nil
		}
	}

	parts, err := inspectFMP4MediaPartsFile(fpath)
	if err != nil {
		return nil, err
	}
	fmp4PartIndexCache.Store(fpath, fmp4PartIndex{size: fi.Size(), parts: parts})
	return parts, nil
}

func inspectFMP4MediaPartsFile(fpath string) ([]fmp4MediaPart, error) {
	f, err := os.Open(fpath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	initSize, err := fmp4InitSize(fpath)
	if err != nil {
		return nil, err
	}
	tracks := loadFMP4Tracks(fpath)
	return inspectFMP4MediaParts(f, initSize, tracks)
}

func inspectFMP4MediaParts(r io.ReadSeeker, initSize int64, tracks []*fmp4.InitTrack) ([]fmp4MediaPart, error) {
	if _, err := r.Seek(initSize, io.SeekStart); err != nil {
		return nil, err
	}

	tsByID := make(map[uint32]uint32, len(tracks))
	videoIDs := make(map[uint32]struct{})
	for _, tr := range tracks {
		if tr == nil || tr.TimeScale == 0 {
			continue
		}
		tsByID[uint32(tr.ID)] = tr.TimeScale
		if tr.Codec != nil && tr.Codec.IsVideo() {
			videoIDs[uint32(tr.ID)] = struct{}{}
		}
	}

	var (
		parts   []fmp4MediaPart
		pending *fmp4MediaPart
		hdr     = make([]byte, 8)
	)
	closePending := func() {
		if pending == nil {
			return
		}
		parts = append(parts, *pending)
		pending = nil
	}

	for {
		pos, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		_, err = io.ReadFull(r, hdr)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		if size < 8 {
			return nil, fmt.Errorf("invalid box size %d", size)
		}
		typ := string(hdr[4:8])
		switch typ {
		case "moof":
			closePending()
			buf := make([]byte, size)
			copy(buf[:8], hdr)
			if size > 8 {
				if _, err = io.ReadFull(r, buf[8:]); err != nil {
					return nil, err
				}
			}
			dur, ptsStart, hasIDR := inspectMoofPart(buf, videoIDs, tsByID)
			pending = &fmp4MediaPart{
				Off:      pos,
				Len:      size,
				Duration: dur,
				PTSStart: ptsStart,
				HasIDR:   hasIDR,
			}
			continue
		case "mdat":
			if pending != nil {
				pending.Len = pos + size - pending.Off
			}
		}
		if _, err = r.Seek(size-8, io.SeekCurrent); err != nil {
			return nil, err
		}
	}
	closePending()
	if len(parts) == 0 {
		return nil, fmt.Errorf("no moof")
	}
	return parts, nil
}

func inspectMoofPart(moof []byte, videoIDs map[uint32]struct{}, tsByID map[uint32]uint32) (time.Duration, time.Duration, bool) {
	var (
		trackID    uint32
		base       uint64
		defDur     uint32
		defFlags   uint32
		hasDefFlag bool
		maxDur     time.Duration
		maxPTS     time.Duration
		videoDur   time.Duration
		videoPTS   time.Duration
		haveVideo  bool
		hasIDR     bool
	)
	_, err := amp4.ReadBoxStructure(bytes.NewReader(moof), func(h *amp4.ReadHandle) (any, error) {
		switch h.BoxInfo.Type.String() {
		case "moof", "traf":
			return h.Expand()
		case "tfhd":
			box, _, err := h.ReadPayload()
			if err != nil {
				return nil, err
			}
			tfhd := box.(*amp4.Tfhd)
			trackID = tfhd.TrackID
			defDur = tfhd.DefaultSampleDuration
			base = 0
			if tfhd.GetFlags()&amp4.TfhdDefaultSampleFlagsPresent != 0 {
				defFlags = tfhd.DefaultSampleFlags
				hasDefFlag = true
			}
		case "tfdt":
			box, _, err := h.ReadPayload()
			if err != nil {
				return nil, err
			}
			base = box.(*amp4.Tfdt).GetBaseMediaDecodeTime()
		case "trun":
			box, _, err := h.ReadPayload()
			if err != nil {
				return nil, err
			}
			trun := box.(*amp4.Trun)
			sum := uint64(0)
			_, isVideo := videoIDs[trackID]
			flags := trun.GetFlags()
			sampleFlagsPresent := flags&trunSampleFlagsPresent != 0
			firstSampleFlagsPresent := flags&trunFirstSampleFlags != 0
			if len(trun.Entries) == 0 {
				sum = uint64(defDur)
				if isVideo && !sampleIsNonSync(defFlags, hasDefFlag) {
					hasIDR = true
				}
			} else {
				for i, e := range trun.Entries {
					d := e.SampleDuration
					if d == 0 {
						d = defDur
					}
					sum += uint64(d)
					if !isVideo {
						continue
					}
					sflags := e.SampleFlags
					haveFlags := sampleFlagsPresent
					if i == 0 && firstSampleFlagsPresent {
						sflags = trun.FirstSampleFlags
						haveFlags = true
					}
					if !haveFlags {
						sflags = defFlags
						haveFlags = hasDefFlag
					}
					if haveFlags && !sampleIsNonSync(sflags, true) {
						hasIDR = true
					}
				}
				// mediacommon omits trun sample flags when every sample is sync
				// (IDR-only fragment). Treat that as an IDR part.
				if isVideo && !sampleFlagsPresent && !firstSampleFlagsPresent && !hasDefFlag {
					hasIDR = true
				}
			}
			if ts := tsByID[trackID]; ts != 0 {
				dur := time.Duration(sum) * time.Second / time.Duration(ts)
				pts := time.Duration(base) * time.Second / time.Duration(ts)
				if isVideo && (!haveVideo || dur > videoDur) {
					haveVideo = true
					videoDur = dur
					videoPTS = pts
				}
				if dur > maxDur {
					maxDur = dur
					maxPTS = pts
				}
			}
		}
		return nil, nil
	})
	if err != nil {
		return 0, 0, false
	}
	if haveVideo {
		return videoDur, videoPTS, hasIDR
	}
	return maxDur, maxPTS, hasIDR
}

func sampleIsNonSync(flags uint32, present bool) bool {
	if !present {
		return true
	}
	return flags&sampleFlagIsNonSyncSample != 0
}

func groupHLSChunks(parts []fmp4MediaPart, target time.Duration) []hlsMediaChunk {
	if len(parts) == 0 {
		return nil
	}
	if target <= 0 {
		return []hlsMediaChunk{makeHLSChunk(parts)}
	}

	anyIDR := false
	for _, p := range parts {
		if p.HasIDR {
			anyIDR = true
			break
		}
	}

	hardLimit := hlsChunkMaxOvershoot * target

	var out []hlsMediaChunk
	start := 0
	var dur time.Duration
	for i, p := range parts {
		if i == start {
			dur = p.Duration
			continue
		}
		split := dur >= target
		if split && anyIDR && !p.HasIDR && dur < hardLimit {
			split = false
		}
		if split {
			out = append(out, makeHLSChunk(parts[start:i]))
			start = i
			dur = p.Duration
			continue
		}
		dur += p.Duration
	}
	out = append(out, makeHLSChunk(parts[start:]))
	return out
}

// fitPartDurations replaces a fragment whose sample-duration sum is longer
// than the file's recording length. The stored duration is a DTS jump, not
// media time. The replacement is the gap to the next fragment when that gap
// still fits in the file, otherwise the previous fragment, otherwise the
// time left in the file. parts is not mutated.
func fitPartDurations(parts []fmp4MediaPart, fileDur time.Duration) []fmp4MediaPart {
	if fileDur <= 0 || len(parts) == 0 {
		return parts
	}
	for _, p := range parts {
		if p.Duration > fileDur {
			return fitPartDurationsCopy(parts, fileDur)
		}
	}
	return parts
}

func fitPartDurationsCopy(parts []fmp4MediaPart, fileDur time.Duration) []fmp4MediaPart {
	out := append([]fmp4MediaPart(nil), parts...)
	var elapsed, prev time.Duration
	for i := range out {
		d := out[i].Duration
		if d > fileDur {
			d = partDurationWithoutSamples(out, i, fileDur, elapsed, prev)
			out[i].Duration = d
		}
		if d > 0 && d <= fileDur {
			prev = d
		}
		elapsed += out[i].Duration
	}
	return out
}

func partDurationWithoutSamples(parts []fmp4MediaPart, i int, fileDur, elapsed, prev time.Duration) time.Duration {
	if i+1 < len(parts) {
		gap := parts[i+1].PTSStart - parts[i].PTSStart
		if gap > 0 && gap <= fileDur {
			return gap
		}
	}
	if prev > 0 && elapsed+prev <= fileDur {
		return prev
	}
	if left := fileDur - elapsed; left > 0 {
		return left
	}
	if prev > 0 {
		return prev
	}
	return 0
}

func chunksExceedFile(chunks []hlsMediaChunk, fileDur time.Duration) bool {
	if fileDur <= 0 {
		return false
	}
	for _, ch := range chunks {
		if ch.Duration > fileDur {
			return true
		}
	}
	return false
}

func fitChunkDurations(chunks []hlsMediaChunk, fileDur time.Duration) []hlsMediaChunk {
	if fileDur <= 0 || len(chunks) == 0 {
		return chunks
	}
	parts := make([]fmp4MediaPart, len(chunks))
	for i, ch := range chunks {
		parts[i] = fmp4MediaPart{
			Off:      ch.Off,
			Duration: ch.Duration,
			PTSStart: ch.PTSStart,
		}
	}
	fitted := fitPartDurations(parts, fileDur)
	if len(fitted) != len(chunks) {
		return chunks
	}
	out := append([]hlsMediaChunk(nil), chunks...)
	limit := fileDur + ptsPastRecording
	for i := range out {
		if fitted[i].Duration != out[i].Duration {
			out[i].Duration = fitted[i].Duration
		}
		if out[i].PTSEnd > limit {
			if out[i].PTSStart > 0 && out[i].PTSStart <= limit {
				out[i].PTSEnd = out[i].PTSStart + out[i].Duration
			} else {
				out[i].PTSEnd = 0
			}
		}
	}
	return out
}

func longSampleTargets(parts, fitted []fmp4MediaPart) map[int64]time.Duration {
	if len(parts) != len(fitted) {
		return nil
	}
	var targets map[int64]time.Duration
	for i := range parts {
		if fitted[i].Duration == parts[i].Duration {
			continue
		}
		if targets == nil {
			targets = make(map[int64]time.Duration)
		}
		targets[parts[i].Off] = fitted[i].Duration
	}
	return targets
}

func targetsOverlap(targets map[int64]time.Duration, off, length int64) bool {
	if len(targets) == 0 || length <= 0 {
		return false
	}
	end := off + length
	for partOff := range targets {
		if partOff >= off && partOff < end {
			return true
		}
	}
	return false
}

func trackTimescales(tracks []*fmp4.InitTrack) map[uint32]uint32 {
	out := make(map[uint32]uint32, len(tracks))
	for _, tr := range tracks {
		if tr == nil || tr.TimeScale == 0 {
			continue
		}
		out[uint32(tr.ID)] = tr.TimeScale
	}
	return out
}

// patchMediaLongSamples rewrites sample durations that are longer than the
// file so the served fragment matches the playlist. The file on disk is not
// modified; media is the response buffer.
func patchMediaLongSamples(media []byte, mediaOff int64, scales map[uint32]uint32, fileDur time.Duration, targetByOff map[int64]time.Duration) {
	if len(targetByOff) == 0 || fileDur <= 0 || len(scales) == 0 {
		return
	}
	i := 0
	for i+8 <= len(media) {
		size := int(binary.BigEndian.Uint32(media[i : i+4]))
		if size < 8 || i+size > len(media) {
			return
		}
		if string(media[i+4:i+8]) == "moof" {
			if target, ok := targetByOff[mediaOff+int64(i)]; ok {
				patchMoofLongSamples(media[i:i+size], scales, fileDur, target)
			}
		}
		i += size
	}
}

func patchMoofLongSamples(moof []byte, scales map[uint32]uint32, fileDur, target time.Duration) {
	if len(moof) < 8 {
		return
	}
	forBoxRange(moof[8:], func(typ string, box []byte) {
		if typ == "traf" {
			patchTrafLongSamples(box, scales, fileDur, target)
		}
	})
}

func patchTrafLongSamples(traf []byte, scales map[uint32]uint32, fileDur, target time.Duration) {
	if len(traf) < 8 {
		return
	}
	var (
		trackID uint32
		defDur  uint32
		defOff  = -1
		tfhdBox []byte
	)
	forBoxRange(traf[8:], func(typ string, box []byte) {
		if typ != "tfhd" {
			return
		}
		trackID, defDur, defOff = tfhdTrackFields(box)
		tfhdBox = box
	})
	ts := scales[trackID]
	if ts == 0 {
		return
	}
	maxTicks := durationTicks(ts, fileDur)
	if maxTicks == 0 {
		return
	}
	targetTicks := durationTicks(ts, target)
	explicit := false
	forBoxRange(traf[8:], func(typ string, box []byte) {
		if typ != "trun" {
			return
		}
		if rewriteTrunLongSamples(box, defDur, maxTicks, targetTicks) {
			explicit = true
		}
	})
	if explicit || defOff < 0 || tfhdBox == nil || uint64(defDur) <= maxTicks {
		return
	}
	repl := targetTicks
	if repl == 0 || repl > maxTicks {
		repl = maxTicks
	}
	if repl > 0xFFFFFFFF {
		repl = 0xFFFFFFFF
	}
	binary.BigEndian.PutUint32(tfhdBox[defOff:defOff+4], uint32(repl))
}

func tfhdTrackFields(box []byte) (trackID uint32, defDur uint32, defOff int) {
	defOff = -1
	if len(box) < 16 {
		return
	}
	flags := uint32(box[9])<<16 | uint32(box[10])<<8 | uint32(box[11])
	trackID = binary.BigEndian.Uint32(box[12:16])
	off := 16
	if flags&0x1 != 0 {
		off += 8
	}
	if flags&0x2 != 0 {
		off += 4
	}
	if flags&0x8 != 0 && off+4 <= len(box) {
		defDur = binary.BigEndian.Uint32(box[off : off+4])
		defOff = off
	}
	return
}

func rewriteTrunLongSamples(trun []byte, defDur uint32, maxTicks, targetTicks uint64) bool {
	offs, vals, ok := trunSampleDurations(trun)
	if !ok {
		return false
	}
	var sane uint64
	longIdx := make([]int, 0, 1)
	for i, stored := range vals {
		v := stored
		if v == 0 {
			v = defDur
		}
		if uint64(v) > maxTicks {
			longIdx = append(longIdx, i)
			continue
		}
		sane += uint64(v)
	}
	if len(longIdx) == 0 {
		return true
	}
	repl := uint64(0)
	if targetTicks > sane {
		repl = targetTicks - sane
	}
	if repl > maxTicks {
		repl = maxTicks
	}
	if repl > 0xFFFFFFFF {
		repl = 0xFFFFFFFF
	}
	for n, i := range longIdx {
		put := uint32(0)
		if n == 0 {
			put = uint32(repl)
		}
		binary.BigEndian.PutUint32(trun[offs[i]:offs[i]+4], put)
	}
	return true
}

func trunSampleDurations(trun []byte) (offs []int, vals []uint32, ok bool) {
	if len(trun) < 16 {
		return nil, nil, false
	}
	flags := uint32(trun[9])<<16 | uint32(trun[10])<<8 | uint32(trun[11])
	if flags&0x100 == 0 {
		return nil, nil, false
	}
	count := binary.BigEndian.Uint32(trun[12:16])
	if count == 0 || count > 1_000_000 {
		return nil, nil, false
	}
	off := 16
	if flags&0x1 != 0 {
		off += 4
	}
	if flags&0x4 != 0 {
		off += 4
	}
	entry := 4
	if flags&0x200 != 0 {
		entry += 4
	}
	if flags&0x400 != 0 {
		entry += 4
	}
	if flags&0x800 != 0 {
		entry += 4
	}
	need := off + int(count)*entry
	if need < off || need > len(trun) {
		return nil, nil, false
	}
	offs = make([]int, count)
	vals = make([]uint32, count)
	for i := range offs {
		offs[i] = off
		vals[i] = binary.BigEndian.Uint32(trun[off : off+4])
		off += entry
	}
	return offs, vals, true
}

func durationTicks(timescale uint32, d time.Duration) uint64 {
	if timescale == 0 || d <= 0 {
		return 0
	}
	return uint64(timescale) * uint64(d) / uint64(time.Second)
}

func forBoxRange(buf []byte, fn func(typ string, box []byte)) {
	i := 0
	for i+8 <= len(buf) {
		size := int(binary.BigEndian.Uint32(buf[i : i+4]))
		if size < 8 || i+size > len(buf) {
			return
		}
		fn(string(buf[i+4:i+8]), buf[i:i+size])
		i += size
	}
}

func makeHLSChunk(parts []fmp4MediaPart) hlsMediaChunk {
	var dur time.Duration
	for _, p := range parts {
		dur += p.Duration
	}
	ptsEnd := parts[len(parts)-1].PTSEnd()
	return hlsMediaChunk{
		Off:       parts[0].Off,
		N:         len(parts),
		Duration:  dur,
		PTSStart:  parts[0].PTSStart,
		PTSEnd:    ptsEnd,
		MoofCount: uint32(len(parts)),
	}
}

func hlsChunkByteRange(chunks []hlsMediaChunk, off int64, n int, fileSize int64) (int64, int64, bool) {
	if n < 1 || n > maxHLSSliceParts || len(chunks) < 2 {
		return 0, 0, false
	}
	for i, ch := range chunks {
		if ch.Off != off {
			continue
		}
		if ch.N != 0 && ch.N != n {
			continue
		}
		start := ch.Off
		var end int64
		if i+1 < len(chunks) {
			end = chunks[i+1].Off
		} else if fileSize > start {
			end = fileSize
		} else {
			return 0, 0, false
		}
		if end <= start {
			return 0, 0, false
		}
		return start, end - start, true
	}
	return 0, 0, false
}

func fmp4HLSSliceRange(fpath string, off int64, n int) (int64, int64, error) {
	if n < 1 || n > maxHLSSliceParts {
		return 0, 0, fmt.Errorf("invalid HLS slice part count")
	}
	parts, err := loadFMP4MediaParts(fpath)
	if err != nil {
		return 0, 0, err
	}
	i := -1
	for j, p := range parts {
		if p.Off == off {
			i = j
			break
		}
	}
	if i < 0 || i+n > len(parts) {
		return 0, 0, fmt.Errorf("HLS slice not found")
	}
	start := parts[i].Off
	end := parts[i+n-1].Off + parts[i+n-1].Len
	if end <= start {
		return 0, 0, fmt.Errorf("invalid HLS slice range")
	}
	return start, end - start, nil
}
