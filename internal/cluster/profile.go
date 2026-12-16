package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const profileFile = "node.json"

type NodeProfile struct {
	Name string `json:"name"`
}

// LoginName returns the default display name for a new node.
func LoginName() string {
	if account, err := user.Current(); err == nil {
		if name, err := normalizeName(account.Username); err == nil {
			return name
		}
	}
	if name, err := normalizeName(os.Getenv("LOGNAME")); err == nil {
		return name
	}
	return "mesh-node"
}

// ReadProfile supports state directories created before node names were saved.
func ReadProfile(dir string) (NodeProfile, error) {
	raw, err := readRecord(filepath.Join(dir, profileFile))
	if errors.Is(err, os.ErrNotExist) {
		return NodeProfile{Name: LoginName()}, nil
	}
	if err != nil {
		return NodeProfile{}, err
	}
	var profile NodeProfile
	if err := json.Unmarshal(raw, &profile); err != nil {
		return profile, err
	}
	profile.Name, err = normalizeName(profile.Name)
	return profile, err
}

func normalizeName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" || len(name) > 80 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", errors.New("node name must be printable and at most 80 UTF-8 bytes")
	}
	return name, nil
}

func saveProfile(dir, choice string) error {
	if strings.TrimSpace(choice) == "" {
		if _, err := os.Stat(filepath.Join(dir, profileFile)); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		choice = LoginName()
	}
	name, err := normalizeName(choice)
	if err != nil {
		return err
	}
	raw, err := encode(NodeProfile{Name: name})
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, profileFile), raw)
}
