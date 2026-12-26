// Package files finds the files that the command line names.
package files

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/bmatcuk/doublestar/v4"
)

// Match returns the files that match a pattern, sorted. In addition to the syntax of
// filepath.Match, ** matches any number of directories and {a,b} one of several texts,
// as in vmalert. A pattern that matches no file is an error.
func Match(pattern string) ([]string, error) {
	// A path that exists is used as is, even with special characters in it.
	if info, err := os.Stat(pattern); err == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("%s: is a directory", pattern)
		}
		return []string{filepath.Clean(pattern)}, nil
	}
	matches, err := doublestar.FilepathGlob(pattern, doublestar.WithFilesOnly(), doublestar.WithFailOnIOErrors())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", pattern, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: no such file", pattern)
	}
	slices.Sort(matches)
	return matches, nil
}
