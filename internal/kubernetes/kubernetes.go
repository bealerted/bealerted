// Package kubernetes follows the objects of a Kubernetes API: it reads them all, then receives each
// change. It only reads, with the rights get, list and watch.
package kubernetes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
)

const (
	// serviceAccount has the files that Kubernetes gives to each container.
	serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

	// pageSize is how many objects a request asks for.
	pageSize    = 500
	maxResponse = 256 << 20
	maxError    = 64 << 10
	// watchTime is how long the API sends the changes before a new request. A connection that is dead
	// without a word is found by then.
	watchTime = 4 * time.Minute
	// After a failure, the API is asked again after minRetry, then twice as long until maxRetry.
	minRetry = time.Second
	maxRetry = 30 * time.Second
)

// Config tells how to reach an API, and which namespaces to read.
type Config struct {
	// Config has a nil URL inside a cluster: Kubernetes then gives the address and the token.
	httpclient.Config
	// Namespaces are the only ones to read. All of them if it is empty and OwnNamespace is false.
	Namespaces []string
	// OwnNamespace adds the namespace of this program.
	OwnNamespace bool
	// ServiceAccount is the directory of the files that Kubernetes gives to a container. Empty means
	// the usual one.
	ServiceAccount string
}

// Client reads an API.
type Client struct {
	http *httpclient.Client
	// Namespaces are those to read, one by one. An empty name means all of them.
	Namespaces []string
}

// New returns a client.
func New(config Config) (*Client, error) {
	directory := cmp.Or(config.ServiceAccount, serviceAccount)
	if config.URL == nil {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("api_server is required, as this program does not run in Kubernetes")
		}
		config.URL = &url.URL{Scheme: "https", Host: net.JoinHostPort(host, port)}
		config.BearerTokenFile = filepath.Join(directory, "token") // Read for each request, as it changes.
		config.TLS.CAFile = filepath.Join(directory, "ca.crt")
	}
	names := slices.Clone(config.Namespaces)
	if config.OwnNamespace {
		own, err := os.ReadFile(filepath.Join(directory, "namespace"))
		if err != nil {
			return nil, fmt.Errorf("the namespace of this program is not known: %w", err)
		}
		names = append(names, strings.TrimSpace(string(own)))
	}
	if len(names) == 0 {
		names = []string{""}
	}
	slices.Sort(names)
	client, err := httpclient.New(config.Config)
	if err != nil {
		return nil, err
	}
	return &Client{client, slices.Compact(names)}, nil
}

// Object is what all the objects have.
type Object struct {
	Metadata struct {
		Name            string            `json:"name"`
		Namespace       string            `json:"namespace"`
		UID             string            `json:"uid"`
		ResourceVersion string            `json:"resourceVersion"`
		Labels          map[string]string `json:"labels"`
		Annotations     map[string]string `json:"annotations"`
		OwnerReferences []struct {
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			Controller bool   `json:"controller"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
}

// Key identifies an object among those of its kind.
func (o Object) Key() string { return o.Metadata.Namespace + "/" + o.Metadata.Name }

// Resource is a kind of objects, and which ones to read.
type Resource struct {
	// Path is the one of the API of this kind, such as /api/v1 or /apis/discovery.k8s.io/v1.
	Path string
	// Name is the plural name, such as pods.
	Name string
	// Labels and Fields select the objects, in the syntax of kubectl.
	Labels, Fields string
}

// Watcher follows the objects of a namespace. After a failure, it keeps those that it knows.
type Watcher[T interface{ Key() string }] struct {
	client    *Client
	resource  Resource
	namespace string
	changed   func()
	log       *slog.Logger

	// version is only used by Load, then by Run.
	version string

	mu      sync.Mutex
	objects map[string]T
	known   bool
	failure error
	// failures counts the requests that failed.
	failures uint64
}

// NewWatcher returns a watcher that does nothing yet. It calls changed after each change, and when it
// fails or works again. This function must return at once, and may use the watcher.
func NewWatcher[T interface{ Key() string }](client *Client, resource Resource, namespace string, changed func(), log *slog.Logger) *Watcher[T] {
	return &Watcher[T]{client: client, resource: resource, namespace: namespace, changed: changed, log: log.With("resource", resource.Name, "namespace", namespace)}
}

// Objects returns the objects known now, by key. It returns false before the first answer. The error is
// the last failure, if it does not work now.
func (w *Watcher[T]) Objects() (map[string]T, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.objects), w.known, w.failure
}

// Failures counts the requests that failed.
func (w *Watcher[T]) Failures() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failures
}

// Load reads all the objects, once.
func (w *Watcher[T]) Load(ctx context.Context) error {
	err := w.list(ctx)
	if ctx.Err() == nil || err != nil {
		w.record(err)
	}
	return err
}

// Run follows the objects until the context is done.
func (w *Watcher[T]) Run(ctx context.Context) {
	wait := minRetry
	for ctx.Err() == nil {
		var err error
		started := time.Now()
		if w.version == "" {
			err = w.list(ctx)
		} else {
			err = w.watch(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		w.record(err)
		if err == nil {
			wait = minRetry
			// An API that ends each request at once must not be asked without a pause.
			if w.version != "" && time.Since(started) < minRetry {
				pause(ctx, minRetry/4)
			}
			continue
		}
		w.version = "" // What changed meanwhile may be lost: read everything again.
		pause(ctx, wait/2+rand.N(wait/2+1))
		wait = min(2*wait, maxRetry)
	}
}

func pause(ctx context.Context, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (w *Watcher[T]) record(err error) {
	w.mu.Lock()
	before := w.failure
	if w.failure = err; err != nil {
		w.failures++
	}
	w.mu.Unlock()
	if (before == nil) == (err == nil) && (err == nil || before.Error() == err.Error()) {
		return
	}
	if err != nil {
		w.log.Error("the API of Kubernetes cannot be read, what is known is kept", "error", err)
	} else {
		w.log.Info("the API of Kubernetes can be read again")
	}
	w.changed()
}

// path returns the address of the objects.
func (w *Watcher[T]) path() string {
	if w.namespace == "" {
		return w.resource.Path + "/" + w.resource.Name
	}
	return w.resource.Path + "/namespaces/" + url.PathEscape(w.namespace) + "/" + w.resource.Name
}

func (w *Watcher[T]) query() url.Values {
	q := url.Values{}
	if w.resource.Labels != "" {
		q.Set("labelSelector", w.resource.Labels)
	}
	if w.resource.Fields != "" {
		q.Set("fieldSelector", w.resource.Fields)
	}
	return q
}

func (w *Watcher[T]) list(ctx context.Context) error {
	objects := map[string]T{}
	q := w.query()
	q.Set("limit", strconv.Itoa(pageSize))
	for {
		response, err := w.client.http.Do(ctx, httpclient.Request{Method: http.MethodGet, Path: w.path(), Query: q, MaxResponse: maxResponse})
		if err != nil {
			return err
		}
		if response.StatusCode != http.StatusOK {
			return w.refused(response)
		}
		var page struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
				Continue        string `json:"continue"`
			} `json:"metadata"`
			// Items is never null in an answer of Kubernetes.
			Items *[]T `json:"items"`
		}
		if err := json.Unmarshal(response.Body, &page); err != nil {
			return fmt.Errorf("invalid answer: %w", err)
		}
		if page.Items == nil || page.Metadata.ResourceVersion == "" {
			return errors.New("invalid answer: it is not a list of Kubernetes, check api_server")
		}
		for _, one := range *page.Items {
			objects[one.Key()] = one
		}
		if page.Metadata.Continue == "" {
			w.version = page.Metadata.ResourceVersion
			break
		}
		q.Set("continue", page.Metadata.Continue)
	}
	w.mu.Lock()
	w.objects, w.known = objects, true
	w.mu.Unlock()
	w.changed()
	return nil
}

// refused explains an answer that is an error.
func (w *Watcher[T]) refused(response *httpclient.Response) error {
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return errors.New("the API of Kubernetes refuses the token")
	case http.StatusForbidden:
		where := "in the namespace " + w.namespace
		if w.namespace == "" {
			where = "in all the namespaces"
		}
		return fmt.Errorf("the rights list and watch are missing for %s %s", w.resource.Name, where)
	case http.StatusNotFound:
		return fmt.Errorf("the API of Kubernetes has no %s", w.resource.Name)
	}
	var status struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(response.Body, &status) == nil && status.Message != "" {
		return fmt.Errorf("HTTP status %s: %s", response.Status, status.Message)
	}
	return response.Error()
}

// watch receives the changes for some time.
func (w *Watcher[T]) watch(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, watchTime+minRetry*10)
	defer cancel()
	q := w.query()
	q.Set("watch", "1")
	q.Set("resourceVersion", w.version)
	q.Set("allowWatchBookmarks", "true")
	q.Set("timeoutSeconds", strconv.Itoa(int((watchTime - rand.N(watchTime/4)).Seconds())))
	body, response, err := w.client.http.Stream(ctx, httpclient.Request{Method: http.MethodGet, Path: w.path(), Query: q, MaxResponse: maxError})
	if err != nil {
		return err
	}
	if body == nil {
		if response.StatusCode == http.StatusGone {
			w.version = "" // Too old, which is not a failure.
			return nil
		}
		return w.refused(response)
	}
	defer func() { _ = body.Close() }()
	w.record(nil) // It works, and the end may be far.
	decoder := json.NewDecoder(body)
	for {
		var event struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := decoder.Decode(&event); err != nil {
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("invalid change: %w", err)
			}
			return nil // The end, or a connection that is cut: go on from the last version.
		}
		if event.Type == "ERROR" {
			var status struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(event.Object, &status)
			w.version = ""
			if status.Code == http.StatusGone {
				return nil
			}
			return fmt.Errorf("the API of Kubernetes stopped the changes: %s", status.Message)
		}
		var about Object
		if err := json.Unmarshal(event.Object, &about); err != nil {
			return fmt.Errorf("invalid change: %w", err)
		}
		if about.Metadata.ResourceVersion != "" {
			w.version = about.Metadata.ResourceVersion
		}
		switch event.Type {
		case "ADDED", "MODIFIED":
			var one T
			if err := json.Unmarshal(event.Object, &one); err != nil {
				return fmt.Errorf("invalid change: %w", err)
			}
			w.mu.Lock()
			w.objects[one.Key()] = one
			w.mu.Unlock()
		case "DELETED":
			w.mu.Lock()
			delete(w.objects, about.Key())
			w.mu.Unlock()
		default: // Such as BOOKMARK, which only gives the version.
			continue
		}
		w.changed()
	}
}
