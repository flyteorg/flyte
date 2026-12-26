package storage

import (
	"context"
	stdErrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/smithy-go"
	errs "github.com/pkg/errors"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/errors"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils/labeled"
	"github.com/flyteorg/stow"
	"github.com/flyteorg/stow/azure"
	"github.com/flyteorg/stow/google"
	"github.com/flyteorg/stow/local"
	"github.com/flyteorg/stow/oracle"
	"github.com/flyteorg/stow/s3"
	"github.com/flyteorg/stow/swift"
)

const FailureTypeLabel contextutils.Key = "failure_type"
const FlyteContentMD5 = "flyteContentMD5"
const ConfigSecretKeyPath = "secret_key_path"

// schemeToStowKind maps a URL scheme to the stow kind that serves it. It is the inverse of the
// scheme prefixes produced by fQNFn and lets the multi-scheme DataStore lazily dial a stow backend
// from the scheme of a DataReference. Register additional schemes with RegisterStowScheme.
var schemeToStowKind = map[string]string{
	"s3":    s3.Kind,
	"gs":    google.Kind,
	"abfs":  azure.Kind,
	"abfss": azure.Kind,
	"os":    oracle.Kind,
	"sw":    swift.Kind,
	"file":  local.Kind,
}

// primarySchemeForConfig returns the URL scheme under which the eagerly-built primary store is
// registered in the routing store. It is derived from Config.Type (and, for the generic "stow" type,
// from the configured stow kind) so that references using the primary scheme resolve to the primary
// store rather than lazily dialing a second backend.
func primarySchemeForConfig(cfg *Config) (string, error) {
	switch cfg.Type {
	case TypeMemory:
		return TypeMemory, nil
	case TypeRedis:
		return TypeRedis, nil
	case TypeLocal:
		return "file", nil
	case TypeS3, TypeMinio:
		return "s3", nil
	case TypeStow:
		kind := cfg.Stow.Kind
		if kind == "" {
			// newStowRawStore defaults a missing stow kind to s3 for legacy connection configs.
			kind = s3.Kind
		}
		if scheme, ok := kindToScheme[kind]; ok {
			return scheme, nil
		}
		// kindToScheme only covers built-in kinds. For an out-of-tree kind registered via
		// RegisterStowKind, derive the scheme from its registered fQNFn (e.g. "myscheme://" -> the
		// fQNFn yields a "myscheme://..." reference) so it can serve as the primary backend too.
		if fn, ok := fQNFn[kind]; ok {
			if scheme, _, _, err := fn("").Split(); err == nil && scheme != "" {
				return scheme, nil
			}
		}
		return "", fmt.Errorf("no scheme registered for stow kind [%v]", kind)
	default:
		return "", fmt.Errorf("type is of an invalid value [%v]", cfg.Type)
	}
}

// kindToScheme maps a stow kind to its canonical URL scheme. It determines the primary scheme of a
// stow-backed DataStore (the scheme under which the eagerly-built primary store is registered), and
// is the deterministic inverse of schemeToStowKind (azure resolves to "abfs", not "abfss").
var kindToScheme = map[string]string{
	s3.Kind:     "s3",
	google.Kind: "gs",
	azure.Kind:  "abfs",
	oracle.Kind: "os",
	swift.Kind:  "sw",
	local.Kind:  "file",
}

// RegisterStowScheme associates a URL scheme with a stow kind so the DataStore can lazily dial it
// when a reference with that scheme is encountered. Pair it with RegisterStowKind to teach
// flytestdlib about an out-of-tree stow backend.
//
// It mutates a package-level map that is read without locking whenever a DataStore routes or dials a
// backend, so it MUST be called at init time, before any DataStore is constructed or used. This
// matches the contract of RegisterStowKind.
func RegisterStowScheme(scheme, kind string) error {
	// DataReference.Split parses schemes via net/url, which lower-cases them, so normalize the key on
	// registration — otherwise a scheme registered with any upper-case letters (e.g. "S3") would never
	// match a reference's parsed scheme and lazy dialing would silently fall back to the primary store.
	scheme = strings.ToLower(scheme)
	if existing, ok := schemeToStowKind[scheme]; ok && existing != kind {
		return fmt.Errorf("scheme [%v] already registered to kind [%v]", scheme, existing)
	}

	schemeToStowKind[scheme] = kind
	return nil
}

// dialMu serializes stow.Dial calls that temporarily install a custom http.DefaultClient. stow reads
// http.DefaultClient at dial time, so we swap it in for the duration of the dial and restore it
// after. Dials happen at most once per scheme, so the lock is uncontended in practice.
var dialMu sync.Mutex

// dialStow dials a stow Location with the provided http client installed as http.DefaultClient. A nil
// client leaves the global untouched. This is the lazy-dial counterpart to the global swap that
// RefreshConfig performs around the eager primary-store construction.
func dialStow(httpClient *http.Client, kind string, cfgMap stow.ConfigMap) (stow.Location, error) {
	if httpClient == nil {
		return stow.Dial(kind, cfgMap)
	}

	dialMu.Lock()
	defer dialMu.Unlock()
	prev := http.DefaultClient
	http.DefaultClient = httpClient
	defer func() { http.DefaultClient = prev }()
	return stow.Dial(kind, cfgMap)
}

// stowDial is the indirection stowFactory uses to dial a backend. It defaults to dialStow and is a
// package var so tests can stub it, keeping unit tests off the real stow drivers (which would
// otherwise depend on the ambient cloud credential chain / region resolution).
var stowDial = dialStow

var fQNFn = map[string]func(string) DataReference{
	s3.Kind: func(bucket string) DataReference {
		return DataReference(fmt.Sprintf("s3://%s", bucket))
	},
	google.Kind: func(bucket string) DataReference {
		return DataReference(fmt.Sprintf("gs://%s", bucket))
	},
	oracle.Kind: func(bucket string) DataReference {
		return DataReference(fmt.Sprintf("os://%s", bucket))
	},
	swift.Kind: func(bucket string) DataReference {
		return DataReference(fmt.Sprintf("sw://%s", bucket))
	},
	azure.Kind: func(bucket string) DataReference {
		return DataReference(fmt.Sprintf("abfs://%s", bucket))
	},
	local.Kind: func(bucket string) DataReference {
		return DataReference(fmt.Sprintf("file://%s", bucket))
	},
}

// RegisterStowKind registers a new kind of stow store. It mutates a package-level map read without
// locking during store construction, so it MUST be called at init time, before any DataStore is
// constructed or used.
func RegisterStowKind(kind string, f func(string) DataReference) error {
	if _, ok := fQNFn[kind]; ok {
		return fmt.Errorf("kind [%v] already registered", kind)
	}

	fQNFn[kind] = f
	return nil
}

// The error codes of S3 for a bucket that does not exist and for one the caller already owns. stow
// returns the errors of aws-sdk-go-v2, which carry the code of the service.
const (
	awsErrCodeNoSuchBucket            = "NoSuchBucket"
	awsErrCodeBucketAlreadyOwnedByYou = "BucketAlreadyOwnedByYou"
)

// Checks if the error is AWS S3 bucket not found error
func awsBucketIsNotFound(err error) bool {
	var awsErr smithy.APIError
	if stdErrors.As(err, &awsErr) {
		return awsErr.ErrorCode() == awsErrCodeNoSuchBucket
	}

	return false
}

// Checks if the error is AWS S3 bucket already exists error.
func awsBucketAlreadyExists(err error) bool {
	if IsExists(err) {
		return true
	}

	var awsErr smithy.APIError
	if stdErrors.As(err, &awsErr) {
		return awsErr.ErrorCode() == awsErrCodeBucketAlreadyOwnedByYou
	}

	return false
}

// Metrics for Stow store
type stowMetrics struct {
	BadReference labeled.Counter
	BadContainer labeled.Counter

	HeadFailure     labeled.Counter
	HeadLatency     labeled.StopWatch
	HeadLatencyHist labeled.HistogramStopWatch

	ListFailure     labeled.Counter
	ListLatency     labeled.StopWatch
	ListLatencyHist labeled.HistogramStopWatch

	ReadFailure         labeled.Counter
	ReadOpenLatency     labeled.StopWatch
	ReadOpenLatencyHist labeled.HistogramStopWatch

	WriteFailure     labeled.Counter
	WriteLatency     labeled.StopWatch
	WriteLatencyHist labeled.HistogramStopWatch

	DeleteFailure     labeled.Counter
	DeleteLatency     labeled.StopWatch
	DeleteLatencyHist labeled.HistogramStopWatch
}

// StowMetadata that will be returned
type StowMetadata struct {
	exists     bool
	size       int64
	etag       string
	contentMD5 string
}

func (s StowMetadata) Size() int64 {
	return s.size
}

func (s StowMetadata) Exists() bool {
	return s.exists
}

func (s StowMetadata) Etag() string {
	return s.etag
}

func (s StowMetadata) ContentMD5() string {
	return s.contentMD5
}

// Implements DataStore to talk to stow location store.
type StowStore struct {
	copyImpl
	loc          stow.Location
	signedURLLoc stow.Location
	// This is a default configured container.
	baseContainer stow.Container
	// If dynamic container loading is enabled, then for any new container that is not the base container
	// stowstore will dynamically load the given container
	enableDynamicContainerLoading bool
	// all dynamically loaded containers will be recorded in this map. It is possible that we may load the same container concurrently multiple times
	dynamicContainerMap sync.Map
	metrics             *stowMetrics
	baseContainerFQN    DataReference
}

func (s *StowStore) CreateContainer(ctx context.Context, container string) (stow.Container, error) {
	return s.createContainer(ctx, locationIDMain, container)
}

func (s *StowStore) createContainer(ctx context.Context, locID locationID, container string) (stow.Container, error) {
	logger.Infof(ctx, "Attempting to create container [%s]", container)
	c, err := stow.CreateContainerContext(ctx, s.getLocation(locID), container)
	if err != nil && !awsBucketAlreadyExists(err) && !IsExists(err) {
		return nil, fmt.Errorf("unable to initialize container [%v]. Error: %v", container, err)
	}

	// The container already exists, e.g. a concurrent writer created it first, and the backend
	// returned no container along with that error.
	if c == nil {
		c, err = stow.ContainerContext(ctx, s.getLocation(locID), container)
		if err != nil {
			return nil, fmt.Errorf("unable to load existing container [%v]. Error: %w", container, err)
		}
	}
	return c, nil
}

func (s *StowStore) LoadContainer(ctx context.Context, container string, createIfNotFound bool) (stow.Container, error) {
	return s.loadContainer(ctx, locationIDMain, container, createIfNotFound)
}

func (s *StowStore) loadContainer(ctx context.Context, locID locationID, container string, createIfNotFound bool) (stow.Container, error) {
	c, err := stow.ContainerContext(ctx, s.getLocation(locID), container)
	if err != nil {
		// IsNotFound is not always guaranteed to be returned if the underlying container doesn't exist!
		// As of stow v0.2.6, the call to get container elides the lookup when a bucket region is set for S3 containers.
		if IsNotFound(err) && createIfNotFound {
			c, err = s.createContainer(ctx, locID, container)
			if err != nil {
				logger.Errorf(ctx, "Call to create container [%s] failed. Error %s", container, err)
				return nil, err
			}
		} else {
			logger.Errorf(ctx, "Container [%s] lookup failed. Error %s", container, err)
			return nil, err
		}
	}

	return c, nil
}

func (s *StowStore) getContainer(ctx context.Context, locID locationID, container string) (c stow.Container, err error) {
	if s.baseContainer != nil && s.baseContainer.Name() == container && locID == locationIDMain {
		return s.baseContainer, nil
	}

	if !s.enableDynamicContainerLoading && locID == locationIDMain {
		// The initial container may not have been loaded at construction time.
		// Allow it to be resolved on first use, but still reject other containers.
		_, configuredContainer, _, err := s.baseContainerFQN.Split()
		if err != nil {
			return nil, err
		}
		if container != configuredContainer {
			s.metrics.BadContainer.Inc(ctx)
			return nil, errs.Wrapf(stow.ErrNotFound, "Conf container:%v != Passed Container:%v. Dynamic loading is disabled", s.baseContainerFQN, container)
		}
	}

	containerID := locID.String() + container
	iface, ok := s.dynamicContainerMap.Load(containerID)
	if !ok {
		c, err := s.loadContainer(ctx, locID, container, false)
		if err != nil {
			logger.Errorf(ctx, "failed to load container [%s] dynamically, error %s", container, err)
			return nil, err
		}

		s.dynamicContainerMap.Store(containerID, c)
		return c, nil
	}

	return iface.(stow.Container), nil
}

func (s *StowStore) Head(ctx context.Context, reference DataReference) (Metadata, error) {
	_, c, k, err := reference.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return nil, err
	}

	container, err := s.getContainer(ctx, locationIDMain, c)
	if err != nil {
		return nil, err
	}

	t1 := s.metrics.HeadLatency.Start(ctx)
	t2 := s.metrics.HeadLatencyHist.Start(ctx)
	item, err := stow.ItemContext(ctx, container, k)
	t1.Stop()
	t2.Stop()

	if err == nil {
		if _, err = stow.MetadataContext(ctx, item); err != nil {
			// Err will be caught below
		} else if size, err := item.Size(); err != nil {
			// Err will be caught below
		} else if etag, err := stow.ETagContext(ctx, item); err != nil {
			// Err will be caught below
		} else if metadata, err := stow.MetadataContext(ctx, item); err != nil {
			// Err will be caught below
		} else {
			contentMD5, ok := metadata[strings.ToLower(FlyteContentMD5)].(string)
			if !ok {
				logger.Debugf(ctx, "Failed to cast contentMD5 [%v] to string", contentMD5)
			}
			return StowMetadata{
				exists:     true,
				size:       size,
				etag:       etag,
				contentMD5: contentMD5,
			}, nil
		}
	}

	if IsNotFound(err) || awsBucketIsNotFound(err) {
		return StowMetadata{exists: false}, nil
	}

	incFailureCounterForError(ctx, s.metrics.HeadFailure, err)
	return StowMetadata{exists: false}, errs.Wrapf(err, "path:%v", k)
}

func (s *StowStore) List(ctx context.Context, reference DataReference, maxItems int, cursor Cursor) ([]DataReference, Cursor, error) {
	_, containerName, key, err := reference.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return nil, NewCursorAtEnd(), err
	}

	container, err := s.getContainer(ctx, locationIDMain, containerName)
	if err != nil {
		return nil, NewCursorAtEnd(), err
	}

	t1 := s.metrics.ListLatency.Start(ctx)
	t2 := s.metrics.ListLatencyHist.Start(ctx)
	var stowCursor string
	switch cursor.cursorState {
	case AtStartCursorState:
		stowCursor = stow.CursorStart
	case AtEndCursorState:
		return nil, NewCursorAtEnd(), fmt.Errorf("Cursor cannot be at end for the List call")
	default:
		stowCursor = cursor.customPosition
	}
	items, stowCursor, err := stow.ItemsContext(ctx, container, key, stowCursor, maxItems)
	t1.Stop()
	t2.Stop()

	if err == nil {
		results := make([]DataReference, len(items))
		for index, item := range items {
			logger.Debugf(ctx, "Stow store appending k=%s url=[%v]", key, item.URL())
			urlPath := item.URL().Path
			if strings.HasPrefix(urlPath, "http") {
				results[index] = DataReference(urlPath)
			} else {
				if item.URL().Scheme == "google" {
					results[index] = DataReference("https://" + item.URL().Host + "/" + item.URL().Path)
				} else {
					results[index] = DataReference(item.URL().String())
				}
			}
		}
		if stow.IsCursorEnd(stowCursor) {
			cursor = NewCursorAtEnd()
		} else {
			cursor = NewCursorFromCustomPosition(stowCursor)
		}
		return results, cursor, nil
	}

	incFailureCounterForError(ctx, s.metrics.ListFailure, err)
	return nil, NewCursorAtEnd(), errs.Wrapf(err, "path:%v", key)
}

func (s *StowStore) ReadRaw(ctx context.Context, reference DataReference) (io.ReadCloser, error) {
	_, c, k, err := reference.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return nil, err
	}

	container, err := s.getContainer(ctx, locationIDMain, c)
	if err != nil {
		return nil, err
	}

	t1 := s.metrics.ReadOpenLatency.Start(ctx)
	t2 := s.metrics.ReadOpenLatencyHist.Start(ctx)
	item, err := stow.ItemContext(ctx, container, k)
	t1.Stop()
	t2.Stop()

	if err != nil {
		incFailureCounterForError(ctx, s.metrics.ReadFailure, err)
		return nil, err
	}

	sizeBytes, err := item.Size()
	if err != nil {
		return nil, err
	}

	if GetConfig().Limits.GetLimitMegabytes != 0 {
		if sizeBytes > GetConfig().Limits.GetLimitMegabytes*MiB {
			return nil, errors.Errorf(ErrExceedsLimit, "limit exceeded. %.6fmb > %vmb. You can increase the limit by setting maxDownloadMBs.", float64(sizeBytes)/float64(MiB), GetConfig().Limits.GetLimitMegabytes)
		}
	}

	// The context also covers reading from the returned reader.
	return stow.OpenContext(ctx, item)
}

func (s *StowStore) WriteRaw(ctx context.Context, reference DataReference, size int64, opts Options, raw io.Reader) error {
	_, c, k, err := reference.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return err
	}

	container, err := s.getContainer(ctx, locationIDMain, c)
	if err != nil {
		return err
	}

	// A failed write may have consumed part of raw, so remember where it started to be able to
	// write again.
	seeker, canRetry := raw.(io.Seeker)
	var start int64
	if canRetry {
		start, err = seeker.Seek(0, io.SeekCurrent)
		canRetry = err == nil
	}

	t1 := s.metrics.WriteLatency.Start(ctx)
	t2 := s.metrics.WriteLatencyHist.Start(ctx)
	_, err = stow.PutContext(ctx, container, k, raw, size, opts.Metadata)
	t1.Stop()
	t2.Stop()

	if err != nil {
		// If this error is due to the bucket not existing, create it and write again.
		if IsNotFound(err) || awsBucketIsNotFound(err) {
			container, err = s.CreateContainer(ctx, c)
			if err == nil {
				s.dynamicContainerMap.Store(locationIDMain.String()+c, container)
				if !canRetry {
					err = fmt.Errorf("container [%v] was created, but the data cannot be read again to retry the write", c)
				} else if _, err = seeker.Seek(start, io.SeekStart); err == nil {
					_, err = stow.PutContext(ctx, container, k, raw, size, opts.Metadata)
				}
			}
		}
		if err != nil {
			incFailureCounterForError(ctx, s.metrics.WriteFailure, err)
			return errs.Wrapf(err, "Failed to write data [%vb] to path [%v].", size, k)
		}
	}

	return nil
}

// CopyRaw copies source to destination. A container that implements stow.Copier makes the copy
// itself, on the server side when the backend supports it. Otherwise the content is streamed from
// the source to the destination, which holds only the upload buffers of the backend in memory
// instead of the whole object.
func (s *StowStore) CopyRaw(ctx context.Context, source, destination DataReference, _ Options) error {
	_, srcContainerName, srcKey, err := source.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return err
	}

	_, dstContainerName, dstKey, err := destination.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return err
	}

	srcContainer, err := s.getContainer(ctx, locationIDMain, srcContainerName)
	if err != nil {
		return err
	}

	dstContainer, err := s.getContainer(ctx, locationIDMain, dstContainerName)
	if err != nil {
		return err
	}

	item, err := stow.ItemContext(ctx, srcContainer, srcKey)
	if err != nil {
		incFailureCounterForError(ctx, s.metrics.ReadFailure, err)
		return errs.Wrapf(err, "path:%v", source)
	}

	defer s.copyImpl.metrics.CopyLatency.Start(ctx).Stop()

	if copier, ok := dstContainer.(stow.Copier); ok {
		_, err = copier.Copy(ctx, item, dstKey)
	} else {
		_, err = stow.StreamCopy(ctx, dstContainer, item, dstKey)
	}

	if err != nil {
		incFailureCounterForError(ctx, s.metrics.WriteFailure, err)
		return errs.Wrapf(err, "Failed to copy [%v] to [%v].", source, destination)
	}

	return nil
}

// Delete removes the referenced data from the blob store.
func (s *StowStore) Delete(ctx context.Context, reference DataReference) error {
	_, c, k, err := reference.Split()
	if err != nil {
		s.metrics.BadReference.Inc(ctx)
		return err
	}

	container, err := s.getContainer(ctx, locationIDMain, c)
	if err != nil {
		return err
	}

	defer s.metrics.DeleteLatency.Start(ctx).Stop()
	defer s.metrics.DeleteLatencyHist.Start(ctx).Stop()

	if err := stow.RemoveItemContext(ctx, container, k); err != nil {
		incFailureCounterForError(ctx, s.metrics.DeleteFailure, err)
		return errs.Wrapf(err, "failed to remove item at path %q from container", k)
	}

	return nil
}

func (s *StowStore) GetBaseContainerFQN(ctx context.Context) DataReference {
	return s.baseContainerFQN
}

func (s *StowStore) CreateSignedURL(ctx context.Context, reference DataReference, properties SignedURLProperties) (SignedURLResponse, error) {
	_, container, key, err := reference.Split()
	if err != nil {
		return SignedURLResponse{}, err
	}

	c, err := s.getContainer(ctx, locationIDSignedURL, container)
	if err != nil {
		return SignedURLResponse{}, err
	}

	res, err := c.PreSignRequest(ctx, properties.Scope, key, stow.PresignRequestParams{
		ExpiresIn:             properties.ExpiresIn,
		ContentMD5:            properties.ContentMD5,
		AddContentMD5Metadata: properties.AddContentMD5Metadata,
	})

	if err != nil {
		return SignedURLResponse{}, err
	}

	urlVal, err := url.Parse(res.Url)
	if err != nil {
		return SignedURLResponse{}, err
	}

	return SignedURLResponse{
		URL:                    *urlVal,
		RequiredRequestHeaders: res.RequiredRequestHeaders,
	}, nil
}

type locationID uint

const (
	locationIDMain locationID = iota
	locationIDSignedURL
)

func (l locationID) String() string {
	return strconv.Itoa(int(l)) // #nosec G115

}

func (s *StowStore) getLocation(id locationID) stow.Location {
	switch id {
	case locationIDSignedURL:
		if s.signedURLLoc != nil {
			return s.signedURLLoc
		}

		fallthrough
	default:
		return s.loc
	}
}

func NewStowRawStore(baseContainerFQN DataReference, loc, signedURLLoc stow.Location, enableDynamicContainerLoading bool, metrics *dataStoreMetrics) (*StowStore, error) {
	return newStowRawStoreWithLookup(baseContainerFQN, loc, signedURLLoc, enableDynamicContainerLoading, metrics, true)
}

func newStowRawStoreWithLookup(baseContainerFQN DataReference, loc, signedURLLoc stow.Location, enableDynamicContainerLoading bool, metrics *dataStoreMetrics, lookupInitialContainer bool) (*StowStore, error) {
	self := &StowStore{
		loc:                           loc,
		signedURLLoc:                  signedURLLoc,
		baseContainerFQN:              baseContainerFQN,
		enableDynamicContainerLoading: enableDynamicContainerLoading,
		dynamicContainerMap:           sync.Map{},
		metrics:                       metrics.stowMetrics,
	}

	self.copyImpl = newCopyImpl(self, metrics.copyMetrics)
	_, c, _, err := baseContainerFQN.Split()
	if err != nil {
		return nil, err
	}

	// A secondary (non-primary) scheme has no configured InitContainer, so there is no base container
	// to eagerly create. Such stores must load every container dynamically; the caller is expected to
	// pass enableDynamicContainerLoading=true alongside an empty container.
	if c == "" || !lookupInitialContainer {
		return self, nil
	}

	container, err := self.LoadContainer(context.TODO(), c, true)
	if err != nil {
		return nil, err
	}
	self.baseContainer = container
	return self, nil
}

func newStowMetrics(scope promutils.Scope) *stowMetrics {
	failureTypeOption := labeled.AdditionalLabelsOption{Labels: []string{FailureTypeLabel.String()}}
	return &stowMetrics{
		BadReference: labeled.NewCounter("bad_key", "Indicates the provided storage reference/key is incorrectly formatted", scope, labeled.EmitUnlabeledMetric),
		BadContainer: labeled.NewCounter("bad_container", "Indicates request for a container that has not been initialized", scope, labeled.EmitUnlabeledMetric),

		HeadFailure:     labeled.NewCounter("head_failure", "Indicates failure in HEAD for a given reference", scope, labeled.EmitUnlabeledMetric),
		HeadLatency:     labeled.NewStopWatch("head", "Indicates time to fetch metadata using the Head API", time.Millisecond, scope, labeled.EmitUnlabeledMetric),
		HeadLatencyHist: labeled.NewHistogramStopWatch("head", "Indicates time to fetch metadata using the Head API", scope, labeled.EmitUnlabeledMetric),

		ListFailure:     labeled.NewCounter("list_failure", "Indicates failure in item listing for a given reference", scope, labeled.EmitUnlabeledMetric),
		ListLatency:     labeled.NewStopWatch("list", "Indicates time to fetch item listing using the List API", time.Millisecond, scope, labeled.EmitUnlabeledMetric),
		ListLatencyHist: labeled.NewHistogramStopWatch("list", "Indicates time to fetch item listing using the List API", scope, labeled.EmitUnlabeledMetric),

		ReadFailure:         labeled.NewCounter("read_failure", "Indicates failure in GET for a given reference", scope, labeled.EmitUnlabeledMetric, failureTypeOption),
		ReadOpenLatency:     labeled.NewStopWatch("read_open", "Indicates time to first byte when reading", time.Millisecond, scope, labeled.EmitUnlabeledMetric),
		ReadOpenLatencyHist: labeled.NewHistogramStopWatch("read_open", "Indicates time to first byte when reading", scope, labeled.EmitUnlabeledMetric),

		WriteFailure:     labeled.NewCounter("write_failure", "Indicates failure in storing/PUT for a given reference", scope, labeled.EmitUnlabeledMetric, failureTypeOption),
		WriteLatency:     labeled.NewStopWatch("write", "Time to write an object irrespective of size", time.Millisecond, scope, labeled.EmitUnlabeledMetric),
		WriteLatencyHist: labeled.NewHistogramStopWatch("write", "Time to write an object irrespective of size", scope, labeled.EmitUnlabeledMetric),

		DeleteFailure:     labeled.NewCounter("delete_failure", "Indicates failure in removing/DELETE for a given reference", scope, labeled.EmitUnlabeledMetric, failureTypeOption),
		DeleteLatency:     labeled.NewStopWatch("delete", "Time to delete an object irrespective of size", time.Millisecond, scope, labeled.EmitUnlabeledMetric),
		DeleteLatencyHist: labeled.NewHistogramStopWatch("delete", "Time to delete an object irrespective of size", scope, labeled.EmitUnlabeledMetric),
	}
}

// Constructor for the StowRawStore
func newStowRawStore(_ context.Context, cfg *Config, metrics *dataStoreMetrics) (RawStore, error) {
	if cfg.InitContainer == "" {
		return nil, fmt.Errorf("initContainer is required even with `enable-multicontainer`")
	}

	var cfgMap stow.ConfigMap = cfg.Stow.Config
	kind := cfg.Stow.Kind

	if kind == s3.Kind {
		secretKeyVal := cfgMap[s3.ConfigSecretKey]
		secretKeyPath := cfgMap[ConfigSecretKeyPath]

		secretKey, err := resolveSecretKey(secretKeyVal, secretKeyPath)
		if err != nil {
			return nil, fmt.Errorf("resolving S3 secret key: %w", err)
		}

		if len(secretKey) > 0 {
			cfgMap[s3.ConfigSecretKey] = secretKey
		}
	}

	fn, ok := fQNFn[kind]
	if !ok {
		return nil, errs.Errorf("unsupported stow.kind [%s], add support in flytestdlib?", kind)
	}

	loc, err := stow.Dial(kind, cfgMap)
	if err != nil {
		return emptyStore, fmt.Errorf("unable to configure the storage for %s. Error: %v", kind, err)
	}

	var signedURLLoc stow.Location
	if len(cfg.SignedURL.StowConfigOverride) > 0 {
		var newCfg stow.ConfigMap = make(map[string]string, len(cfgMap))
		MergeMaps(newCfg, cfgMap, cfg.SignedURL.StowConfigOverride)
		signedURLLoc, err = stow.Dial(kind, newCfg)
		if err != nil {
			return emptyStore, fmt.Errorf("unable to configure the storage for %s. Error: %v", kind, err)
		}
	}

	return newStowRawStoreWithLookup(fn(cfg.InitContainer), loc, signedURLLoc, cfg.MultiContainerEnabled, metrics, !cfg.skipInitialContainerLookup)
}

// stowFactory lazily builds a stow-backed RawStore for a secondary scheme (any scheme that is not
// the DataStore's primary scheme). The stow kind and config are resolved from cfg.Schemes[scheme]
// when present, otherwise the kind is derived from the scheme and the backend is dialed with ambient
// credentials. The resulting store has no base container and always loads containers dynamically, so
// a single DataStore can address any container under the scheme. It satisfies backendFactory.
func stowFactory(_ context.Context, scheme string, _ DataReference, cfg *Config, httpClient *http.Client, metrics *dataStoreMetrics) (RawStore, error) {
	override := cfg.Schemes[scheme]

	kind := override.Kind
	if kind == "" {
		k, ok := schemeToStowKind[scheme]
		if !ok {
			return nil, fmt.Errorf("no stow kind registered for scheme [%v]; register one with RegisterStowScheme", scheme)
		}
		kind = k
	}

	cfgMap := stow.ConfigMap{}
	for k, v := range override.Config {
		cfgMap[k] = v
	}

	// Seed an S3 region from the legacy connection config when no explicit one was given, so ambient
	// S3 dials inherit the deployment's default region instead of failing region resolution.
	if kind == s3.Kind {
		if _, ok := cfgMap[s3.ConfigAuthType]; !ok {
			cfgMap[s3.ConfigAuthType] = "iam"
		}

		secretKeyVal := cfgMap[s3.ConfigSecretKey]
		secretKeyPath := cfgMap[ConfigSecretKeyPath]

		secretKey, err := resolveSecretKey(secretKeyVal, secretKeyPath)
		if err != nil {
			return nil, fmt.Errorf("resolving S3 secret key: %w", err)
		}

		if len(secretKey) > 0 {
			cfgMap[s3.ConfigSecretKey] = secretKey
		}
	}

	// Unlike cloud backends, the local (file://) backend cannot be dialed with ambient credentials: it
	// needs an explicit root path. Without one stow would fail deep inside at first use, so fail fast
	// here with an actionable message instead.
	if kind == local.Kind {
		if _, ok := cfgMap[local.ConfigKeyPath]; !ok {
			return nil, fmt.Errorf("scheme [%v] maps to the local stow backend, which requires an explicit root path; set schemes[%q].config[%q]", scheme, scheme, local.ConfigKeyPath)
		}
	}

	loc, err := stowDial(httpClient, kind, cfgMap)
	if err != nil {
		return nil, fmt.Errorf("unable to configure storage for scheme [%v] (kind [%v]): %w", scheme, kind, err)
	}

	// An empty container in the FQN tells NewStowRawStore there is no base container to create;
	// dynamic loading is forced on so every container under this scheme resolves lazily.
	return NewStowRawStore(DataReference(scheme+"://"), loc, nil, true, metrics)
}

func resolveSecretKey(secretKeyVal, secretKeyPath string) (string, error) {
	secretKey := secretKeyVal
	if len(secretKeyPath) > 0 {
		_, err := os.Stat(secretKeyPath)

		if err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("secret key path does not exist")
			}

			return "", fmt.Errorf("getting secret key path file info: %w", err)
		}

		secretKeyFileVal, err := os.ReadFile(secretKeyPath)
		if err != nil {
			return "", fmt.Errorf("reading secret key file: %w", err)
		}
		secretKey = strings.TrimSpace(string(secretKeyFileVal))
	}
	return secretKey, nil
}
