package tools

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/question"
)

const QuestionToolName = "question"

//go:embed question.md
var questionDescription string

// QuestionParams defines the parameters for the question tool.
type QuestionParams struct {
	Question string `json:"question" description:"The question to ask Sven. Markdown is supported; keep it self-contained."`
}

// QuestionResponseMetadata carries the question and answer so the UI can
// render them without parsing the LLM-facing text.
type QuestionResponseMetadata struct {
	Questions []question.Question `json:"questions"`
	Answers   []question.Answer   `json:"answers"`
}

// NewQuestionTool creates a new question tool.
func NewQuestionTool(svc question.Service) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		QuestionToolName,
		questionDescription,
		func(ctx context.Context, params QuestionParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sessionID := GetSessionFromContext(ctx)

			if strings.TrimSpace(params.Question) == "" {
				return fantasy.NewTextErrorResponse("question text is required"), nil
			}

			req := question.Request{
				SessionID:  sessionID,
				ToolCallID: call.ID,
				Questions: []question.Question{{
					Type: question.TypeFreeText,
					Text: params.Question,
				}},
			}

			answers, err := svc.Ask(ctx, req)
			if err != nil {
				// The turn ending while the question is open cancels it too.
				if errors.Is(err, question.ErrCancelled) || errors.Is(err, context.Canceled) {
					resp := fantasy.NewTextErrorResponse("User cancelled this question")
					resp.StopTurn = true
					return withToolOutcome(resp, message.ToolResultOutcomeCancelled), nil
				}
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			return formatAnswers(answers, req.Questions)
		},
	)
}

// formatAnswers converts structured answers into the model-facing response
// and preserves the original values as metadata for the chat renderer.
func formatAnswers(answers []question.Answer, questions []question.Question) (fantasy.ToolResponse, error) {
	if len(answers) == 0 {
		answers = []question.Answer{{}}
	}
	var b strings.Builder
	for i, answer := range answers {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if i < len(questions) {
			fmt.Fprintf(&b, "Q%d: %s\n", i+1, questions[i].Text)
		}
		formatted, _ := formatAnswer(&answer, question.Type(""))
		b.WriteString(formatted.Content)
	}
	meta := QuestionResponseMetadata{Questions: questions, Answers: answers}
	return fantasy.WithResponseMetadata(fantasy.NewTextResponse(b.String()), meta), nil
}

// formatAnswer formats a single answer for the LLM.
func formatAnswer(answer *question.Answer, _ question.Type) (fantasy.ToolResponse, error) {
	var b strings.Builder

	switch {
	case answer.Yes != nil:
		if *answer.Yes {
			b.WriteString("User answered: yes")
		} else {
			b.WriteString("User answered: no")
		}
	case len(answer.SelectedIDs) > 0 || answer.FillInText != "":
		// Selections and free-text can coexist for multi-choice;
		// report both so the model sees the complete answer.
		var parts []string
		if len(answer.SelectedIDs) > 0 {
			data, _ := json.Marshal(answer.SelectedIDs)
			parts = append(parts, fmt.Sprintf("User selected: %s", string(data)))
		}
		if answer.FillInText != "" {
			parts = append(parts, fmt.Sprintf("User provided: %s", answer.FillInText))
		}
		b.WriteString(strings.Join(parts, "\n"))
	default:
		b.WriteString("User skipped this question")
	}

	if len(answer.Notes) > 0 {
		b.WriteString("\n\nNotes:")
		for key, note := range answer.Notes {
			if key == question.QuestionNoteKey {
				fmt.Fprintf(&b, "\n- %s", note)
			} else {
				fmt.Fprintf(&b, "\n- [%s]: %s", key, note)
			}
		}
	}

	return fantasy.NewTextResponse(b.String()), nil
}
