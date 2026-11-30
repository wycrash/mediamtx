package hls

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteMuxerErr(t *testing.T) {
	err := writeMuxerErr(fmt.Errorf("unable to extract DTS"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "muxer error")

	require.NoError(t, writeMuxerErr(nil))
}
