package agent

import (
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

// TestEvictOldImagesToFitPayloadBudget is a smoke test for the eviction
// helper that rescues sessions which accumulated too many image tool
// results to fit in Anthropic's 32 MB request cap.
//
// We simulate a fintech-shaped session: ~80 tool-result images at ~400
// KB base64 each, totaling well over the budget. After eviction the
// total should be at or below the eviction target (80% of budget),
// preserved images should keep their original mime/data, and evicted
// ones should be replaced by text placeholders that retain the
// tool_call_id linkage (mandatory: providers require it to match the
// originating assistant tool_use block).
func TestEvictOldImagesToFitPayloadBudget(t *testing.T) {
	t.Parallel()

	// 80 images × 400 KB base64 = 32 MB, well over the 24 MB budget.
	const imageCount = 80
	const perImageBytes = 400 * 1024

	// Each image is its own tool-message with one tool_result part.
	messages := make([]fantasy.Message, 0, imageCount)
	for i := 0; i < imageCount; i++ {
		messages = append(messages, fantasy.Message{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: callID(i),
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      strings.Repeat("A", perImageBytes),
						MediaType: "image/webp",
					},
				},
			},
		})
	}

	// Sanity: pre-eviction sum should exceed the budget.
	preTotal := totalImageBytes(messages)
	require.Greater(t, preTotal, MaxImagePayloadBytes,
		"test setup should exceed budget so eviction actually runs")

	out, evicted := evictOldImagesToFitPayloadBudget(messages)
	require.Greater(t, evicted, 0)

	// Post-eviction sum should be at or below the eviction target.
	postTotal := totalImageBytes(out)
	targetBytes := MaxImagePayloadBytes * 4 / 5
	require.LessOrEqual(t, postTotal, targetBytes,
		"post-eviction total should fit under 80%% of budget")

	// Newest images (back of the list) should be retained, oldest
	// evicted. Verify by walking back-to-front: every preserved-image
	// message we encounter must come after the last evicted one.
	lastEvictedIdx := -1
	firstRetainedIdx := -1
	for i, msg := range out {
		require.Len(t, msg.Content, 1)
		trp, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](msg.Content[0])
		require.True(t, ok)
		require.Equal(t, callID(i), trp.ToolCallID,
			"tool_call_id linkage must survive eviction")
		if _, isMedia := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](trp.Output); isMedia {
			if firstRetainedIdx < 0 {
				firstRetainedIdx = i
			}
		} else {
			text, isText := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](trp.Output)
			require.True(t, isText, "evicted part must be text placeholder")
			require.Contains(t, text.Text, "evicted",
				"placeholder should describe what happened")
			lastEvictedIdx = i
		}
	}
	require.Less(t, lastEvictedIdx, firstRetainedIdx,
		"all evictions should be older than all retentions")

	// Caller-side slice must be unchanged: eviction is non-destructive.
	require.Equal(t, preTotal, totalImageBytes(messages),
		"original message slice should not be mutated")
}

// TestEvictOldImagesToFitPayloadBudget_UnderBudget verifies the
// no-op path: when total payload fits under MaxImagePayloadBytes, the
// helper returns the original slice and evicts nothing.
func TestEvictOldImagesToFitPayloadBudget_UnderBudget(t *testing.T) {
	t.Parallel()

	// Two small images well under budget.
	messages := []fantasy.Message{
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "tool-1",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      strings.Repeat("A", 1024),
						MediaType: "image/webp",
					},
				},
			},
		},
		{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{
				fantasy.ToolResultPart{
					ToolCallID: "tool-2",
					Output: fantasy.ToolResultOutputContentMedia{
						Data:      strings.Repeat("A", 1024),
						MediaType: "image/webp",
					},
				},
			},
		},
	}

	out, evicted := evictOldImagesToFitPayloadBudget(messages)
	require.Equal(t, 0, evicted)
	require.Len(t, out, 2)
	require.Equal(t, 2048, totalImageBytes(out))
}

func callID(i int) string {
	// Stable padded id so it sorts the same way as iteration order.
	return "tool-" + padN(i, 4)
}

func padN(i, width int) string {
	s := ""
	for i > 0 {
		s = string(rune('0'+(i%10))) + s
		i /= 10
	}
	for len(s) < width {
		s = "0" + s
	}
	return s
}

func totalImageBytes(messages []fantasy.Message) int {
	total := 0
	for _, msg := range messages {
		for _, part := range msg.Content {
			trp, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok {
				continue
			}
			media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](trp.Output)
			if !ok {
				continue
			}
			total += len(media.Data)
		}
	}
	return total
}
