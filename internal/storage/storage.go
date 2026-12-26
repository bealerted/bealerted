// Package storage keeps the state of bealerted in a local directory, one file for each
// kind of data.
package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/prometheus/prometheus/tsdb/fileutil"
)

// version is the format of the files. An older bealerted must not misread newer files.
const version = 1

// Directory holds the files. Only one bealerted can use it at the same time.
type Directory struct {
	path string
	lock fileutil.Releaser
}

// file is the content of a file.
type file struct {
	Version int             `json:"version"`
	SavedAt time.Time       `json:"savedAt"`
	Data    json.RawMessage `json:"data"`
}

// Open creates the directory if needed, and locks it until Close.
func Open(path string) (*Directory, error) {
	// The labels and the comments may be private.
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	lock, _, err := fileutil.Flock(filepath.Join(path, "lock"))
	if err != nil {
		return nil, fmt.Errorf("storage: cannot lock %s, is it used by another bealerted? %w", path, err)
	}
	return &Directory{path: path, lock: lock}, nil
}

// Close lets another bealerted use the directory.
func (d *Directory) Close() error { return d.lock.Release() }

// Path returns the path of a directory for data that does not fit in one file.
func (d *Directory) Path(name string) string { return filepath.Join(d.path, name) }

func (d *Directory) file(name string) string { return filepath.Join(d.path, name+".json") }

// Read decodes a file and returns when it was written: the zero time if it does not exist.
func (d *Directory) Read(name string, data any) (time.Time, error) {
	content, err := os.ReadFile(d.file(name))
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: %w", err)
	}
	var f file
	if err = json.Unmarshal(content, &f); err == nil {
		if f.Version != version {
			return time.Time{}, fmt.Errorf("storage: %s has the format %d, this version of bealerted only reads the format %d", d.file(name), f.Version, version)
		}
		err = json.Unmarshal(f.Data, data)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: %s is damaged, move it to start without its content: %w", d.file(name), err)
	}
	return f.SavedAt, nil
}

// Write replaces a file. After a failure or a crash, the previous content remains.
func (d *Directory) Write(name string, savedAt time.Time, data any) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	content, err := json.Marshal(file{Version: version, SavedAt: savedAt, Data: encoded})
	if err != nil {
		return err
	}
	return Replace(d.file(name), content)
}

// Replace writes a whole file. After a failure or a crash, the previous content remains.
func Replace(path string, content []byte) error {
	temporary := path + ".tmp"
	if err := writeSynced(temporary, content); err != nil {
		return err
	}
	return fileutil.Rename(temporary, path)
}

// writeSynced writes a file down to the disk.
func writeSynced(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Sync(), f.Close())
}
