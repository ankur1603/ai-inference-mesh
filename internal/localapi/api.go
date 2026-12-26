package localapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
)

type Generator interface {
	Generate(context.Context, inference.Request, func(inference.Event) error) error
}

var ErrModelNotFound = errors.New("model is not available on this node")

// ModelSource provides the current model aliases and resolves one request to a generator.
type ModelSource interface {
	Models() []string
	Resolve(string) (Generator, error)
}

type singleModel struct {
	name      string
	generator Generator
}

func (m singleModel) Models() []string { return []string{m.name} }

func (m singleModel) Resolve(name string) (Generator, error) {
	if name != m.name {
		return nil, ErrModelNotFound
	}
	return m.generator, nil
}

type API struct {
	source  ModelSource
	created int64
}

func New(model string, generator Generator) http.Handler {
	return NewCatalog(singleModel{model, generator}, nil)
}

func NewCatalog(source ModelSource, catalogPages http.Handler) http.Handler {
	api := &API{source: source, created: time.Now().Unix()}
	mux := http.NewServeMux()
	inferenceSlots := make(chan struct{}, 8)
	limited := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			select {
			case inferenceSlots <- struct{}{}:
				defer func() { <-inferenceSlots }()
				next(w, r)
			default:
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusTooManyRequests, "rate_limit_error", "request_limit", "too many active inference requests")
			}
		}
	}
	mux.HandleFunc("GET /v1/models", api.models)
	if catalogPages != nil {
		mux.Handle("/catalog", catalogPages)
		mux.Handle("/catalog/", catalogPages)
	}
	mux.HandleFunc("POST /v1/chat/completions", telemetry.HTTP("api.chat", limited(api.chat)))
	if speech, ok := source.(SpeechSource); ok {
		mux.HandleFunc("POST /v1/audio/transcriptions", telemetry.HTTP("api.transcribe", limited(func(w http.ResponseWriter, r *http.Request) {
			transcribe(w, r, speech)
		})))
		mux.HandleFunc("POST /v1/audio/speech", telemetry.HTTP("api.speech", limited(func(w http.ResponseWriter, r *http.Request) {
			synthesize(w, r, speech)
		})))
	}
	return LoopbackOnly(mux)
}

// LoopbackOnly checks the Host header for local HTTP surfaces.
func LoopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		if !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
			writeError(w, http.StatusForbidden, "invalid_request_error", "non_local_host", "the API requires a loopback host")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead &&
			(r.Header.Get("Sec-Fetch-Site") == "cross-site" ||
				(r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+r.Host)) {
			writeError(w, http.StatusForbidden, "invalid_request_error", "cross_origin", "cross-origin writes are denied")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (api *API) models(w http.ResponseWriter, _ *http.Request) {
	names := api.source.Models()
	models := make([]map[string]any, 0, len(names))
	for _, name := range names {
		models = append(models, map[string]any{
			"id": name, "object": "model", "created": api.created, "owned_by": "local",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": models})
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Tools               []toolSpec      `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	Parallel            *bool           `json:"parallel_tool_calls"`
	Format              *responseFormat `json:"response_format"`
	N                   *int            `json:"n"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	Stream              bool            `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type usage struct {
	PromptTokens     int          `json:"prompt_tokens"`
	CompletionTokens int          `json:"completion_tokens"`
	TotalTokens      int          `json:"total_tokens"`
	PromptDetails    *promptUsage `json:"prompt_tokens_details,omitempty"`
}

type promptUsage struct {
	CachedTokens int `json:"cached_tokens"`
}

type completion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   *usage   `json:"usage,omitempty"`
}

type choice struct {
	Index        int          `json:"index"`
	Message      *chatMessage `json:"message,omitempty"`
	Delta        *delta       `json:"delta,omitempty"`
	FinishReason *string      `json:"finish_reason"`
}

type delta struct {
	ToolCalls []toolCall `json:"tool_calls,omitempty"`
	Role      string     `json:"role,omitempty"`
	Content   string     `json:"content,omitempty"`
}

func (api *API) chat(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_content_type", "expected application/json")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()

	var request chatRequest
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "expected one JSON object")
		return
	}
	generator, err := api.source.Resolve(request.Model)
	if errors.Is(err, ErrModelNotFound) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", err.Error())
		return
	}
	if err != nil {
		writeGenerationError(w, r, err)
		return
	}

	telemetry.SetModel(r.Context(), request.Model)
	plan := &chatPlan{backend: generator, streamText: request.Stream}
	generation, err := request.generation(plan)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	var idBytes [12]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "request_id_failed", "could not create a request ID")
		return
	}
	result := completion{
		ID: "chatcmpl-" + hex.EncodeToString(idBytes[:]), Created: time.Now().Unix(), Model: request.Model,
	}
	plan.id = result.ID
	if request.Stream {
		stream(w, r, plan, request, generation, result)
		return
	}

	var text strings.Builder
	var final inference.Event
	err = plan.Generate(r.Context(), generation, func(event inference.Event) error {
		text.WriteString(event.Text)
		final = event
		return nil
	})
	if err != nil {
		writeGenerationError(w, r, err)
		return
	}
	result.Object = "chat.completion"
	result.Choices = []choice{{
		Index: 0, Message: &chatMessage{Role: "assistant", Content: textContent(text.String()), ToolCalls: plan.calls},
		FinishReason: &final.FinishReason,
	}}
	result.Usage = tokenUsage(final)
	writeJSON(w, http.StatusOK, result)
}

func (request chatRequest) generation(plan *chatPlan) (inference.Request, error) {
	messages, err := plan.prepare(request)
	result := inference.Request{Messages: messages, MaxTokens: 256, TopP: 1}
	if err != nil {
		return result, err
	}
	if request.MaxTokens != nil && request.MaxCompletionTokens != nil {
		return result, errors.New("supply only one of max_tokens or max_completion_tokens")
	}
	if request.MaxTokens != nil {
		result.MaxTokens = *request.MaxTokens
	}
	if request.MaxCompletionTokens != nil {
		result.MaxTokens = *request.MaxCompletionTokens
	}
	if result.MaxTokens < 1 || result.MaxTokens > 4096 {
		return result, errors.New("maximum completion tokens must be between 1 and 4096")
	}
	if request.Temperature != nil {
		result.Temperature = *request.Temperature
	}
	if result.Temperature < 0 || result.Temperature > 2 {
		return result, errors.New("temperature must be between 0 and 2")
	}
	if request.TopP != nil {
		result.TopP = *request.TopP
	}
	if result.TopP <= 0 || result.TopP > 1 {
		return result, errors.New("top_p must be greater than 0 and at most 1")
	}
	if request.StreamOptions != nil && !request.Stream {
		return result, errors.New("stream_options requires stream=true")
	}
	return result, nil
}

func stream(w http.ResponseWriter, r *http.Request, generator *chatPlan, request chatRequest, generation inference.Request, result completion) {
	result.Object = "chat.completion.chunk"
	controller := http.NewResponseController(w)
	started := false

	send := func(value any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
		return controller.Flush()
	}
	sendChoice := func(delta delta, finish *string) error {
		result.Choices = []choice{{Delta: &delta, FinishReason: finish}}
		return send(result)
	}

	err := generator.Generate(r.Context(), generation, func(event inference.Event) error {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			started = true
			if err := sendChoice(delta{Role: "assistant"}, nil); err != nil {
				return err
			}
		}
		if event.Text != "" {
			if err := sendChoice(delta{Content: event.Text}, nil); err != nil {
				return err
			}
			telemetry.FirstOutput(r.Context())
		}
		if event.FinishReason == "" {
			return nil
		}
		if len(generator.calls) > 0 {
			for i := range generator.calls {
				generator.calls[i].Index = &i
			}
			if err := sendChoice(delta{ToolCalls: generator.calls}, nil); err != nil {
				return err
			}
		}
		if err := sendChoice(delta{}, &event.FinishReason); err != nil {
			return err
		}
		if request.StreamOptions != nil && request.StreamOptions.IncludeUsage {
			result.Choices = []choice{}
			result.Usage = tokenUsage(event)
			return send(result)
		}
		return nil
	})
	if err != nil {
		telemetry.FailRequest(r.Context(), err)
		if !started {
			writeGenerationError(w, r, err)
		} else if r.Context().Err() == nil {
			_ = send(errorBody("server_error", "generation_failed", "model generation was interrupted"))
		}
		return
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = controller.Flush()
}

func tokenUsage(event inference.Event) *usage {
	result := &usage{PromptTokens: event.PromptTokens, CompletionTokens: event.CompletionTokens, TotalTokens: event.PromptTokens + event.CompletionTokens}
	if event.CachedPromptTokens > 0 {
		result.PromptDetails = &promptUsage{CachedTokens: event.CachedPromptTokens}
	}
	return result
}

func writeGenerationError(w http.ResponseWriter, r *http.Request, err error) {
	telemetry.FailRequest(r.Context(), err)
	if r.Context().Err() != nil {
		return
	}
	var overflow *inference.ContextLengthError
	if errors.As(err, &overflow) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
			"type":                    "invalid_request_error",
			"code":                    "context_length_exceeded",
			"message":                 overflow.Error(),
			"prompt_tokens":           overflow.PromptTokens,
			"requested_output_tokens": overflow.CompletionTokens,
			"context_limit":           overflow.Limit,
		}})
		return
	}
	var retry *toolRetryError
	if errors.As(err, &retry) {
		// The model already received a corrective turn. A retryable server
		// status would make clients repeat the same failed request.
		writeError(w, http.StatusUnprocessableEntity, "server_error", "tool_retry_exhausted", retry.Error())
		return
	}
	if errors.Is(err, errInvalidOutput) {
		writeError(w, http.StatusBadGateway, "server_error", "invalid_model_output", err.Error())
		return
	}
	if errors.Is(err, inference.ErrBusy) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "server_error", "worker_busy", "model is busy")
		return
	}
	if errors.Is(err, inference.ErrContextCapacity) {
		w.Header().Set("Retry-After", "3")
		writeError(w, http.StatusServiceUnavailable, "server_error", "insufficient_context_capacity",
			"Workers lack free KV-cache memory for this request. Shorten the input or output allowance, or retry when memory is available.")
		return
	}
	if errors.Is(err, inference.ErrWarming) {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "server_error", "model_warming", "a worker is loading the model")
		return
	}
	if errors.Is(err, inference.ErrUnavailable) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "server_error", "model_unavailable", "no complete model route is available")
		return
	}
	writeError(w, http.StatusBadGateway, "server_error", "generation_failed", "model worker could not finish generation")
}

func errorBody(kind, code, message string) map[string]any {
	return map[string]any{"error": map[string]string{"type": kind, "code": code, "message": message}}
}

func writeError(w http.ResponseWriter, status int, kind, code, message string) {
	writeJSON(w, status, errorBody(kind, code, message))
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
