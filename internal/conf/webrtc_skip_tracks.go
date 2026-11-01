package conf

import (
	"encoding/json"
	"strings"

	"github.com/bluenviron/mediamtx/internal/conf/jsonwrapper"
	"github.com/bluenviron/mediamtx/internal/formatlabel"
)

// WebRTCSkipTracks is the webrtcSkipTracks parameter.
type WebRTCSkipTracks []formatlabel.Label

// UnmarshalEnv implements env.Unmarshaler.
func (d *WebRTCSkipTracks) UnmarshalEnv(_ string, v string) error {
	if v == "" {
		*d = WebRTCSkipTracks{}
		return nil
	}

	byts, _ := json.Marshal(strings.Split(v, ","))
	return jsonwrapper.Unmarshal(byts, d)
}
