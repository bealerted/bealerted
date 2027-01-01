// Package files finds the files that the command line names.
package files

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	if !hidden(pattern) {
		// Kubernetes puts the files of a volume in hidden directories, such as ..data, and links to them:
		// each file would be there three times.
		matches = slices.DeleteFunc(matches, hidden)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: no such file", pattern)
	}
	slices.Sort(matches)
	return matches, nil
}

// hidden tells whether a path has a name such as ..data, which is not the parent directory.
func hidden(path string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(path), "/"), func(name string) bool { return len(name) > 2 && strings.HasPrefix(name, "..") })
}
