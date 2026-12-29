package chat

import (
	"strings"
	"testing"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/stretchr/testify/require"
)

func TestQuestionSummaryPreservesFullQuestion(t *testing.T) {
	t.Parallel()

	question := strings.Repeat("é", 80) + "\n" + strings.Repeat("x", 100)
	require.Equal(t, question, questionSummary(tools.QuestionParams{Question: question}))
}
