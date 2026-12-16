package localapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
)

type SpeechSource interface {
	ResolveSpeech(inference.Capability, string) (inference.SpeechRunner, error)
}

func speechOutput(w http.ResponseWriter, r *http.Request, source SpeechSource, alias string, input inference.SpeechRequest) {
	if alias == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "model is required")
		return
	}
	if err := input.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	run, err := source.ResolveSpeech(input.Capability, alias)
	if errors.Is(err, ErrModelNotFound) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", err.Error())
		return
	}
	if err == nil {
		telemetry.SetModel(r.Context(), alias)
		var result inference.SpeechResult
		result, err = run(r.Context(), input)
		if err == nil {
			if input.Capability == inference.Transcription {
				writeJSON(w, http.StatusOK, map[string]string{"text": result.Text})
			} else {
				w.Header().Set("Content-Type", "audio/wav")
				_, _ = w.Write(result.Audio)
			}
			return
		}
	}
	if errors.Is(err, inference.ErrInvalidAudio) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_audio", err.Error())
		return
	}
	writeGenerationError(w, r, err)
}

func transcribe(w http.ResponseWriter, r *http.Request, source SpeechSource) {
	r.Body = http.MaxBytesReader(w, r.Body, inference.MaxAudio+(64<<10))
	if err := r.ParseMultipartForm(inference.MaxAudio + (64 << 10)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "expected multipart form with a WAV file and model")
		return
	}
	defer r.MultipartForm.RemoveAll()
	for key, values := range r.MultipartForm.Value {
		if len(values) != 1 || (key != "model" && key != "response_format") {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "supported form fields are model, file, and response_format")
			return
		}
	}
	if len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["file"]) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_audio", "exactly one file is required")
		return
	}
	format := r.PostForm.Get("response_format")
	if format != "" && format != "json" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "response_format must be json")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_audio", "file is required")
		return
	}
	defer file.Close()
	audio, err := io.ReadAll(io.LimitReader(file, inference.MaxAudio+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_audio", "could not read audio upload")
		return
	}
	speechOutput(w, r, source, r.PostForm.Get("model"), inference.SpeechRequest{Capability: inference.Transcription, Audio: audio})
}

func synthesize(w http.ResponseWriter, r *http.Request, source SpeechSource) {
	var input struct {
		Model          string `json:"model"`
		Input          string `json:"input"`
		Voice          string `json:"voice"`
		ResponseFormat string `json:"response_format"`
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_content_type", "expected application/json")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.ResponseFormat != "wav" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "expected model, input, voice, and response_format wav")
		return
	}
	speechOutput(w, r, source, input.Model, inference.SpeechRequest{Capability: inference.Synthesis, Input: input.Input, Voice: input.Voice})
}
