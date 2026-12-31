package search

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
)

const (
	manifestFile       = "manifest.json"
	manifestVersion    = 2
	oldManifestVersion = 1
)

var storageFile = regexp.MustCompile(`^(\d{6,}\.(seg|wal)|\d{6,}\.seg\.tmp|manifest\.json\.tmp)$`)

type manifest struct {
	Version  int            `json:"version"`
	Next     int            `json:"next"`
	Mapping  storedMapping  `json:"mapping"`
	Segments []segmentEntry `json:"segments"`
	WAL      string         `json:"wal"`
}

type segmentEntry struct {
	File string `json:"file"`
	Dead []byte `json:"dead"`
}

func (m *manifest) nextFile(extension string) string {
	m.Next++
	return fmt.Sprintf("%06d.%s", m.Next, extension)
}

func readManifest(dir string) (manifest, error) {
	var m manifest
	data, err := os.ReadFile(filepath.Join(dir, manifestFile))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("%w: manifest: %v", errCorrupt, err)
	}
	if m.Version == oldManifestVersion {
		m.Version = manifestVersion
	}
	if m.Version != manifestVersion {
		return m, fmt.Errorf("unsupported manifest version %d", m.Version)
	}
	return m, nil
}

func writeManifest(dir string, m manifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(dir, manifestFile), data)
}

func replaceFile(path string, data []byte) error {
	temporary := path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func removeOrphans(dir string, m manifest) error {
	keep := map[string]bool{m.WAL: true}
	for _, s := range m.Segments {
		keep[s.File] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if keep[entry.Name()] || !storageFile.MatchString(entry.Name()) {
			continue
		}
		removeFile(filepath.Join(dir, entry.Name()))
	}
	return nil
}

func removeFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("could not remove obsolete file %s: %v", path, err)
	}
}
