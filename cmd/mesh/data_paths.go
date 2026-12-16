package main

import (
	"os"
	"path/filepath"
	"runtime"
)

// meshDataRoot follows the same platform locations as the cluster launcher.
func meshDataRoot() (string, error) {
	if configured := os.Getenv("MESH_DATA_DIR"); configured != "" {
		return filepath.Abs(configured)
	}
	switch runtime.GOOS {
	case "windows":
		if base := os.Getenv("LOCALAPPDATA"); base != "" {
			return filepath.Join(base, "AI Inference Mesh"), nil
		}
	case "darwin":
	default:
		if base := os.Getenv("XDG_DATA_HOME"); base != "" {
			return filepath.Join(base, "ai-inference-mesh"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "AI Inference Mesh"), nil
	case "windows":
		return filepath.Join(home, "AppData", "Local", "AI Inference Mesh"), nil
	default:
		return filepath.Join(home, ".local", "share", "ai-inference-mesh"), nil
	}
}
