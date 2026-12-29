package tools

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/question"
	"github.com/stretchr/testify/require"
)

func TestFormatAnswers_Answered(t *testing.T) {
	t.Parallel()
	answers := []question.Answer{{FillInText: "ship it"}}
	questions := []question.Question{{Text: "Proceed with the release?", Type: question.TypeFreeText}}
	resp, err := formatAnswers(answers, questions)
	require.NoError(t, err)
	require.Contains(t, resp.Content, "Q1: Proceed with the release?")
	require.Contains(t, resp.Content, "User provided: ship it")
}

func TestFormatAnswers_Skipped(t *testing.T) {
	t.Parallel()
	questions := []question.Question{{Text: "Proceed?", Type: question.TypeFreeText}}
	resp, err := formatAnswers(nil, questions)
	require.NoError(t, err)
	require.Contains(t, resp.Content, "User skipped this question")

	resp, err = formatAnswers([]question.Answer{{}}, questions)
	require.NoError(t, err)
	require.Contains(t, resp.Content, "User skipped this question")
}

func TestFormatAnswers_AttachesMetadata(t *testing.T) {
	t.Parallel()
	questions := []question.Question{{Text: "Pick", Type: question.TypeFreeText}}
	answers := []question.Answer{{FillInText: "line one\nline two"}}

	resp, err := formatAnswers(answers, questions)
	require.NoError(t, err)
	require.Equal(t, "Q1: Pick\nUser provided: line one\nline two", resp.Content)

	var meta QuestionResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Equal(t, questions, meta.Questions)
	require.Equal(t, answers, meta.Answers)
}

// TestQuestionCancelledTurnIsACancellation verifies that a turn stopped
// while a question is open reads as the user cancelling it, not as a tool
// failure the model should retry.
func TestQuestionCancelledTurnIsACancellation(t *testing.T) {
	t.Parallel()
	svc := question.NewService()
	tool := NewQuestionTool(svc)

	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), SessionIDContextKey, "s"))
	go func() {
		require.Eventually(t, func() bool { return len(svc.Pending()) == 1 }, 2*time.Second, 5*time.Millisecond)
		cancel()
	}()
	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID: "c", Name: QuestionToolName,
		Input: `{"question":"Proceed?"}`,
	})
	require.NoError(t, err)
	require.True(t, resp.StopTurn, "the turn ends instead of retrying")
	require.Contains(t, resp.Content, "cancelled")
	require.Contains(t, resp.Metadata, string(message.ToolResultOutcomeCancelled))
}

// TestQuestionFreeformSchema verifies the fork's single free-text parameter
// and that the tool description tells the agent to address Sven.
func TestQuestionFreeformSchema(t *testing.T) {
	t.Parallel()
	var p QuestionParams
	require.NoError(t, json.Unmarshal([]byte(`{"question":"Which option?"}`), &p))
	require.Equal(t, "Which option?", p.Question)
	info := NewQuestionTool(nil).Info()
	require.Contains(t, info.Parameters, "question")
	require.NotContains(t, info.Parameters, "questions")
	require.Contains(t, info.Description, "Ask Sven")
}
