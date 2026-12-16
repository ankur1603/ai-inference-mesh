// Package inference defines the generation messages shared by the API and worker adapters.
package inference

import (
	"context"
	"errors"
)

type TextRunner func(context.Context, Request, func(Event) error) error

func (run TextRunner) Generate(ctx context.Context, request Request, emit func(Event) error) error {
	return run(ctx, request, emit)
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Request struct {
	Messages    []Message `json:"messages"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature float64   `json:"temperature"`
	TopP        float64   `json:"top_p"`
}

type Event struct {
	TokenID          *int   `json:"token_id,omitempty"`
	Text             string `json:"text"`
	FinishReason     string `json:"finish_reason"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	Error            string `json:"error"`
}

var ErrBusy = errors.New("worker is serving another request")

var ErrUnavailable = errors.New("no complete model route is available")

var ErrWarming = errors.New("a worker is loading the model")
