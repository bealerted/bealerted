package discovery

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/prometheus/util/strutil"

	"github.com/bealerted/bealerted/internal/kubernetes"
)

// Role is the kind of objects of Kubernetes that gives the servers.
type Role string

// The roles, with the names of Prometheus.
const (
	RoleEndpointSlice Role = "endpointslice"
	RoleEndpoints     Role = "endpoints"
	RoleService       Role = "service"
	RolePod           Role = "pod"
)

// Reads returns the kinds of objects that a role needs, its own first. Selectors are allowed for
// these ones.
func (r Role) Reads() []Role {
	switch r {
	case RoleEndpointSlice, RoleEndpoints:
		return []Role{r, RoleService, RolePod}
	case RoleService, RolePod:
		return []Role{r}
	}
	return nil
}

// Kubernetes follows the objects of a Kubernetes API.
type Kubernetes struct {
	kubernetes.Config
	Role      Role
	Selectors map[Role]Selector
}

// Selector chooses objects, in the syntax of kubectl.
type Selector struct{ Labels, Fields string }

func (c *Kubernetes) resource(role Role) kubernetes.Resource {
	r := kubernetes.Resource{Path: "/api/v1", Labels: c.Selectors[role].Labels, Fields: c.Selectors[role].Fields}
	switch role {
	case RoleEndpointSlice:
		r.Path, r.Name = "/apis/discovery.k8s.io/v1", "endpointslices"
	case RoleEndpoints:
		r.Name = "endpoints"
	case RoleService:
		r.Name = "services"
	case RolePod:
		r.Name = "pods"
	}
	return r
}

// providers returns one provider for each namespace: the failure of one must not hide the others.
func (c *Kubernetes) providers(log *slog.Logger) ([]*provider, error) {
	client, err := kubernetes.New(c.Config)
	if err != nil {
		return nil, err
	}
	var list []*provider
	for _, namespace := range client.Namespaces {
		name := "kubernetes_sd_configs"
		if namespace != "" {
			name += " " + namespace
		}
		list = append(list, c.provider(client, name, namespace, log))
	}
	return list, nil
}

func (c *Kubernetes) provider(client *kubernetes.Client, name, namespace string, log *slog.Logger) *provider {
	// The logs of the discovery say what fails.
	silent := slog.New(slog.DiscardHandler)
	var (
		mu      sync.Mutex
		changed = func() {}
		signal  = func() {
			mu.Lock()
			defer mu.Unlock()
			changed()
		}
	)
	set := objects{log: log}
	var runs []func(context.Context)
	reads := c.Role.Reads()
	if slices.Contains(reads, RoleEndpointSlice) {
		set.slices = kubernetes.NewWatcher[endpointSlice](client, c.resource(RoleEndpointSlice), namespace, signal, silent)
		runs = append(runs, set.slices.Run)
	}
	if slices.Contains(reads, RoleEndpoints) {
		set.endpoints = kubernetes.NewWatcher[endpoints](client, c.resource(RoleEndpoints), namespace, signal, silent)
		runs = append(runs, set.endpoints.Run)
	}
	if slices.Contains(reads, RoleService) {
		set.services = kubernetes.NewWatcher[service](client, c.resource(RoleService), namespace, signal, silent)
		runs = append(runs, set.services.Run)
	}
	if slices.Contains(reads, RolePod) {
		set.pods = kubernetes.NewWatcher[pod](client, c.resource(RolePod), namespace, signal, silent)
		runs = append(runs, set.pods.Run)
	}
	return &provider{
		name: name,
		find: func(context.Context) ([]labels, error) { return set.find(c.Role) },
		follow: func(ctx context.Context, wake func()) {
			mu.Lock()
			changed = wake
			mu.Unlock()
			var wg sync.WaitGroup
			for _, run := range runs {
				wg.Go(func() { run(ctx) })
			}
			wg.Wait()
		},
	}
}

// objects has the watchers that a role needs.
type objects struct {
	log       *slog.Logger
	slices    *kubernetes.Watcher[endpointSlice]
	endpoints *kubernetes.Watcher[endpoints]
	services  *kubernetes.Watcher[service]
	pods      *kubernetes.Watcher[pod]
}

// known returns the objects of a watcher, or nothing if the role does not need it.
func known[T interface{ Key() string }](w *kubernetes.Watcher[T]) (map[string]T, error) {
	if w == nil {
		return nil, nil
	}
	list, ok, err := w.Objects()
	if err == nil && !ok {
		err = errWaiting
	}
	return list, err
}

// find returns the servers, with the labels that Prometheus gives.
func (o *objects) find(role Role) ([]labels, error) {
	// The four are read before the failures are looked at: a failure is worth more than a wait.
	sliceList, err1 := known(o.slices)
	endpointsList, err2 := known(o.endpoints)
	services, err3 := known(o.services)
	pods, err4 := known(o.pods)
	var waiting error
	for _, err := range []error{err1, err2, err3, err4} {
		if err == errWaiting { //nolint:errorlint // It is this very error.
			waiting = err
		} else if err != nil {
			return nil, err
		}
	}
	if waiting != nil {
		return nil, waiting
	}
	var list []labels
	switch role {
	case RoleEndpointSlice:
		for _, one := range sliceList {
			list = append(list, one.targets(services, pods)...)
		}
	case RoleEndpoints:
		for _, one := range endpointsList {
			list = append(list, one.targets(services, pods)...)
		}
	case RoleService:
		for _, one := range services {
			list = append(list, one.targets()...)
		}
	case RolePod:
		for _, one := range pods {
			list = append(list, one.targets()...)
		}
	}
	return list, nil
}

const (
	kube           = "__meta_kubernetes_"
	namespaceLabel = kube + "namespace"
	serviceName    = "kubernetes.io/service-name"
)

// describe gives the labels of the name, the labels and the annotations of an object.
func describe(o kubernetes.Object, role Role) labels {
	prefix := kube + string(role)
	set := labels{prefix + "_name": o.Metadata.Name}
	for name, value := range o.Metadata.Labels {
		name = strutil.SanitizeLabelName(name)
		set[prefix+"_label_"+name], set[prefix+"_labelpresent_"+name] = value, "true"
	}
	for name, value := range o.Metadata.Annotations {
		name = strutil.SanitizeLabelName(name)
		set[prefix+"_annotation_"+name], set[prefix+"_annotationpresent_"+name] = value, "true"
	}
	return set
}

// merge adds the labels to all the targets, which keep their own.
func merge(targets []labels, common labels) []labels {
	for i, own := range targets {
		targets[i] = maps.Clone(common)
		maps.Copy(targets[i], own)
	}
	return targets
}

type reference struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// find returns the pod, or nil if it is another object or if it is not known.
func (r *reference) find(pods map[string]pod) *pod {
	if r == nil || r.Kind != "Pod" {
		return nil
	}
	if found, ok := pods[r.Namespace+"/"+r.Name]; ok {
		return &found
	}
	return nil
}

type service struct {
	kubernetes.Object
	Spec struct {
		Type           string `json:"type"`
		ClusterIP      string `json:"clusterIP"`
		LoadBalancerIP string `json:"loadBalancerIP"`
		ExternalName   string `json:"externalName"`
		Ports          []struct {
			Name     string `json:"name"`
			Port     int    `json:"port"`
			Protocol string `json:"protocol"`
		} `json:"ports"`
		IPFamilies     []string `json:"ipFamilies"`
		IPFamilyPolicy string   `json:"ipFamilyPolicy"`
	} `json:"spec"`
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP string `json:"ip"`
			} `json:"ingress"`
		} `json:"loadBalancer"`
	} `json:"status"`
}

func (s service) labels() labels {
	set := describe(s.Object, RoleService)
	set[namespaceLabel] = s.Metadata.Namespace
	return set
}

func (s service) targets() []labels {
	var list []labels
	for _, port := range s.Spec.Ports {
		number := strconv.Itoa(port.Port)
		set := labels{
			addressLabel:                   net.JoinHostPort(s.Metadata.Name+"."+s.Metadata.Namespace+".svc", number),
			kube + "service_port_name":     port.Name,
			kube + "service_port_number":   number,
			kube + "service_port_protocol": port.Protocol,
			kube + "service_type":          s.Spec.Type,
		}
		if s.Spec.Type == "ExternalName" {
			set[kube+"service_external_name"] = s.Spec.ExternalName
		} else {
			set[kube+"service_cluster_ip"] = s.Spec.ClusterIP
		}
		if s.Spec.Type == "LoadBalancer" {
			set[kube+"service_loadbalancer_ip"] = s.Spec.LoadBalancerIP
			var addresses []string
			for _, one := range s.Status.LoadBalancer.Ingress {
				if one.IP != "" {
					addresses = append(addresses, one.IP)
				}
			}
			if len(addresses) > 0 {
				set[kube+"service_loadbalancer_ips"] = "," + strings.Join(addresses, ",") + ","
			}
		}
		list = append(list, set)
	}
	return merge(list, s.labels())
}

type containerPort struct {
	Name     string `json:"name"`
	Number   int    `json:"containerPort"`
	Protocol string `json:"protocol"`
}

type container struct {
	Name  string          `json:"name"`
	Image string          `json:"image"`
	Ports []containerPort `json:"ports"`

	init bool
}

type containerStatus struct {
	Name        string `json:"name"`
	ContainerID string `json:"containerID"`
}

type pod struct {
	kubernetes.Object
	Spec struct {
		NodeName       string      `json:"nodeName"`
		Containers     []container `json:"containers"`
		InitContainers []container `json:"initContainers"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		PodIP      string `json:"podIP"`
		HostIP     string `json:"hostIP"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		Containers     []containerStatus `json:"containerStatuses"`
		InitContainers []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

// containers returns all of them, those of the start at the end.
func (p *pod) containers() []container {
	list := slices.Clone(p.Spec.Containers)
	for _, one := range p.Spec.InitContainers {
		one.init = true
		list = append(list, one)
	}
	return list
}

// labels returns those of the pod, without its namespace.
func (p *pod) labels() labels {
	set := describe(p.Object, RolePod)
	ready := "unknown"
	for _, one := range p.Status.Conditions {
		if one.Type == "Ready" {
			ready = strings.ToLower(one.Status)
		}
	}
	maps.Copy(set, labels{
		kube + "pod_ip": p.Status.PodIP, kube + "pod_ready": ready, kube + "pod_phase": p.Status.Phase,
		kube + "pod_node_name": p.Spec.NodeName, kube + "pod_host_ip": p.Status.HostIP, kube + "pod_uid": p.Metadata.UID,
	})
	for _, owner := range p.Metadata.OwnerReferences {
		if owner.Controller {
			set[kube+"pod_controller_kind"], set[kube+"pod_controller_name"] = owner.Kind, owner.Name
			break
		}
	}
	return set
}

// labels returns those of a port of the container.
func (c *container) labels(port containerPort) labels {
	return labels{
		kube + "pod_container_name": c.Name, kube + "pod_container_image": c.Image, kube + "pod_container_init": strconv.FormatBool(c.init),
		kube + "pod_container_port_name": port.Name, kube + "pod_container_port_number": strconv.Itoa(port.Number), kube + "pod_container_port_protocol": port.Protocol,
	}
}

func (p *pod) id(c container) string {
	list := p.Status.Containers
	if c.init {
		list = p.Status.InitContainers
	}
	for _, one := range list {
		if one.Name == c.Name {
			return one.ContainerID
		}
	}
	return ""
}

func (p pod) targets() []labels {
	if p.Status.PodIP == "" {
		return nil // It starts, or it was evicted.
	}
	var list []labels
	for _, c := range p.containers() {
		id := p.id(c)
		if len(c.Ports) == 0 { // Relabeling can add a port.
			list = append(list, labels{
				addressLabel: p.Status.PodIP, kube + "pod_container_name": c.Name, kube + "pod_container_id": id,
				kube + "pod_container_image": c.Image, kube + "pod_container_init": strconv.FormatBool(c.init),
			})
		}
		for _, port := range c.Ports {
			set := c.labels(port)
			set[addressLabel], set[kube+"pod_container_id"] = net.JoinHostPort(p.Status.PodIP, strconv.Itoa(port.Number)), id
			list = append(list, set)
		}
	}
	common := p.labels()
	common[namespaceLabel] = p.Metadata.Namespace
	return merge(list, common)
}

// seenPods has the pods behind a service, with the ports that the service uses.
type seenPods map[string]*seenPod

type seenPod struct {
	pod   *pod
	ports []int
}

// add gives to a server the labels of its pod, and those of the container that has this port. The
// protocol is the one of the container if it is empty.
func (s seenPods) add(target labels, p *pod, port int, protocol string) {
	seen := s[p.Key()]
	if seen == nil {
		seen = &seenPod{pod: p}
		s[p.Key()] = seen
	}
	maps.Copy(target, p.labels())
	if port == 0 {
		return
	}
	seen.ports = append(seen.ports, port)
	for _, c := range p.containers() {
		i := slices.IndexFunc(c.Ports, func(one containerPort) bool { return one.Number == port })
		if i < 0 {
			continue
		}
		maps.Copy(target, c.labels(c.Ports[i]))
		if protocol != "" {
			target[kube+"pod_container_port_protocol"] = protocol
		}
	}
}

// others returns the ports of the containers that the service does not use, which Prometheus gives too.
func (s seenPods) others() []labels {
	var list []labels
	for _, seen := range s {
		if seen.pod.Status.PodIP == "" {
			continue
		}
		for _, c := range seen.pod.containers() {
			for _, port := range c.Ports {
				if slices.Contains(seen.ports, port.Number) {
					continue
				}
				set := c.labels(port)
				set[addressLabel] = net.JoinHostPort(seen.pod.Status.PodIP, strconv.Itoa(port.Number))
				maps.Copy(set, seen.pod.labels())
				list = append(list, set)
			}
		}
	}
	return list
}

type endpointSlice struct {
	kubernetes.Object
	AddressType string `json:"addressType"`
	Endpoints   []struct {
		Addresses  []string `json:"addresses"`
		Conditions struct {
			Ready       *bool `json:"ready"`
			Serving     *bool `json:"serving"`
			Terminating *bool `json:"terminating"`
		} `json:"conditions"`
		Hostname  string            `json:"hostname"`
		TargetRef *reference        `json:"targetRef"`
		Topology  map[string]string `json:"deprecatedTopology"`
		NodeName  string            `json:"nodeName"`
		Zone      string            `json:"zone"`
	} `json:"endpoints"`
	Ports []struct {
		Name        string `json:"name"`
		Protocol    string `json:"protocol"`
		Port        int    `json:"port"`
		AppProtocol string `json:"appProtocol"`
	} `json:"ports"`
}

func (e endpointSlice) targets(services map[string]service, pods map[string]pod) []labels {
	common := describe(e.Object, RoleEndpointSlice)
	common[namespaceLabel], common[kube+"endpointslice_address_type"] = e.Metadata.Namespace, e.AddressType
	if s, ok := services[e.Metadata.Namespace+"/"+e.Metadata.Labels[serviceName]]; ok {
		maps.Copy(common, s.labels())
		// With two IP families, the second one has the same servers again.
		double := s.Spec.IPFamilyPolicy == "PreferDualStack" || s.Spec.IPFamilyPolicy == "RequireDualStack"
		if double && len(s.Spec.IPFamilies) > 0 && s.Spec.IPFamilies[0] != e.AddressType {
			return nil
		}
	}
	var list []labels
	seen := seenPods{}
	for _, one := range e.Endpoints {
		about := labels{
			kube + "endpointslice_endpoint_hostname": one.Hostname, kube + "endpointslice_endpoint_node_name": one.NodeName,
			kube + "endpointslice_endpoint_zone": one.Zone,
		}
		for name, value := range map[string]*bool{"ready": one.Conditions.Ready, "serving": one.Conditions.Serving, "terminating": one.Conditions.Terminating} {
			if value != nil {
				about[kube+"endpointslice_endpoint_conditions_"+name] = strconv.FormatBool(*value)
			}
		}
		if one.TargetRef != nil {
			about[kube+"endpointslice_address_target_kind"], about[kube+"endpointslice_address_target_name"] = one.TargetRef.Kind, one.TargetRef.Name
		}
		for name, value := range one.Topology {
			name = strutil.SanitizeLabelName(name)
			about[kube+"endpointslice_endpoint_topology_"+name], about[kube+"endpointslice_endpoint_topology_present_"+name] = value, "true"
		}
		p := one.TargetRef.find(pods)
		for _, port := range e.Ports {
			for _, address := range one.Addresses {
				set := maps.Clone(about)
				set[addressLabel] = address
				if port.Port != 0 {
					number := strconv.Itoa(port.Port)
					set[addressLabel], set[kube+"endpointslice_port"] = net.JoinHostPort(address, number), number
				}
				set[kube+"endpointslice_port_name"], set[kube+"endpointslice_port_protocol"] = port.Name, port.Protocol
				set[kube+"endpointslice_port_app_protocol"] = port.AppProtocol
				if p != nil {
					seen.add(set, p, port.Port, "")
				}
				list = append(list, set)
			}
		}
	}
	return merge(append(list, seen.others()...), common)
}

type endpointAddress struct {
	IP        string     `json:"ip"`
	Hostname  string     `json:"hostname"`
	NodeName  string     `json:"nodeName"`
	TargetRef *reference `json:"targetRef"`
}

type endpoints struct {
	kubernetes.Object
	Subsets []struct {
		Addresses []endpointAddress `json:"addresses"`
		NotReady  []endpointAddress `json:"notReadyAddresses"`
		Ports     []struct {
			Name     string `json:"name"`
			Port     int    `json:"port"`
			Protocol string `json:"protocol"`
		} `json:"ports"`
	} `json:"subsets"`
}

func (e endpoints) targets(services map[string]service, pods map[string]pod) []labels {
	common := labels{namespaceLabel: e.Metadata.Namespace}
	if s, ok := services[e.Key()]; ok {
		common = s.labels()
	}
	maps.Copy(common, describe(e.Object, RoleEndpoints))
	var list []labels
	seen := seenPods{}
	for _, subset := range e.Subsets {
		for _, port := range subset.Ports {
			add := func(address endpointAddress, ready string) {
				set := labels{
					addressLabel:                net.JoinHostPort(address.IP, strconv.Itoa(port.Port)),
					kube + "endpoint_port_name": port.Name, kube + "endpoint_port_protocol": port.Protocol, kube + "endpoint_ready": ready,
					kube + "endpoint_node_name": address.NodeName, kube + "endpoint_hostname": address.Hostname,
				}
				if address.TargetRef != nil {
					set[kube+"endpoint_address_target_kind"], set[kube+"endpoint_address_target_name"] = address.TargetRef.Kind, address.TargetRef.Name
				}
				if p := address.TargetRef.find(pods); p != nil {
					seen.add(set, p, port.Port, port.Protocol)
				}
				list = append(list, set)
			}
			for _, address := range subset.Addresses {
				add(address, "true")
			}
			for _, address := range subset.NotReady {
				add(address, "false")
			}
		}
	}
	return merge(append(list, seen.others()...), common)
}
