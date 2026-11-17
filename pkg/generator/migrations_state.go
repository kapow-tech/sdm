package generator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// MigrationsStateFile is the name of the declarative-mode state snapshot kept
// in the migrations directory. It is meant to be committed.
const MigrationsStateFile = "sdm.migrations.state.json"

// MigrationsStateVersion is the current state file format version.
const MigrationsStateVersion = 1

// MigrationsState is the snapshot of the schema as of the last declarative
// migration sdm wrote.
type MigrationsState struct {
	Version    int           `json:"version"`
	LastNumber int           `json:"last_number"`
	Protos     []ProtoSchema `json:"protos"`
}

// LoadMigrationsState reads MigrationsStateFile from dir. It returns (nil, nil)
// when the file does not exist, and an error for bad JSON or a version this
// sdm does not understand.
func LoadMigrationsState(dir string) (*MigrationsState, error) {
	p := filepath.Join(dir, MigrationsStateFile)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var s MigrationsState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s: invalid JSON: %w", p, err)
	}
	if s.Version != MigrationsStateVersion {
		return nil, fmt.Errorf("%s: unsupported state version %d (this sdm understands version %d)",
			p, s.Version, MigrationsStateVersion)
	}
	return &s, nil
}

// Marshal renders the state as indented JSON with a trailing newline. Output
// depends only on the state's contents.
func (s *MigrationsState) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
