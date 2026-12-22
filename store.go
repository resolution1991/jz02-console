package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var adminUsername = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_.-]{2,31}$")

type adminCredential struct {
	Name            string `json:"username"`
	EncodedVerifier string `json:"verifier"`
	verifier        passwordVerifier
}

func parseAdmin(name, encoded string) (adminCredential, error) {
	if !adminUsername.MatchString(name) {
		return adminCredential{}, errors.New("invalid administrator username")
	}
	verifier, err := parseVerifier(encoded)
	if err != nil {
		return adminCredential{}, err
	}
	return adminCredential{Name: name, EncodedVerifier: strings.TrimSpace(encoded), verifier: verifier}, nil
}

func (a adminCredential) matches(username, password string) bool {
	return a.Name != "" && a.verifier.matchesAccount(a.Name, username, password)
}

type consoleConfig struct {
	Listeners    []string
	Admin        adminCredential
	AdminPath    string
	SetupDigest  [sha256.Size]byte
	ConfigSocket string
}

func loadConsoleConfig(statePath, legacyPath, tokenPath, socketPath string) (consoleConfig, error) {
	config := consoleConfig{AdminPath: statePath, ConfigSocket: socketPath}
	if statePath != "" {
		data, err := readBoundedFile(statePath, 1024)
		if err == nil {
			var persisted adminCredential
			if err := json.Unmarshal(data, &persisted); err != nil {
				return config, errors.New("invalid administrator state")
			}
			config.Admin, err = parseAdmin(persisted.Name, persisted.EncodedVerifier)
			if err != nil {
				return config, fmt.Errorf("load administrator state: %w", err)
			}
			return config, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return config, fmt.Errorf("read administrator state: %w", err)
		}
	}
	if legacyPath != "" {
		data, err := readBoundedFile(legacyPath, 512)
		if err != nil {
			return config, fmt.Errorf("read legacy administrator verifier: %w", err)
		}
		config.Admin, err = parseAdmin(adminName, string(data))
		if err != nil {
			return config, fmt.Errorf("load legacy administrator verifier: %w", err)
		}
		if statePath != "" {
			if err := saveAdmin(statePath, config.Admin, true); err != nil {
				return config, fmt.Errorf("migrate administrator state: %w", err)
			}
		}
		return config, nil
	}
	if statePath == "" || tokenPath == "" {
		return config, errors.New("specify an administrator verifier, existing state, or an administrator state with a setup token file")
	}
	raw, err := readBoundedFile(tokenPath, 128)
	if err != nil {
		return config, fmt.Errorf("read setup token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(decoded) != randomBytes || len(token) != base64.RawURLEncoding.EncodedLen(randomBytes) {
		return config, errors.New("setup token must encode 32 cryptographically random bytes as unpadded base64url")
	}
	config.SetupDigest = sha256.Sum256([]byte(token))
	return config, nil
}

func saveAdmin(path string, admin adminCredential, first bool) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".admin-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(admin); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if first {
		// Initial setup and migration may never overwrite an existing account.
		err = os.Link(file.Name(), path)
	} else {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return err
	}
	if parent, err := os.Open(dir); err == nil {
		parent.Sync()
		parent.Close()
	}
	return nil
}

func loadListenFile(listen *addresses, path string) error {
	data, err := readBoundedFile(path, 4096)
	if err != nil {
		return fmt.Errorf("read listener configuration: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		address := strings.TrimSpace(line)
		if address == "" || strings.HasPrefix(address, "#") {
			continue
		}
		if err := listen.Set(address); err != nil {
			return fmt.Errorf("parse listener configuration: %w", err)
		}
	}
	return nil
}
