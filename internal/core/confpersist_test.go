package core

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/confpersist"
)

func TestConfPersistAPIDoesNotBlockResponse(t *testing.T) {
	confPath := filepath.Join(t.TempDir(), "mediamtx.yml")
	err := os.WriteFile(confPath, []byte("api: yes\n"+
		"apiAddress: 127.0.0.1:19997\n"+
		"rtsp: no\n"+
		"rtmp: no\n"+
		"hls: no\ncompatAPI: no\n"+
		"webrtc: no\n"+
		"srt: no\n"+
		"moq: no\n"), 0o644)
	require.NoError(t, err)

	p, ok := New([]string{confPath})
	require.True(t, ok)
	defer p.Close()

	saveStarted := make(chan struct{})
	saveRelease := make(chan struct{})
	defer close(saveRelease)
	p.saveConf = func(path string, value any) error {
		close(saveStarted)
		<-saveRelease
		return confpersist.Save(path, value)
	}

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr}
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:19997/v3/config/paths/add/newcam",
		strings.NewReader(`{"source":"rtsp://new"}`))
	require.NoError(t, err)

	type result struct {
		statusCode int
		err        error
	}
	resultCh := make(chan result, 1)
	go func() {
		res, requestErr := hc.Do(req)
		if requestErr != nil {
			resultCh <- result{err: requestErr}
			return
		}
		defer res.Body.Close()
		resultCh <- result{statusCode: res.StatusCode}
	}()

	select {
	case <-saveStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("configuration save did not start")
	}

	select {
	case res := <-resultCh:
		require.NoError(t, res.err)
		require.Equal(t, http.StatusOK, res.statusCode)
	case <-time.After(2 * time.Second):
		t.Fatal("API response is blocked by configuration save")
	}
}

func TestConfPersistAPI(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "mediamtx.yml")
	seed := []byte("api: yes\n" +
		"apiAddress: 127.0.0.1:19997\n" +
		"rtsp: no\n" +
		"rtmp: no\n" +
		"hls: no\ncompatAPI: no\n" +
		"webrtc: no\n" +
		"srt: no\n" +
		"moq: no\n" +
		"paths:\n" +
		"  seedcam:\n" +
		"    source: rtsp://seed\n")
	err := os.WriteFile(confPath, seed, 0o644)
	require.NoError(t, err)

	p, ok := New([]string{confPath})
	require.True(t, ok)

	jp := confpersist.JSONPath(confPath)
	require.False(t, confpersist.Exists(jp))

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr}
	apiBase := "http://127.0.0.1:19997"

	httpRequest(t, hc, http.MethodPost, apiBase+"/v3/config/paths/add/newcam",
		map[string]any{"source": "rtsp://new"}, nil)

	require.Eventually(t, func() bool {
		return confpersist.Exists(jp)
	}, 3*time.Second, 20*time.Millisecond)

	ymlAfter, err := os.ReadFile(confPath)
	require.NoError(t, err)
	require.Equal(t, seed, ymlAfter)

	p.Close()

	p, ok = New([]string{confPath})
	require.True(t, ok)

	var out map[string]any
	httpRequest(t, hc, http.MethodGet, apiBase+"/v3/config/paths/get/newcam", nil, &out)
	require.Equal(t, "rtsp://new", out["source"])

	httpRequest(t, hc, http.MethodDelete, apiBase+"/v3/config/paths/delete/newcam", nil, nil)
	require.Eventually(t, func() bool {
		cnf, _, loadErr := conf.Load(confPath, nil, nil)
		if loadErr != nil {
			return false
		}
		_, has := cnf.Paths["newcam"]
		return !has
	}, 3*time.Second, 20*time.Millisecond)

	p.Close()

	err = os.Remove(jp)
	require.NoError(t, err)

	p, ok = New([]string{confPath})
	require.True(t, ok)
	defer p.Close()

	req, err := http.NewRequest(http.MethodGet, apiBase+"/v3/config/paths/get/newcam", nil)
	require.NoError(t, err)
	res, err := hc.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	httpRequest(t, hc, http.MethodGet, apiBase+"/v3/config/paths/get/seedcam", nil, &out)
	require.Equal(t, "rtsp://seed", out["source"])
}
