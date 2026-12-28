package brand

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/web"
)

// maxImage is the largest file: every visitor downloads it.
const maxImage = 512 << 10

// The formats of the images, by the end of their name.
var (
	LogoFormats = []string{".svg", ".png", ".jpg", ".webp"}
	IconFormats = []string{".svg", ".png"}
)

// Image is a picture of the configuration.
type Image struct {
	// Name is the one of its address. It tells nothing of the path of the file.
	Name string
	File web.File
}

// ReadImage reads a file, whose path starts at a directory. Its content gives its format, not its name.
func ReadImage(directory, path, name string, formats []string) (*Image, error) {
	return ReadPicture(directory, path, name, formats, maxImage)
}

// ReadPicture is ReadImage with another size at most.
func ReadPicture(directory, path, name string, formats []string, size int64) (*Image, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(directory, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() { // Reading a pipe would wait forever.
		return nil, fmt.Errorf("%s is not a file", path)
	}
	f, err := os.Open(path) //nolint:gosec // The configuration chooses it.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	content, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > size {
		return nil, fmt.Errorf("%s is too large: %d KiB at most", path, size>>10)
	}
	format, err := formatOf(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !slices.Contains(formats, format) {
		return nil, fmt.Errorf("%s is not an image that a page can show here, want %s", path, strings.ReplaceAll(strings.Join(formats, ", "), ".", ""))
	}
	return &Image{name + format, web.NewImage(format, content)}, nil
}

// formatOf returns the end of a name, or nothing.
func formatOf(content []byte) (string, error) {
	switch http.DetectContentType(content) {
	case "image/png":
		return ".png", nil
	case "image/jpeg":
		return ".jpg", nil
	case "image/webp":
		return ".webp", nil
	}
	// The entities of a file of Illustrator are not known here.
	reader := xml.NewDecoder(bytes.NewReader(content))
	reader.Strict = false
	reader.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	for {
		token, err := reader.RawToken()
		if err != nil {
			return "", nil //nolint:nilerr // It is not an SVG.
		}
		root, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if root.Name.Local != "svg" {
			return "", nil
		}
		if !slices.ContainsFunc(root.Attr, func(a xml.Attr) bool { return a.Name.Local == "xmlns" || a.Name.Space == "xmlns" }) {
			return "", errors.New(`browsers do not show this SVG: its element svg needs xmlns="http://www.w3.org/2000/svg"`)
		}
		return ".svg", nil
	}
}
