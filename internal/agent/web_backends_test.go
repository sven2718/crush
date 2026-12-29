package agent

import (
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"github.com/stretchr/testify/require"
)

func TestNativeWebSearchToolUsesWireProtocol(t *testing.T) {
	t.Parallel()

	for _, providerType := range []catwalk.Type{catwalk.TypeMessages, anthropic.Name} {
		tool, err := nativeWebSearchTool(providerType, "claude-sonnet-5-5")
		require.NoError(t, err)
		require.Equal(t, "web_search", tool.ID)
	}

	for _, providerType := range []catwalk.Type{catwalk.TypeResponses, openai.Name} {
		tool, err := nativeWebSearchTool(providerType, "gpt-5")
		require.NoError(t, err)
		require.Equal(t, "web_search", tool.ID)
	}

	_, err := nativeWebSearchTool(catwalk.TypeCompletions, "some-model")
	require.ErrorContains(t, err, "no provider-native web search tool")
}
