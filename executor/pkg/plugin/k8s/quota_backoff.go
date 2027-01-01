package k8s

import (
	stderrors "errors"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
)

// QuotaBackoff cuts the pod creates the executor sends while tasks wait for ResourceQuota
// admission. After a rejection, the namespace backs off for a while, and a pod requesting
// at least as much of an exceeded resource as one already rejected there waits without
// calling the API server. Smaller pods still try, so freed quota is used right away, and
// any pod admitted in the namespace ends its backoff. Every PluginManager in the executor
// shares one QuotaBackoff; its state lives in memory only.
type QuotaBackoff struct {
	mu         sync.Mutex
	namespaces map[string]*namespaceBackoff

	now    func() time.Time
	config func() config.QuotaBackoffConfig
}

// namespaceBackoff is the backoff state of one namespace.
type namespaceBackoff struct {
	// until is when the backoff ends. Pods are only held back before it.
	until time.Time
	// exponent doubles the delay each time a backoff ends in another rejection.
	exponent uint
	// ceilings holds, per quota resource, the smallest amount rejected so far. Any pod
	// requesting at least that much would be rejected too while usage stays the same.
	ceilings v1.ResourceList
	// limits holds, per quota resource, the smallest hard limit reported so far. A pod
	// requesting more than that can never fit, so it is not held back: its create fails
	// fast instead of waiting out the backoff.
	limits v1.ResourceList
	// reason is the wait reason of the last rejection, reported by the pods held back.
	reason string
}

// NewQuotaBackoff returns a QuotaBackoff that reads its delays from the k8s plugin config.
func NewQuotaBackoff() *QuotaBackoff {
	return &QuotaBackoff{
		namespaces: make(map[string]*namespaceBackoff),
		now:        time.Now,
		config: func() config.QuotaBackoffConfig {
			return config.GetK8sPluginConfig().QuotaBackoff
		},
	}
}

// holdBack reports whether a pod with the given quota usage should wait in namespace
// without being created, and the reason to report while it waits.
func (b *QuotaBackoff) holdBack(namespace string, usage v1.ResourceList) (string, bool) {
	cfg := b.config()
	if cfg.BaseDelay.Duration <= 0 {
		return "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	state, found := b.lookup(namespace, now, cfg)
	if !found || !now.Before(state.until) {
		return "", false
	}
	for name, limit := range state.limits {
		if requested, found := usage[name]; found && requested.Cmp(limit) > 0 {
			return "", false
		}
	}
	for name, ceiling := range state.ceilings {
		if requested, found := usage[name]; found && requested.Cmp(ceiling) >= 0 {
			return state.reason, true
		}
	}
	return "", false
}

// rejected records a ResourceQuota rejection in namespace. It lowers the ceiling of each
// resource the rejection reports as exceeded and, unless a backoff is already running,
// starts the next one.
func (b *QuotaBackoff) rejected(namespace string, err error) {
	cfg := b.config()
	if cfg.BaseDelay.Duration <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	state, found := b.lookup(namespace, now, cfg)
	if !found {
		state = &namespaceBackoff{ceilings: make(v1.ResourceList), limits: make(v1.ResourceList)}
		b.namespaces[namespace] = state
	}
	for name, requested := range quotaRequested(err) {
		if ceiling, found := state.ceilings[name]; !found || requested.Cmp(ceiling) < 0 {
			state.ceilings[name] = requested
		}
	}
	for name, limit := range quotaLimited(err) {
		if current, found := state.limits[name]; !found || limit.Cmp(current) < 0 {
			state.limits[name] = limit
		}
	}
	state.reason = quotaWaitReason(err)

	if now.Before(state.until) {
		// A pod below the ceilings tried during the backoff and did not fit either. The
		// ceilings above now cover it; the backoff keeps its end time.
		return
	}
	delay := cfg.BaseDelay.Duration
	maxDelay := max(cfg.MaxDelay.Duration, delay)
	for i := uint(0); i < state.exponent && delay < maxDelay; i++ {
		delay *= 2
	}
	if delay >= maxDelay {
		delay = maxDelay
	} else {
		state.exponent++
	}
	state.until = now.Add(delay)
}

// lookup returns the state of namespace. A backoff that ended more than the max delay ago
// is dropped: any pod still waiting has retried by then, so its exponent and ceilings say
// nothing about current usage, and idle namespaces don't stay in the map.
func (b *QuotaBackoff) lookup(namespace string, now time.Time, cfg config.QuotaBackoffConfig) (*namespaceBackoff, bool) {
	state, found := b.namespaces[namespace]
	if !found {
		return nil, false
	}
	maxDelay := max(cfg.MaxDelay.Duration, cfg.BaseDelay.Duration)
	if now.Sub(state.until) > maxDelay {
		delete(b.namespaces, namespace)
		return nil, false
	}
	return state, true
}

// admitted ends the backoff of namespace: a pod fit, so usage has changed since the last
// rejection and the recorded ceilings no longer tell what fits.
func (b *QuotaBackoff) admitted(namespace string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.namespaces, namespace)
}

// quotaRequested returns the requested amounts a ResourceQuota rejection reports. Admission
// lists only the resources over their quota, so these are the ones that did not fit. A
// malformed list yields nothing.
func quotaRequested(err error) v1.ResourceList {
	var status k8serrors.APIStatus
	if !stderrors.As(err, &status) {
		return nil
	}
	_, requested, found := strings.Cut(status.Status().Message, ", requested: ")
	if !found {
		return nil
	}
	requested, _, _ = strings.Cut(requested, ", used: ")
	resources, valid := parseQuotaResources(requested)
	if !valid {
		return nil
	}
	return resources
}

// quotaLimited returns the hard limits a ResourceQuota rejection reports for the resources
// over their quota. A malformed list yields nothing.
func quotaLimited(err error) v1.ResourceList {
	var status k8serrors.APIStatus
	if !stderrors.As(err, &status) {
		return nil
	}
	_, limited, found := strings.Cut(status.Status().Message, ", limited: ")
	if !found {
		return nil
	}
	resources, valid := parseQuotaResources(limited)
	if !valid {
		return nil
	}
	return resources
}

// podQuotaUsage returns what a pod counts against a ResourceQuota, keyed by the quota
// resource names admission reports: bare and requests.* names for requests, limits.* names
// for limits, and pods and count/pods for the pod itself. A container's missing request
// falls back to its limit, as the API server defaults it.
func podQuotaUsage(pod *v1.Pod) v1.ResourceList {
	usage := v1.ResourceList{
		v1.ResourcePods:               resource.MustParse("1"),
		v1.ResourceName("count/pods"): resource.MustParse("1"),
	}
	requests := podResources(pod, func(c v1.Container) v1.ResourceList {
		requests := c.Resources.Requests.DeepCopy()
		if requests == nil {
			requests = v1.ResourceList{}
		}
		for name, limit := range c.Resources.Limits {
			if _, found := requests[name]; !found {
				requests[name] = limit.DeepCopy()
			}
		}
		return requests
	})
	for name, quantity := range requests {
		usage[name] = quantity
		usage[v1.ResourceName(v1.DefaultResourceRequestsPrefix+string(name))] = quantity.DeepCopy()
	}
	limits := podResources(pod, func(c v1.Container) v1.ResourceList { return c.Resources.Limits })
	for name, quantity := range limits {
		usage[v1.ResourceName("limits."+string(name))] = quantity
	}
	return usage
}

// podResources totals a pod's resources the way the scheduler and quota do: app containers
// and sidecars add up, each regular init container runs alongside the sidecars started
// before it, the pod needs the larger of the two, plus its overhead.
func podResources(pod *v1.Pod, of func(v1.Container) v1.ResourceList) v1.ResourceList {
	total := v1.ResourceList{}
	for _, c := range pod.Spec.Containers {
		addResources(total, of(c))
	}
	sidecars := v1.ResourceList{}
	initPeak := v1.ResourceList{}
	for _, c := range pod.Spec.InitContainers {
		resources := of(c)
		if c.RestartPolicy != nil && *c.RestartPolicy == v1.ContainerRestartPolicyAlways {
			addResources(total, resources)
			addResources(sidecars, resources)
			maxResources(initPeak, sidecars)
			continue
		}
		running := sidecars.DeepCopy()
		addResources(running, resources)
		maxResources(initPeak, running)
	}
	maxResources(total, initPeak)
	addResources(total, pod.Spec.Overhead)
	return total
}

func addResources(total, add v1.ResourceList) {
	for name, quantity := range add {
		sum := total[name]
		sum.Add(quantity)
		total[name] = sum
	}
}

func maxResources(peak, other v1.ResourceList) {
	for name, quantity := range other {
		if current, found := peak[name]; !found || quantity.Cmp(current) > 0 {
			peak[name] = quantity.DeepCopy()
		}
	}
}
