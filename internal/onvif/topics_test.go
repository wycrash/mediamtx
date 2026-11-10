package onvif

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveTopicsStar(t *testing.T) {
	filter, allow, all := ResolveTopics([]string{"*"})
	require.Equal(t, "", filter)
	require.Nil(t, allow)
	require.True(t, all)
}

func TestResolveTopicsSingleUsesWireFilter(t *testing.T) {
	filter, allow, all := ResolveTopics([]string{"tns1:VideoSource/MotionAlarm"})
	require.Equal(t, "tns1:VideoSource/MotionAlarm", filter)
	require.Equal(t, []string{"tns1:VideoSource/MotionAlarm"}, allow)
	require.False(t, all)
}

func TestResolveTopicsMultipleUsesLocalFilterOnly(t *testing.T) {
	configured := []string{
		"tns1:RuleEngine/CellMotionDetector/Motion",
		"tns1:AudioAnalytics/Audio/DetectedSound",
	}
	filter, allow, all := ResolveTopics(configured)
	require.Equal(t, "", filter)
	require.Equal(t, configured, allow)
	require.False(t, all)
	require.True(t, TopicAllowed("tns1:RuleEngine/CellMotionDetector/Motion", allow, all))
	require.True(t, TopicAllowed("tns1:AudioAnalytics/Audio/DetectedSound", allow, all))
	require.False(t, TopicAllowed("tns1:VideoEncoder", allow, all))
}

func TestResolveTopicsEmptyUsesDefaultLocalOnly(t *testing.T) {
	filter, allow, all := ResolveTopics(nil)
	require.Equal(t, "", filter)
	require.Equal(t, DefaultTopics, allow)
	require.False(t, all)
}
