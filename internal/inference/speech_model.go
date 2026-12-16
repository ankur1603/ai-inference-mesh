package inference

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// SpeechModelDigest identifies the checkpoint files read by the speech adapter.
func SpeechModelDigest(dir string, capability Capability) (string, error) {
	files := []string{"config.json"}
	switch capability {
	case Transcription:
		model := "weights.safetensors"
		if _, err := os.Stat(filepath.Join(dir, model)); errors.Is(err, os.ErrNotExist) {
			model = "weights.npz"
		}
		files = append(files, model)
	case Synthesis:
		files = append(files, "kokoro-v1_0.safetensors", "voices/"+Voice+".safetensors")
	default:
		return "", errors.New("unknown speech model capability")
	}
	hash := sha256.New()
	_, _ = fmt.Fprintln(hash, "mlx-mesh-speech-v1", capability)
	for _, name := range files {
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			file.Close()
			return "", fmt.Errorf("expected a regular model file %s", name)
		}
		if name == "config.json" {
			err = validateSpeechConfig(file, capability)
			if err == nil {
				_, err = file.Seek(0, io.SeekStart)
			}
			if err != nil {
				file.Close()
				return "", err
			}
		}
		_, _ = fmt.Fprintln(hash, name, info.Size())
		size, err := io.Copy(hash, file)
		file.Close()
		if err != nil {
			return "", err
		}
		if size != info.Size() {
			return "", fmt.Errorf("model file changed while hashing: %s", name)
		}
	}
	if capability == Synthesis {
		entries, err := filepath.Glob(filepath.Join(dir, "*.safetensors"))
		if err != nil || len(entries) != 1 {
			return "", errors.New("Kokoro requires exactly one top-level Safetensors weight file")
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func validateSpeechConfig(file *os.File, capability Capability) error {
	var config struct {
		ModelType string          `json:"model_type"`
		ModelFile *string         `json:"model_file"`
		AudioCtx  int             `json:"n_audio_ctx"`
		PLBert    json.RawMessage `json:"plbert"`
		ISTFTNet  json.RawMessage `json:"istftnet"`
	}
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	if decoder.Decode(&config) != nil || config.ModelFile != nil {
		return errors.New("invalid speech model config")
	}
	if capability == Synthesis && ((config.ModelType != "" && config.ModelType != "kokoro") || len(config.PLBert) == 0 || len(config.ISTFTNet) == 0) {
		return errors.New("synthesis requires a Kokoro checkpoint")
	}
	if capability == Transcription && (config.AudioCtx <= 0 || (config.ModelType != "" && config.ModelType != "whisper")) {
		return errors.New("transcription requires an MLX Whisper checkpoint")
	}
	return nil
}
