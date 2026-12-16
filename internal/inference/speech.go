package inference

import (
	"bytes"
	"context"
	"errors"
	"strings"
)

type Capability string

const (
	Transcription Capability = "transcription"
	Synthesis     Capability = "speech"
	WholeText     Capability = "whole_text"
	MaxAudio                 = 8 << 20
	Voice                    = "af_heart"
)

func (c Capability) IsSpeech() bool { return c == Transcription || c == Synthesis }

// ProviderAlias separates expert provider keys from staged-text keys.
func (c Capability) ProviderAlias(model string) string {
	if c.IsSpeech() || c == WholeText {
		return string(c) + "/" + model
	}
	return model
}

type SpeechRequest struct {
	Capability Capability `json:"capability"`
	Input      string     `json:"input,omitempty"`
	Voice      string     `json:"voice,omitempty"`
	Audio      []byte     `json:"-"`
}

type SpeechResult struct {
	Text  string
	Audio []byte
}

type SpeechRunner func(context.Context, SpeechRequest) (SpeechResult, error)

var ErrInvalidAudio = errors.New("expected a PCM WAV file up to 60 seconds")

func IsWAV(audio []byte) bool {
	return len(audio) >= 44 && len(audio) <= MaxAudio &&
		bytes.Equal(audio[:4], []byte("RIFF")) && bytes.Equal(audio[8:12], []byte("WAVE"))
}

func (r SpeechRequest) Validate() error {
	switch r.Capability {
	case Transcription:
		if !IsWAV(r.Audio) || r.Input != "" || r.Voice != "" {
			return ErrInvalidAudio
		}
	case Synthesis:
		if strings.TrimSpace(r.Input) == "" || len(r.Input) > 4096 || r.Voice != Voice || len(r.Audio) != 0 {
			return errors.New("supply up to 4096 bytes of text and use voice af_heart")
		}
	default:
		return errors.New("unknown speech capability")
	}
	return nil
}
