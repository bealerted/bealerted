package web

import (
	"cmp"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// policy only allows the files and the API of this server. The sites that can show the page come
// after it.
const policy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; manifest-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors "

// imagePolicy is for the images that the program did not write. An SVG can have its own styles, and nothing
// else: opened alone, it is a page of this server.
const imagePolicy = "default-src 'none'; style-src 'unsafe-inline'; sandbox; frame-ancestors "

// shared has the files that all the interfaces use: their style, their logo and lib.js.
//
//go:embed static
var shared embed.FS

var types = map[string]string{
	".html": "text/html; charset=utf-8", ".json": "application/json", ".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml",
	".png": "image/png", ".jpg": "image/jpeg", ".webp": "image/webp",
	".rss": "application/rss+xml; charset=utf-8", ".ics": "text/calendar; charset=utf-8",
}

// File is an answer that is the same for everyone.
type File struct {
	content             []byte
	etag, class, policy string
}

// NewFile returns a file with a content. The extension, such as .html, gives its type.
func NewFile(extension string, content []byte) File {
	sum := sha256.Sum256(content)
	return File{content, `"` + hex.EncodeToString(sum[:8]) + `"`, types[extension], policy}
}

// Hash changes with the content.
func (f File) Hash() string { return strings.Trim(f.etag, `"`) }

// Content is what the file has. Nobody must change it.
func (f File) Content() []byte { return f.content }

// NewImage is NewFile for an image of the configuration.
func NewImage(extension string, content []byte) File {
	f := NewFile(extension, content)
	f.policy = imagePolicy
	return f
}

// Files are those of an interface, by name.
type Files map[string]File

// NewFiles returns the files of the directory static, and the shared ones.
func NewFiles(own embed.FS) Files {
	files := Files{}
	for _, source := range []embed.FS{shared, own} {
		entries, err := source.ReadDir("static")
		if err != nil {
			panic(err) // They are in the program.
		}
		for _, entry := range entries {
			content, err := fs.ReadFile(source, "static/"+entry.Name())
			if err != nil {
				panic(err)
			}
			files[entry.Name()] = NewFile(path.Ext(entry.Name()), content)
		}
	}
	return files
}

// Interface serves the files of an interface. The address starts and ends with a slash.
func Interface(address string, own embed.FS) http.Handler {
	files := NewFiles(own)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		files.Serve(w, r, cmp.Or(strings.TrimPrefix(r.URL.Path, address), "index.html"), "'none'")
	})
}

// Serve answers with a file. The sites are those that can show it inside their own pages, in the
// format of frame-ancestors.
func (files Files) Serve(w http.ResponseWriter, r *http.Request, name, sites string) {
	f, exists := files[name]
	if !exists {
		http.NotFound(w, r)
		return
	}
	f.Serve(w, r, sites)
}

// Serve is the same for a single file.
func (f File) Serve(w http.ResponseWriter, r *http.Request, sites string) {
	for header, value := range map[string]string{
		"Content-Type": f.class, "ETag": f.etag, "Content-Security-Policy": f.policy + sites, "X-Content-Type-Options": "nosniff",
		"Referrer-Policy": "no-referrer",
		// An upgrade must not mix the files of two versions.
		"Cache-Control": "no-cache",
	} {
		w.Header().Set(header, value)
	}
	if r.Header.Get("If-None-Match") == f.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(f.content)
}

// Redirect sends the browser to an interface. The address is relative, so that it works
// behind a proxy that adds a prefix. Browsers keep the part after #, which the links of the
// notifications have.
func Redirect(address string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", strings.TrimPrefix(address, "/"))
		w.WriteHeader(http.StatusFound)
	})
}
