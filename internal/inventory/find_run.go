package inventory

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
)

// running has what a data source knows, or why it is not known.
type running struct {
	containers []container
	err        error
}

// containers asks a data source what runs, once for all the services that need it. An error also counts for
// all of them: they do not wait one after the other.
func (c *clients) containers(ctx context.Context, name string, interval time.Duration) ([]container, error) {
	one, _ := c.known.get(name, func() (running, error) {
		all, err := readContainers(ctx, c.datasources[name], interval)
		return running{all, err}, ctx.Err()
	})
	return one.containers, one.err
}

func readContainers(ctx context.Context, client *datasource.Client, interval time.Duration) ([]container, error) {
	var all []container
	// A pod that has ended keeps its old version. The place is a namespace, as the name of a pod changes at each
	// update. The containers of Kubernetes are also in container_last_seen, with a pod.
	for expr, where := range map[string]string{
		`group by (image_spec, image, namespace) (kube_pod_container_info and on (namespace, pod) kube_pod_status_phase{phase="Running"} == 1)`: "namespace",
		`group by (image, instance) (container_last_seen{pod="",image!=""})`:                                                                    "instance",
	} {
		result, err := client.Query(ctx, datasource.Query{Expr: expr, Time: time.Now(), Interval: interval})
		switch {
		case err != nil:
			return nil, err
		case result.Partial:
			return nil, errors.New("the answer of the data source is partial")
		}
		for _, sample := range result.Samples {
			// A former kube-state-metrics only has image, which may be another name of the same one.
			all = append(all, container{cmp.Or(sample.Labels["image_spec"], sample.Labels["image"]), sample.Labels[where]})
		}
	}
	if len(all) == 0 { // It would look as if everything was followed.
		return nil, errors.New("the data source knows no container: it needs kube_pod_container_info and kube_pod_status_phase of kube-state-metrics, or container_last_seen of cAdvisor")
	}
	return all, nil
}

// FoundStatus tells how many services are not followed.
type FoundStatus struct {
	Check
	// Count is nil until the metrics are read.
	Count *int `json:"count,omitempty"`
}

// foundStatus returns nil if nobody looks for services. The lock must be held.
func (i *inventory) foundStatus() *FoundStatus {
	if i.config == nil || i.config.Find == nil {
		return nil
	}
	status := &FoundStatus{Check: i.findRead}
	if !i.findRead.ReadAt.IsZero() {
		n := len(i.finding.Services)
		status.Count = &n
	}
	return status
}

func (i *inventory) serveFound(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	finding, exists := i.finding, i.foundStatus() != nil
	finding.Check = i.findRead
	i.mu.Unlock()
	if !exists {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"the configuration does not look for services: it has no find"}`))
		return
	}
	content, err := json.Marshal(finding)
	if err != nil {
		http.Error(w, "the answer cannot be written", http.StatusInternalServerError)
		return
	}
	send(w, r, content, "")
}

// Exit codes of the command find.
const (
	allFollowed = iota
	notFollowed
	cannotFind
)

// findCommand writes the lines to add to a configuration. It starts nothing and changes nothing.
func findCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("find", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "")
	err := flags.Parse(args)
	if err != nil || *path == "" && flags.NArg() == 0 {
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
		}
		_, _ = fmt.Fprintln(stderr, usage)
		return cannotFind
	}
	finding, c, err := findNow(ctx, *path, flags.Args())
	if err == nil {
		err = writeFinding(stdout, finding, c)
	}
	switch {
	case err != nil:
		_, _ = fmt.Fprintln(stderr, err)
		return cannotFind
	case len(finding.Services) > 0 || len(finding.Unnamed) > 0:
		return notFollowed
	}
	return allFollowed
}

func findNow(ctx context.Context, path string, files []string) (Finding, *Config, error) {
	c := &Config{Find: &Find{}}
	if path != "" {
		var err error
		if c, err = Load(path); err != nil {
			return Finding{}, nil, err
		}
	}
	var containers []container
	if len(files) == 0 {
		if c.Find == nil {
			return Finding{}, nil, fmt.Errorf("%s: without find, which tells the data source, give the output of docker or kubectl: docker ps --format json | ba-inventory find --config %s -", path, path)
		}
		clients, err := c.clients(slog.New(slog.DiscardHandler))
		if err != nil {
			return Finding{}, nil, err
		}
		if containers, err = clients.containers(ctx, c.Find.Datasource, c.Refresh); err != nil {
			return Finding{}, nil, err
		}
	}
	for _, name := range files {
		more, err := readFile(name)
		if err != nil {
			return Finding{}, nil, fmt.Errorf("%s: %w", name, err)
		}
		containers = append(containers, more...)
	}
	if c.Find == nil {
		c.Find = &Find{}
	}
	return look(containers, c.Services, c.Find.Ignore), c, nil
}

func writeFinding(w io.Writer, f Finding, c *Config) error {
	b := bufio.NewWriter(w)
	if len(f.Services) > 0 {
		_, _ = fmt.Fprintf(b, "# Found and not followed: %d. Read these lines before you use them.\n", len(f.Services))
	} else {
		_, _ = fmt.Fprintf(b, "# Everything that was found is followed.\n")
	}
	_, _ = fmt.Fprintf(b, "# Already followed: %d. Ignored: %d.\n", f.Followed, f.Ignored)
	if len(f.Unnamed) > 0 {
		_, _ = fmt.Fprintf(b, "# The image has no name, only an identifier, in: %s. For Docker, docker inspect tells it.\n", listed(f.Unnamed))
	}
	if len(f.Services) == 0 {
		return b.Flush()
	}
	_, _ = fmt.Fprintln(b, "# The versions are the tags of the images, in the metrics of kube-state-metrics for Kubernetes and of cAdvisor for Docker.")
	if len(c.Datasources) == 0 {
		_, _ = fmt.Fprint(b, "datasources: # write the address of the one that has these metrics\n  - { name: main, type: prometheus, url: \"http://localhost:9090\" } # or victoriametrics\n")
	}
	_, _ = fmt.Fprintln(b, "services:")
	for _, one := range f.Services {
		lines := one.Lines
		if len(c.Datasources) > 1 {
			lines = strings.Replace(lines, "version: { image:", "version: { datasource: "+text(c.source())+", image:", 1)
		}
		_, _ = b.WriteString(lines)
	}
	return b.Flush()
}

// source is the data source of the lines, if there are several.
func (c *Config) source() string {
	if c.Find.Datasource != "" {
		return c.Find.Datasource
	}
	return c.Datasources[0].Name
}

var errNotContainers = errors.New("this is not the output of docker ps --format json, docker inspect or kubectl get pods --all-namespaces -o json")

// readFile reads the output of docker, podman or kubectl. Of all that it has, only the images, the names and
// the states are kept: the rest may have secrets.
func readFile(name string) ([]container, error) {
	input := io.Reader(os.Stdin)
	if name != "-" {
		file, err := os.Open(name)
		if err != nil {
			return nil, errors.New("the file cannot be opened")
		}
		defer func() { _ = file.Close() }()
		input = file
	}
	var all []container
	decoder, values := json.NewDecoder(bufio.NewReader(input)), 0
	for ; ; values++ { // Docker writes one for each container.
		var value json.RawMessage
		if err := decoder.Decode(&value); err == io.EOF {
			break
		} else if err != nil {
			return nil, errNotContainers
		}
		some, err := containersOf(value)
		if err != nil {
			return nil, err
		}
		all = append(all, some...)
	}
	if len(all) == 0 {
		return nil, errors.New("no container runs there")
	}
	return all, nil
}

func containersOf(value json.RawMessage) ([]container, error) {
	if value = bytes.TrimSpace(value); value[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(value, &items) != nil {
			return nil, errNotContainers
		}
		return each(items)
	}
	var kind struct {
		Kind  string
		Items []json.RawMessage
	}
	if json.Unmarshal(value, &kind) != nil {
		return nil, errNotContainers
	}
	switch kind.Kind {
	case "List", "PodList":
		return each(kind.Items)
	case "Pod":
		return ofPod(value)
	case "":
		return ofDocker(value)
	}
	return nil, errNotContainers
}

func each(items []json.RawMessage) (all []container, err error) {
	for _, item := range items {
		some, err := containersOf(item)
		if err != nil {
			return nil, err
		}
		all = append(all, some...)
	}
	return all, nil
}

func ofPod(value json.RawMessage) (all []container, err error) {
	var pod struct {
		Metadata struct{ Namespace string }
		Spec     struct {
			Containers []struct{ Image string }
		}
		Status struct{ Phase string }
	}
	if json.Unmarshal(value, &pod) != nil {
		return nil, errNotContainers
	}
	if pod.Status.Phase != "Running" {
		return nil, nil
	}
	for _, one := range pod.Spec.Containers {
		all = append(all, container{one.Image, pod.Metadata.Namespace})
	}
	return all, nil
}

// ofDocker reads a container of docker ps, docker compose ps, podman ps or docker inspect.
func ofDocker(value json.RawMessage) ([]container, error) {
	var one struct {
		Image  string
		Name   string
		Names  any // A text for Docker, a list for Podman.
		State  any // A text, or an object for docker inspect.
		Config struct{ Image string }
	}
	if json.Unmarshal(value, &one) != nil || one.Image == "" {
		return nil, errNotContainers
	}
	c := container{one.Image, strings.TrimPrefix(one.Name, "/")}
	switch names := one.Names.(type) {
	case string:
		c.where = names
	case []any:
		if len(names) > 0 {
			c.where = fmt.Sprint(names[0])
		}
	}
	state, _ := one.State.(string)
	if inspected, ok := one.State.(map[string]any); ok {
		state, _ = inspected["Status"].(string)
		c.image = one.Config.Image // The other one is an identifier.
	}
	if state != "" && state != "running" {
		return nil, nil
	}
	return []container{c}, nil
}
