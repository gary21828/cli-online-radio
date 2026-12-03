package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	appName       = "longwave"
	legacyAppName = "shortwave-term"
)

type Favorites struct {
	Stations []Station `json:"stations"`
}

func configDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err == nil && dir != "" {
		return filepath.Join(dir, appName), nil
	}
	home, herr := os.UserHomeDir()
	if herr != nil {
		return "", herr
	}
	return filepath.Join(home, ".config", appName), nil
}

func favoritesPath() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "favorites.json"), nil
}

func legacyFavoritesPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", herr
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, legacyAppName, "favorites.json"), nil
}

func readFavoritesFile(path string) (*Favorites, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fav Favorites
	if err := json.Unmarshal(data, &fav); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if fav.Stations == nil {
		fav.Stations = []Station{}
	}
	return &fav, nil
}

// LoadFavorites never returns a nil Favorites. If the file is corrupt or
// unreadable it returns an empty library alongside the error so the UI can
// keep running and show a warning.
func LoadFavorites() (*Favorites, error) {
	path, err := favoritesPath()
	if err != nil {
		return &Favorites{Stations: []Station{}}, err
	}

	fav, err := readFavoritesFile(path)
	if err == nil {
		return fav, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return &Favorites{Stations: []Station{}}, fmt.Errorf("load favorites: %w", err)
	}

	// First run after the rename: migrate the old shortwave-term library.
	if legacyPath, lerr := legacyFavoritesPath(); lerr == nil {
		if legacy, lerr := readFavoritesFile(legacyPath); lerr == nil && len(legacy.Stations) > 0 {
			if saveErr := legacy.Save(); saveErr != nil {
				return legacy, fmt.Errorf("migrate favorites: %w", saveErr)
			}
			return legacy, nil
		}
	}

	return &Favorites{Stations: []Station{}}, nil
}

// Save writes atomically: a crash mid-write can never leave a truncated
// favorites file behind.
func (f *Favorites) Save() error {
	if f == nil {
		return nil
	}
	if f.Stations == nil {
		f.Stations = []Station{}
	}
	path, err := favoritesPath()
	if err != nil {
		return err
	}
	return atomicWriteJSON(path, f)
}

// atomicWriteJSON writes to a temporary file in the same directory, syncs it,
// then renames it over the target. Readers therefore see either the old file
// or the complete new one, never a partial write.
func atomicWriteJSON(path string, value interface{}) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".longwave-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (f *Favorites) Add(s Station) {
	if f == nil {
		return
	}
	for _, existing := range f.Stations {
		if existing.StationUUID == s.StationUUID {
			return
		}
	}
	f.Stations = append(f.Stations, s)
}

func (f *Favorites) Remove(uuid string) {
	if f == nil {
		return
	}
	filtered := make([]Station, 0, len(f.Stations))
	for _, s := range f.Stations {
		if s.StationUUID != uuid {
			filtered = append(filtered, s)
		}
	}
	f.Stations = filtered
}

func (f *Favorites) Has(uuid string) bool {
	if f == nil || uuid == "" {
		return false
	}
	for _, s := range f.Stations {
		if s.StationUUID == uuid {
			return true
		}
	}
	return false
}
