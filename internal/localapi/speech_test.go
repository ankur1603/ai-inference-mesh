package localapi

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-inference-mesh/internal/inference"
)

type speechSource struct {
	singleModel
	run inference.SpeechRunner
}

func (s speechSource) ResolveSpeech(capability inference.Capability, model string) (inference.SpeechRunner, error) {
	if (capability == inference.Transcription && model == "whisper") || (capability == inference.Synthesis && model == "kokoro") {
		return s.run, nil
	}
	return nil, ErrModelNotFound
}

func TestSpeechEndpoints(t *testing.T) {
	wav := make([]byte, 44)
	copy(wav, "RIFF")
	copy(wav[8:], "WAVE")
	handler := NewCatalog(speechSource{run: func(_ context.Context, input inference.SpeechRequest) (inference.SpeechResult, error) {
		if input.Capability == inference.Transcription {
			if !bytes.Equal(input.Audio, wav) {
				t.Fatalf("incorrect upload: %v", input.Audio)
			}
			return inference.SpeechResult{Text: "Paris"}, nil
		}
		return inference.SpeechResult{Audio: wav}, nil
	}}, nil)

	var form bytes.Buffer
	multipartWriter := multipart.NewWriter(&form)
	if err := multipartWriter.WriteField("model", "whisper"); err != nil {
		t.Fatal(err)
	}
	file, err := multipartWriter.CreateFormFile("file", "sample.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(wav); err != nil {
		t.Fatal(err)
	}
	if err := multipartWriter.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "http://localhost/v1/audio/transcriptions", &form)
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != "{\"text\":\"Paris\"}\n" {
		t.Fatalf("wrong transcription response: %d %s", response.Code, response.Body)
	}

	request = httptest.NewRequest(http.MethodPost, "http://localhost/v1/audio/speech",
		strings.NewReader(`{"model":"kokoro","input":"Paris","voice":"af_heart","response_format":"wav"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "audio/wav" || !bytes.Equal(response.Body.Bytes(), wav) {
		t.Fatalf("wrong synthesis response: %d %v", response.Code, response.Header())
	}
}
