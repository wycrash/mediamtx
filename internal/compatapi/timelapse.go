package compatapi

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/bluenviron/mediamtx/internal/conf"
)

const (
	timelapseDefaultIntervalSec = 1
	timelapseDefaultFPS         = 25
	timelapseMaxFPS             = 60
	timelapseMaxFrames          = 3600
)

// BuildTimelapseMP4 samples one keyframe every interval from the DVR index and
// packs them into a progressive MP4 played at fps. No re-encode / no ffmpeg.
func BuildTimelapseMP4(
	idx *Index,
	pathName string,
	start time.Time,
	duration time.Duration,
	interval time.Duration,
	fps int,
) ([]byte, error) {
	if idx == nil {
		return nil, fmt.Errorf("recording index is not available")
	}
	if duration <= 0 {
		return nil, fmt.Errorf("invalid duration")
	}
	if interval < time.Second {
		interval = time.Second
	}
	if fps < 1 {
		fps = timelapseDefaultFPS
	}
	if fps > timelapseMaxFPS {
		fps = timelapseMaxFPS
	}

	end := start.Add(duration)
	var (
		codec         codecs.Codec
		payloads      [][]byte
		lastPayload   []byte
		lastSegPath   string
		lastAtRounded time.Duration
	)

	for t := start; t.Before(end) && len(payloads) < timelapseMaxFrames; t = t.Add(interval) {
		seg, ok := idx.FindNearest(pathName, t)
		if !ok {
			continue
		}
		fpath := seg.Fpath()
		at := t.Sub(seg.Start)
		if at < 0 {
			at = 0
		}
		// Round to whole seconds so dense sampling of the same IDR is skipped
		// before opening the file again.
		atRounded := at.Truncate(time.Second)
		if fpath == lastSegPath && atRounded == lastAtRounded && lastPayload != nil {
			continue
		}

		c, payload, err := ExtractKeyframeSample(fpath, at)
		if err != nil || len(payload) == 0 {
			continue
		}
		if lastPayload != nil && bytes.Equal(payload, lastPayload) {
			lastSegPath = fpath
			lastAtRounded = atRounded
			continue
		}
		if codec == nil {
			codec = c
		}
		payloads = append(payloads, payload)
		lastPayload = payload
		lastSegPath = fpath
		lastAtRounded = atRounded
	}

	if len(payloads) == 0 {
		return nil, errNoVideoKeyframe
	}
	return marshalFramesMP4(codec, payloads, fps)
}

func parseTimelapseQuery(ctx *gin.Context) (interval time.Duration, fps int, err error) {
	intervalSec := timelapseDefaultIntervalSec
	if q := ctx.Query("interval"); q != "" {
		v, e := strconv.Atoi(q)
		if e != nil || v < 1 {
			return 0, 0, fmt.Errorf("invalid interval")
		}
		intervalSec = v
	}
	fps = timelapseDefaultFPS
	if q := ctx.Query("fps"); q != "" {
		v, e := strconv.Atoi(q)
		if e != nil || v < 1 || v > timelapseMaxFPS {
			return 0, 0, fmt.Errorf("invalid fps")
		}
		fps = v
	}
	return time.Duration(intervalSec) * time.Second, fps, nil
}

func (s *Server) onTimelapseMP4(ctx *gin.Context, pathName string, start time.Time, duration time.Duration) {
	if err := conf.IsValidPathName(pathName); err != nil {
		s.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	if !s.doAuth(ctx, pathName) {
		return
	}
	if duration <= 0 {
		s.writeError(ctx, http.StatusBadRequest, fmt.Errorf("invalid duration"))
		return
	}
	if duration > maxArchiveDuration {
		duration = maxArchiveDuration
	}
	if _, err := s.safeFindPathConf(pathName); err != nil {
		s.writeError(ctx, http.StatusBadRequest, err)
		return
	}

	interval, fps, err := parseTimelapseQuery(ctx)
	if err != nil {
		s.writeError(ctx, http.StatusBadRequest, err)
		return
	}

	filename := fmt.Sprintf("timelapse-%d-%d.mp4", start.Unix(), int64(duration/time.Second))
	ctx.Header("Content-Type", "video/mp4")
	ctx.Header("Content-Disposition", `inline; filename="`+filename+`"`)
	ctx.Header("Cache-Control", "no-cache")
	ctx.Header("Accept-Ranges", "none")
	if requestIsHead(ctx) {
		ctx.Status(http.StatusOK)
		return
	}

	mp4, err := BuildTimelapseMP4(s.Index, pathName, start, duration, interval, fps)
	if err != nil {
		s.writeErrorNoLog(ctx, http.StatusNotFound, err)
		return
	}
	ctx.Data(http.StatusOK, "video/mp4", mp4)
}
