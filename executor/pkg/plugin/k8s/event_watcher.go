package k8s

import (
	"context"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

type watchedObjectKey struct {
	Namespace string
	Name      string
	Kind      string
}

type eventInfo struct {
	Message    string
	CreatedAt  time.Time
	RecordedAt time.Time
	Reason     string
	// RegardingUID is the UID of the object the event was recorded against. Events are
	// cached by namespace, name and kind, all of which a recreated object reuses, so this
	// is what tells one incarnation of an object from the next.
	RegardingUID k8stypes.UID
	// ReportingNode is the node the event was reported from. A node agent's credentials
	// are usually limited to events for its own node, so this is what tells an event
	// written on the node an object ran on from one written anywhere else.
	ReportingNode string
	// FirstObservedAt is the earliest time the source saw this event, on the source's own
	// clock. CreatedAt is stamped by the API server when the write lands, which can be a
	// second or more after the source saw the event, so it is a watermark and not a
	// statement of when the event happened.
	FirstObservedAt time.Time
	// LastObservedAt is the freshest time the source saw this event, on the same clock as
	// FirstObservedAt. Kubernetes aggregates a repeating event by updating the same object
	// rather than creating a new one, so the first observation only says when the first
	// occurrence was seen.
	LastObservedAt time.Time
}

// ObjectEventWatcher lists the events cached for an object. The bounds filter on the time
// the event was first created and recorded; a caller that cares about a repeating event
// still happening now filters on LastObservedAt itself.
type ObjectEventWatcher interface {
	List(objectKey watchedObjectKey, createdAfter time.Time, recordedAfter time.Time) []*eventInfo
}

type controllerRuntimeEventWatcher struct {
	objectCache sync.Map
}

type eventObjects struct {
	mu         sync.RWMutex
	eventInfos map[k8stypes.NamespacedName]*eventInfo
	// evicted is set, under mu, when the bucket is removed from objectCache. A writer
	// that loaded it before then must retry rather than write into an unreachable bucket.
	evicted bool
}

// NewObjectEventWatcher registers one handler on the Event informer of the given cache and
// returns a watcher over the events that handler records. Build it once per executor and
// share it across every PluginManager, so each event is stored only once.
func NewObjectEventWatcher(ctx context.Context, cache ctrlcache.Cache) (ObjectEventWatcher, error) {
	informer, err := cache.GetInformer(ctx, &eventsv1.Event{})
	if err != nil {
		return nil, err
	}

	watcher := &controllerRuntimeEventWatcher{}
	if _, err := informer.AddEventHandler(watcher); err != nil {
		return nil, err
	}

	return watcher, nil
}

// TrimEvent is the cache transform for Events. The Event informer holds every Event in the
// cluster, so it keeps only what the watcher reads plus the metadata the informer needs, and
// drops the rest: managed fields, annotations, the related object and so on. A field the
// watcher starts reading has to be kept here too.
//
// The events are trimmed rather than filtered with a field selector because the watcher looks
// up events for whatever object a plugin tracks, which can be a custom resource and not a Pod.
func TrimEvent(obj interface{}) (interface{}, error) {
	event, ok := obj.(*eventsv1.Event)
	if !ok || event == nil {
		return obj, nil
	}

	trimmed := &eventsv1.Event{
		TypeMeta: event.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         event.Namespace,
			Name:              event.Name,
			UID:               event.UID,
			ResourceVersion:   event.ResourceVersion,
			CreationTimestamp: event.CreationTimestamp,
		},
		EventTime:         event.EventTime,
		ReportingInstance: event.ReportingInstance,
		Reason:            event.Reason,
		Note:              event.Note,
		Regarding: corev1.ObjectReference{
			Kind:      event.Regarding.Kind,
			Namespace: event.Regarding.Namespace,
			Name:      event.Regarding.Name,
			UID:       event.Regarding.UID,
		},
		DeprecatedSource:         corev1.EventSource{Host: event.DeprecatedSource.Host},
		DeprecatedFirstTimestamp: event.DeprecatedFirstTimestamp,
		DeprecatedLastTimestamp:  event.DeprecatedLastTimestamp,
	}
	if event.Series != nil {
		trimmed.Series = &eventsv1.EventSeries{LastObservedTime: event.Series.LastObservedTime}
	}
	return trimmed, nil
}

func (w *controllerRuntimeEventWatcher) OnAdd(obj interface{}, _ bool) {
	w.store(obj)
}

func (w *controllerRuntimeEventWatcher) OnUpdate(_, newObj interface{}) {
	// A repeating event is aggregated into the object that already exists, so its later
	// occurrences reach us as updates rather than as adds.
	w.store(newObj)
}

// store records an event, or refreshes the entry an earlier occurrence of the same event
// left behind. A refresh only moves what the newer occurrence actually tells us, the
// identity, the node it was reported from and the first and last observed times, which
// only ever widen; the times the entry was first created and first recorded stay put, so
// a caller listing by watermark does not see the event again. The reporting node is taken
// as the object says it now rather than kept from before, so an event rewritten to name
// another node is judged on what it says.
func (w *controllerRuntimeEventWatcher) store(obj interface{}) {
	event, ok := obj.(*eventsv1.Event)
	if !ok || event == nil {
		return
	}

	objectKey := watchedObjectKey{
		Namespace: event.Regarding.Namespace,
		Name:      event.Regarding.Name,
		Kind:      event.Regarding.Kind,
	}
	if objectKey.Name == "" || objectKey.Kind == "" {
		return
	}

	eventKey := k8stypes.NamespacedName{Namespace: event.Namespace, Name: event.Name}

	info := &eventInfo{
		Message:         event.Note,
		CreatedAt:       event.CreationTimestamp.Time,
		RecordedAt:      time.Now(),
		Reason:          event.Reason,
		RegardingUID:    event.Regarding.UID,
		ReportingNode:   reportingNode(event),
		FirstObservedAt: firstObservedTime(event),
		LastObservedAt:  lastObservedTime(event),
	}

	// Retry if the bucket was evicted between the load and the lock.
	for {
		value, _ := w.objectCache.LoadOrStore(objectKey, &eventObjects{
			eventInfos: make(map[k8stypes.NamespacedName]*eventInfo),
		})
		eventInfos := value.(*eventObjects)

		eventInfos.mu.Lock()
		if eventInfos.evicted {
			eventInfos.mu.Unlock()
			continue
		}

		stored := *info
		if existing, ok := eventInfos.eventInfos[eventKey]; ok {
			stored.CreatedAt = existing.CreatedAt
			stored.RecordedAt = existing.RecordedAt
			if !existing.FirstObservedAt.IsZero() && existing.FirstObservedAt.Before(stored.FirstObservedAt) {
				stored.FirstObservedAt = existing.FirstObservedAt
			}
			if existing.LastObservedAt.After(stored.LastObservedAt) {
				stored.LastObservedAt = existing.LastObservedAt
			}
		}
		// The entry is replaced rather than mutated: List hands out these pointers, and a
		// reader may still be looking at the one it got.
		eventInfos.eventInfos[eventKey] = &stored
		eventInfos.mu.Unlock()
		return
	}
}

// reportingNode is the node the event says it was reported from. Recorders on the
// events API fill in the reporting instance; older ones only fill in the source host,
// which the events API carries over as the deprecated source.
func reportingNode(event *eventsv1.Event) string {
	if event.ReportingInstance != "" {
		return event.ReportingInstance
	}
	return event.DeprecatedSource.Host
}

// firstObservedTime is the earliest occurrence the event reports, on the recorder's clock.
// Recorders on the events API stamp the event time when they first see the event, and
// older ones fill in the deprecated first timestamp. Only an event with neither falls back
// to its creation, which is the API server's clock rather than the recorder's.
func firstObservedTime(event *eventsv1.Event) time.Time {
	if !event.EventTime.IsZero() {
		return event.EventTime.Time
	}
	if !event.DeprecatedFirstTimestamp.IsZero() {
		return event.DeprecatedFirstTimestamp.Time
	}
	return event.CreationTimestamp.Time
}

// lastObservedTime is the freshest occurrence the event reports. An aggregated event
// carries a series whose last observed time moves with every repeat; a plain one only
// has the time it was recorded at, and older recorders fill in the deprecated field.
func lastObservedTime(event *eventsv1.Event) time.Time {
	candidates := []time.Time{event.EventTime.Time, event.DeprecatedLastTimestamp.Time}
	if event.Series != nil {
		candidates = append(candidates, event.Series.LastObservedTime.Time)
	}

	latest := time.Time{}
	for _, candidate := range candidates {
		if candidate.After(latest) {
			latest = candidate
		}
	}
	if latest.IsZero() {
		return event.CreationTimestamp.Time
	}
	return latest
}

func (w *controllerRuntimeEventWatcher) OnDelete(obj interface{}) {
	event, ok := obj.(*eventsv1.Event)
	if !ok {
		tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		event, ok = tombstone.Obj.(*eventsv1.Event)
		if !ok {
			return
		}
	}

	objectKey := watchedObjectKey{
		Namespace: event.Regarding.Namespace,
		Name:      event.Regarding.Name,
		Kind:      event.Regarding.Kind,
	}
	if objectKey.Name == "" || objectKey.Kind == "" {
		return
	}

	eventKey := k8stypes.NamespacedName{Namespace: event.Namespace, Name: event.Name}

	value, ok := w.objectCache.Load(objectKey)
	if !ok {
		return
	}
	eventInfos := value.(*eventObjects)

	eventInfos.mu.Lock()
	defer eventInfos.mu.Unlock()

	if eventInfos.evicted {
		return
	}
	delete(eventInfos.eventInfos, eventKey)

	// Drop the bucket with its last event so objectCache does not grow with every object
	// seen since startup. Flag and removal happen under mu, so a writer that already
	// loaded this bucket sees evicted and retries; CompareAndDelete keeps a stale deleter
	// from removing the bucket that replaced this one.
	if len(eventInfos.eventInfos) == 0 {
		eventInfos.evicted = true
		w.objectCache.CompareAndDelete(objectKey, value)
	}
}

// List returns the cached events for an object, ordered by when they were created. The
// bounds are on first creation and first recording, which a later occurrence of the same
// event does not move, so an event already reported is not reported again.
func (w *controllerRuntimeEventWatcher) List(objectKey watchedObjectKey, createdAfter time.Time, recordedAfter time.Time) []*eventInfo {
	value, ok := w.objectCache.Load(objectKey)
	if !ok {
		return nil
	}
	eventInfos := value.(*eventObjects)

	eventInfos.mu.RLock()
	defer eventInfos.mu.RUnlock()

	events := make([]*eventInfo, 0, len(eventInfos.eventInfos))
	for _, info := range eventInfos.eventInfos {
		if info.CreatedAt.After(createdAfter) ||
			(info.CreatedAt.Equal(createdAfter) && info.RecordedAt.After(recordedAfter)) {
			events = append(events, info)
		}
	}

	sort.SliceStable(events, func(i, j int) bool {
		if events[i].CreatedAt.Equal(events[j].CreatedAt) {
			return events[i].RecordedAt.Before(events[j].RecordedAt)
		}
		return events[i].CreatedAt.Before(events[j].CreatedAt)
	})

	return events
}
