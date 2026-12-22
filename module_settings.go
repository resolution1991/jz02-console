package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const maxModuleSettings = 16 << 10

// ModuleSettings persists one small, typed JSON configuration for a module.
// Construct one instance per module during startup and share it across handlers.
type ModuleSettings[T any] struct {
	mu       sync.Mutex
	path     string
	defaults func() T
	validate func(T) error
}

func OpenModuleSettings[T any](stateDir, id string, defaults func() T, validate func(T) error) (*ModuleSettings[T], error) {
	if !filepath.IsAbs(stateDir) || !moduleID.MatchString(id) || defaults == nil || validate == nil {
		return nil, errors.New("invalid module settings registration")
	}
	if err := validate(defaults()); err != nil {
		return nil, err
	}
	return &ModuleSettings[T]{
		path:     filepath.Join(stateDir, "modules", id+".json"),
		defaults: defaults,
		validate: validate,
	}, nil
}

func (s *ModuleSettings[T]) Load() (T, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value := s.defaults()
	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return value, nil
	}
	if err != nil {
		return value, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxModuleSettings+1))
	if err != nil {
		return value, err
	}
	if len(data) > maxModuleSettings {
		return value, errors.New("module settings exceed size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return value, errors.New("invalid trailing module settings data")
	}
	return value, s.validate(value)
}

func (s *ModuleSettings[T]) Save(value T) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validate(value); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if len(data)+1 > maxModuleSettings {
		return errors.New("module settings exceed size limit")
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".settings-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(append(data, '\n'))
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
