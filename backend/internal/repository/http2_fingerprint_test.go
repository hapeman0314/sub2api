package repository

import (
	"testing"

	reqhttp2 "github.com/imroc/req/v3/http2"
	"github.com/stretchr/testify/require"
)

func TestNodeJSHTTP2FingerprintMatchesNghttp2Defaults(t *testing.T) {
	settings := make(map[reqhttp2.SettingID]uint32, len(nodeJSHTTP2Settings))
	for _, s := range nodeJSHTTP2Settings {
		settings[s.ID] = s.Val
	}

	require.Equal(t, uint32(4096), settings[reqhttp2.SettingHeaderTableSize])
	require.Equal(t, uint32(0), settings[reqhttp2.SettingEnablePush])
	require.Equal(t, uint32(65535), settings[reqhttp2.SettingInitialWindowSize], "must use nghttp2 default 65535, not Chrome's 6291456")
	require.Equal(t, uint32(16384), settings[reqhttp2.SettingMaxFrameSize])
	require.NotEqual(t, uint32(15663105), nodeJSHTTP2ConnectionFlow, "must not use Chrome's 15MB WINDOW_UPDATE")
	require.GreaterOrEqual(t, nodeJSHTTP2ConnectionFlow, uint32(1), "must stay >= 1 so req/v3 does not fall back to Go's 1 GiB WINDOW_UPDATE")
	require.Less(t, nodeJSHTTP2ConnectionFlow, uint32(1<<20))
}
