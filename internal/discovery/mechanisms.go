package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/files"
	"github.com/bealerted/bealerted/internal/httpclient"
)

const (
	maxResponse = 64 << 20
	// consulRequests limits the simultaneous requests to a Consul agent.
	consulRequests = 8
)

func (c Files) find(context.Context) ([]labels, error) {
	var list []labels
	for _, pattern := range c.Patterns {
		paths, err := files.Match(pattern)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			if len(bytes.TrimSpace(data)) == 0 && strings.EqualFold(filepath.Ext(path), ".json") {
				// It is not valid JSON, and is likely being written: it does not mean that
				// there are no servers.
				return nil, fmt.Errorf("%s is empty", path)
			}
			var groups []Group
			// JSON is also YAML.
			if err := yaml.Unmarshal(data, &groups); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if groups == nil && strings.EqualFold(filepath.Ext(path), ".json") {
				return nil, fmt.Errorf("%s: expected an array of target groups", path)
			}
			list = append(list, expand(groups, labels{"__meta_filepath": path})...)
		}
	}
	return list, nil
}

func (c HTTP) find(ctx context.Context, client *httpclient.Client) ([]labels, error) {
	var groups []Group
	err := get(ctx, client, httpclient.Request{
		Headers: []document.Header{{Name: "X-Prometheus-Refresh-Interval-Seconds", Value: strconv.FormatFloat(c.Refresh.Seconds(), 'f', -1, 64)}},
	}, &groups)
	if err != nil {
		return nil, err
	}
	if groups == nil {
		return nil, errors.New("invalid response: expected an array of target groups")
	}
	// The address of the service may hold a secret, but relabeling does not show it.
	return expand(groups, labels{"__meta_url": c.URL.String()}), nil
}

// get decodes the answer of a server, in JSON.
func get(ctx context.Context, client *httpclient.Client, request httpclient.Request, target any) error {
	request.Method, request.MaxResponse = http.MethodGet, maxResponse
	response, err := client.Do(ctx, request)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return response.Error()
	}
	if err := json.Unmarshal(response.Body, target); err != nil {
		return fmt.Errorf("invalid response: %w", err)
	}
	return nil
}

func (c DNS) find(ctx context.Context, name string) ([]labels, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	resolver := c.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	var (
		list []labels
		err  error
	)
	if c.Type == "SRV" {
		var records []*net.SRV
		_, records, err = resolver.LookupSRV(ctx, "", "", name)
		for _, r := range records {
			port := strconv.Itoa(int(r.Port))
			list = append(list, labels{
				addressLabel:                   net.JoinHostPort(strings.TrimRight(r.Target, "."), port),
				"__meta_dns_name":              name,
				"__meta_dns_srv_record_target": r.Target,
				"__meta_dns_srv_record_port":   port,
			})
		}
	} else {
		network := "ip4"
		if c.Type == "AAAA" {
			network = "ip6"
		}
		var addresses []net.IP
		addresses, err = resolver.LookupIP(ctx, network, name)
		for _, a := range addresses {
			list = append(list, labels{addressLabel: net.JoinHostPort(a.String(), strconv.Itoa(c.Port)), "__meta_dns_name": name})
		}
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) && dnsError.IsNotFound {
		return nil, nil // The DNS answered that there is none, which is not a failure.
	}
	if err != nil {
		return nil, err
	}
	return list, nil
}

func (c Consul) find(ctx context.Context, client *httpclient.Client) ([]labels, error) {
	names := c.Services
	if len(c.Services) == 0 || len(c.Tags) > 0 || c.Filter != "" {
		var catalog map[string][]string
		if err := get(ctx, client, httpclient.Request{Path: "/v1/catalog/services", Query: c.query(c.Filter)}, &catalog); err != nil {
			return nil, err
		}
		names = nil
		for name, tags := range catalog {
			wanted := len(c.Services) == 0 || slices.Contains(c.Services, name)
			if wanted && !slices.ContainsFunc(c.Tags, func(tag string) bool { return !slices.Contains(tags, tag) }) {
				names = append(names, name)
			}
		}
	}
	lists, errs := make([][]labels, len(names)), make([]error, len(names))
	slots := make(chan struct{}, consulRequests)
	var wg sync.WaitGroup
	for i, name := range names {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			lists[i], errs[i] = c.instances(ctx, client, name)
		})
	}
	wg.Wait()
	// Without a part of the services, the list would be wrong.
	return slices.Concat(lists...), errors.Join(errs...)
}

// query returns the parameters of a request.
func (c Consul) query(filter string) url.Values {
	q := url.Values{}
	for name, value := range map[string]string{"dc": c.Datacenter, "ns": c.Namespace, "partition": c.Partition, "filter": filter} {
		if value != "" {
			q.Set(name, value)
		}
	}
	if c.AllowStale {
		q.Set("stale", "")
	}
	for _, name := range slices.Sorted(maps.Keys(c.NodeMeta)) {
		q.Add("node-meta", name+":"+c.NodeMeta[name])
	}
	return q
}

type consulInstance struct {
	Node struct {
		Node, Address, Datacenter string
		Meta, TaggedAddresses     map[string]string
	}
	Service struct {
		ID, Address, Namespace, Partition string
		Port                              int
		Tags                              []string
		Meta                              map[string]string
	}
	Checks []struct{ CheckID, Status string }
}

func (c Consul) instances(ctx context.Context, client *httpclient.Client, name string) ([]labels, error) {
	query := c.query(c.HealthFilter)
	query["tag"] = c.Tags
	var instances []consulInstance
	if err := get(ctx, client, httpclient.Request{Path: "/v1/health/service/" + url.PathEscape(name), Query: query}, &instances); err != nil {
		return nil, fmt.Errorf("service %q: %w", name, err)
	}
	list := make([]labels, len(instances))
	for i, instance := range instances {
		node, service := instance.Node, instance.Service
		host, port := service.Address, strconv.Itoa(service.Port)
		if host == "" {
			host = node.Address
		}
		set := labels{addressLabel: net.JoinHostPort(host, port)}
		for name, value := range (labels{
			"address": node.Address, "node": node.Node, "dc": node.Datacenter, "namespace": service.Namespace, "partition": service.Partition,
			"service": name, "service_address": service.Address, "service_port": port, "service_id": service.ID,
			"health": instance.health(),
			// With a separator on each side, an expression does not depend on the position.
			"tags": c.TagSeparator + strings.Join(service.Tags, c.TagSeparator) + c.TagSeparator,
		}) {
			set["__meta_consul_"+name] = value
		}
		for prefix, values := range map[string]labels{"metadata_": node.Meta, "service_metadata_": service.Meta, "tagged_address_": node.TaggedAddresses} {
			for name, value := range values {
				set["__meta_consul_"+prefix+notInLabel.ReplaceAllString(name, "_")] = value
			}
		}
		list[i] = set
	}
	return list, nil
}

var notInLabel = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// health returns the worst state of the checks, as Consul does.
func (i consulInstance) health() string {
	worst := 0
	states := []string{"passing", "warning", "critical", "maintenance"}
	for _, check := range i.Checks {
		state := slices.Index(states, check.Status)
		if check.CheckID == "_node_maintenance" || strings.HasPrefix(check.CheckID, "_service_maintenance:") {
			state = 3
		}
		worst = max(worst, state)
	}
	return states[worst]
}
