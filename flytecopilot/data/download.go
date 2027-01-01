package data

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ghodss/yaml"
	"github.com/golang/protobuf/jsonpb" //nolint: staticcheck
	"github.com/golang/protobuf/proto"  //nolint: staticcheck
	structpb "github.com/golang/protobuf/ptypes/struct"
	"github.com/pkg/errors"

	"github.com/flyteorg/flyte/v2/flytestdlib/futures"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

type Downloader struct {
	format core.DataLoadingConfig_LiteralMapFormat
	store  *storage.DataStore
	// TODO support download mode
	mode core.IOStrategy_DownloadMode
	// layout controls how Blob/list[Blob] inputs are laid out on disk.
	layout core.DataLoadingConfig_FileInputLayout
}

// TODO add timeout and rate limit
// TODO use chunk to download
// inBlobDir reports whether a listed item is inside the multipart blob at baseContainer/basePrefix,
// rather than a sibling whose key merely starts with it (object stores list by raw key prefix).
// Items listed as http(s) URLs (stow's S3 backend reports https://<host>/<bucket>/<key>) are
// matched on their path, as handleBlob derives their relative path.
func inBlobDir(item storage.DataReference, baseContainer, basePrefix string) bool {
	if basePrefix == "" {
		return true
	}
	_, _, key, err := item.Split()
	if err != nil {
		return true // let the download report the bad reference
	}
	if strings.HasPrefix(string(item), "http") {
		if strings.HasPrefix(key, baseContainer+"/") {
			key = strings.TrimPrefix(key, baseContainer+"/")
		} else if idx := strings.Index(key, basePrefix); idx >= 0 {
			key = key[idx:]
		}
	}
	return strings.HasPrefix(key, basePrefix+"/")
}

func (d Downloader) handleBlob(ctx context.Context, blob *core.Blob, toPath string) (interface{}, error) {
	/*
			   handleBlob handles the retrieval and local storage of blob data, including support for both single and multipart blob types.
			   For multipart blobs, it lists all parts recursively and spawns concurrent goroutines to download each part while managing file I/O in parallel.

			   - The function begins by validating the blob URI and categorizing the blob type (single or multipart).
			   - In the multipart case, it recursively lists all blob parts and launches goroutines to download and save each part.
			     Goroutine closure and I/O success tracking are managed to avoid resource leaks.
			   - For single-part blobs, it directly downloads and writes the data to the specified path.

			   Life Cycle:
			   1. Blob URI                    -> Blob Metadata Type check       -> Recursive List parts if Multipart          -> Launch goroutines to download parts
			      (input blob object)            (determine multipart/single)       (List API, handles recursive case)              (each part handled in parallel)
			   2. Download part or full blob   -> Save locally with error checks -> Handle reader/writer closures             -> Return local path or error
			      (download each part)             (error on write or directory)     (close streams safely, track success)        (completion or report missing closures)

			More clarification on Folders. If a user returns FlyteFile("/my/folder") and inside /my/folder is
		      - sample.txt
		      - nested/
		      -   deep_file.txt

			The blob uri is something like: s3://container/oz/a9ss8w4mnkk8zttr9p7z-n0-0/0fda6abb7cd4e45cfae4920f0b8a586d
			and inside are the files:
				- s3://container/oz/a9ss8w4mnkk8zttr9p7z-n0-0/0fda6abb7cd4e45cfae4920f0b8a586d/sample.txt
				- s3://container/oz/a9ss8w4mnkk8zttr9p7z-n0-0/0fda6abb7cd4e45cfae4920f0b8a586d/nested/deep_file.txt
			the top level folder disappears. If we want t
	*/

	blobRef := storage.DataReference(blob.GetUri())
	scheme, baseContainer, basePrefix, err := blobRef.Split()
	logger.Debugf(ctx, "Downloader handling blob [%s] uri [%s] in bucket [%s] prefix [%s]", scheme, blob.GetUri(), baseContainer, basePrefix)
	if err != nil {
		return nil, errors.Wrapf(err, "Blob uri incorrectly formatted")
	}

	if blob.GetMetadata().GetType().GetDimensionality() == core.BlobType_MULTIPART {
		// Collect all parts of the multipart blob recursively (List API handles nested directories)
		// Set maxItems to 100 as a parameter for the List API, enabling batch retrieval of items until all are downloaded
		maxItems := 100
		cursor := storage.NewCursorAtStart()
		var items []storage.DataReference
		var absPaths []string

		for {
			previous := cursor
			items, cursor, err = d.store.List(ctx, blobRef, maxItems, cursor)
			if err != nil {
				logger.Errorf(ctx, "failed to collect items from multipart blob [%s]", blobRef)
				return nil, errors.Wrapf(err, "failed to list multipart blob [%s]", blobRef)
			}
			for _, item := range items {
				if !inBlobDir(item, baseContainer, basePrefix) {
					// Object stores list by key prefix, so a listing of ".../dir" also
					// returns siblings such as ".../dir_info.json". Keep only the blob's own parts.
					logger.Debugf(ctx, "Skipping [%s]: not under multipart blob [%s]", item, blobRef)
					continue
				}
				absPaths = append(absPaths, item.String())
			}
			// An empty page is not the end by itself: a store may page first and filter by prefix
			// after. It is only when the cursor did not move either.
			if storage.IsCursorEnd(cursor) || (len(items) == 0 && cursor == previous) {
				break
			}
		}
		// Object stores such as S3 list a prefix with no objects without an error.
		if len(absPaths) == 0 {
			return nil, errors.Errorf("no items under multipart blob [%s]", blobRef)
		}

		// Track the count of successful downloads and the total number of items
		downloadSuccess := 0
		itemCount := len(absPaths)
		// Track successful closures of readers and writers in deferred functions
		readerCloseSuccessCount := 0
		writerCloseSuccessCount := 0
		// We use Mutex to avoid race conditions when updating counters and creating directories
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, absPath := range absPaths {

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if err := recover(); err != nil {
						logger.Errorf(ctx, "recover receives error: [%s]", err)
					}
				}()

				ref := storage.DataReference(absPath)
				_, _, prefix, err := ref.Split()
				if err != nil {
					logger.Errorf(ctx, "Failed to parse [%s] [%s]", ref, err)
					return
				}

				// Strip the base path from the item prefix to get the relative path
				// For HTTP/HTTPS URLs: prefix includes bucket + path (e.g., "bucket/sm/akm6s4bgd6lwx6fhzf58-n0-0/705fe4570586b256a5b0e5fd598b4c28/sample.txt")
				// For S3/GS URLs: prefix only includes path (e.g., "sm/akm6s4bgd6lwx6fhzf58-n0-0/705fe4570586b256a5b0e5fd598b4c28/sample.txt")
				// We need to strip the blob's base path to get just the relative file path
				relativePath := prefix

				// Strip the base path from the item prefix to get the relative path
				// This works for both HTTP and native cloud storage URLs:
				// - HTTP: prefix="bucket/path/file.txt", basePrefix="path"
				// - S3/GS: prefix="path/file.txt", basePrefix="path"
				if strings.HasPrefix(absPath, "http") {
					// Try matching two ways...
					logger.Debugf(ctx, "matching with container, prefix=[%s] %s", prefix, baseContainer+"/"+basePrefix)
					if strings.HasPrefix(prefix, baseContainer) {
						// This works for S3
						relativePath = strings.TrimPrefix(prefix, baseContainer+"/"+basePrefix)
					} else {
						// This is here because google has the aggravating behavior of injecting a /o/ into the download
						// link so we can't use the above. instead just look for the basePrefix in the prefix.
						// This should work for S3 too, but using the base container feels safer.
						idx := strings.Index(prefix, basePrefix)
						if idx == -1 {
							logger.Errorf(ctx, "Failed to find container prefix [%s]", prefix)
						} else {
							// Extract everything after basePrefix
							relativePath = prefix[idx+len(basePrefix):]
						}
					}
				} else {
					logger.Debugf(ctx, "matching prefix=[%s] %s", prefix, basePrefix)
					relativePath = strings.TrimPrefix(prefix, basePrefix)
				}
				// Remove leading slash if it exists
				relativePath = strings.TrimPrefix(relativePath, "/")
				logger.Debugf(ctx, "Extracting file from %s, using relative path %s", absPath, relativePath)

				// List may return items as public http(s) URLs even when the blob lives in
				// cloud storage (e.g. stow reports S3 items as https://s3-<region>.amazonaws.com/...).
				// Fetching those with a plain HTTP client is unauthenticated and fails on private
				// buckets, so read the item back through the store using the blob's own scheme.
				// Only blobs whose URI is itself http(s) are fetched over HTTP.
				var reader io.ReadCloser
				if scheme == "http" || scheme == "https" {
					reader, err = DownloadFileFromHTTP(ctx, ref)
				} else {
					itemRef := ref
					if strings.HasPrefix(absPath, "http") {
						itemRef = storage.DataReference(strings.TrimSuffix(blobRef.String(), "/") + "/" + relativePath)
					}
					reader, err = DownloadFileFromStorage(ctx, itemRef, d.store)
				}
				if err != nil {
					logger.Errorf(ctx, "Failed to download from ref [%s]: %s", ref, err)
					return
				}
				defer func() {
					err := reader.Close()
					if err != nil {
						logger.Errorf(ctx, "failed to close Blob read stream @ref [%s].\n"+
							"Error: %s", ref, err)
					}
					mu.Lock()
					readerCloseSuccessCount++
					mu.Unlock()
				}()

				newPath := filepath.Join(toPath, relativePath)
				dir := filepath.Dir(newPath)

				mu.Lock()
				// os.MkdirAll creates the specified directory structure if it doesn’t already exist
				// 0777: the directory can be read and written by anyone
				err = os.MkdirAll(dir, 0777)
				mu.Unlock()
				if err != nil {
					logger.Errorf(ctx, "failed to make dir at path [%s]", dir)
					return
				}

				writer, err := os.Create(newPath)
				if err != nil {
					logger.Errorf(ctx, "failed to open file at path [%s]", newPath)
					return
				}
				defer func() {
					err := writer.Close()
					if err != nil {
						logger.Errorf(ctx, "failed to close File write stream.\n"+
							"Error: [%s]", err)
					}
					mu.Lock()
					writerCloseSuccessCount++
					mu.Unlock()
				}()

				_, err = io.Copy(writer, reader)
				if err != nil {
					logger.Errorf(ctx, "failed to write remote data to local filesystem")
					return
				}
				mu.Lock()
				downloadSuccess++
				mu.Unlock()
			}()
		}
		// Go routines are synchronized with a WaitGroup to prevent goroutine leaks.
		wg.Wait()
		if downloadSuccess != itemCount || readerCloseSuccessCount != itemCount || writerCloseSuccessCount != itemCount {
			return nil, errors.Errorf(
				"Failed to copy %d out of %d remote files from [%s] to local [%s].\n"+
					"Failed to close %d readers\n"+
					"Failed to close %d writers.",
				itemCount-downloadSuccess, itemCount, blobRef, toPath, itemCount-readerCloseSuccessCount, itemCount-writerCloseSuccessCount,
			)
		}
		logger.Infof(ctx, "successfully copied %d remote files from [%s] to local [%s]", downloadSuccess, blobRef, toPath)
		return toPath, nil
	} else if blob.GetMetadata().GetType().GetDimensionality() == core.BlobType_SINGLE {
		// reader should be declared here (avoid being shared across all goroutines)
		var reader io.ReadCloser
		if scheme == "http" || scheme == "https" {
			reader, err = DownloadFileFromHTTP(ctx, blobRef)
		} else {
			reader, err = DownloadFileFromStorage(ctx, blobRef, d.store)
		}
		if err != nil {
			logger.Errorf(ctx, "Failed to download from ref [%s]", blobRef)
			return nil, err
		}
		defer func() {
			err := reader.Close()
			if err != nil {
				logger.Errorf(ctx, "failed to close Blob read stream @ref [%s]. Error: %s", blobRef, err)
			}
		}()

		writer, err := os.Create(toPath)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to open file at path %s", toPath)
		}
		defer func() {
			err := writer.Close()
			if err != nil {
				logger.Errorf(ctx, "failed to close File write stream. Error: %s", err)
			}
		}()
		v, err := io.Copy(writer, reader)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to write remote data to local filesystem")
		}
		logger.Infof(ctx, "Successfully copied [%d] bytes remote data from [%s] to local [%s]", v, blobRef, toPath)
		return toPath, nil
	}

	return nil, errors.Errorf("unexpected Blob type encountered")
}

func (d Downloader) handleSchema(ctx context.Context, schema *core.Schema, toFilePath string) (interface{}, error) {
	return d.handleBlob(ctx, &core.Blob{Uri: schema.GetUri(), Metadata: &core.BlobMetadata{Type: &core.BlobType{Dimensionality: core.BlobType_MULTIPART}}}, toFilePath)
}

func (d Downloader) handleBinary(_ context.Context, b *core.Binary, toFilePath string, writeToFile bool) (interface{}, error) {
	// maybe we should return a map
	v := b.GetValue()
	if writeToFile {
		return v, os.WriteFile(toFilePath, v, os.ModePerm) // #nosec G306
	}
	return v, nil
}

func (d Downloader) handleError(_ context.Context, b *core.Error, toFilePath string, writeToFile bool) (interface{}, error) {
	// maybe we should return a map
	if writeToFile {
		return b.GetMessage(), os.WriteFile(toFilePath, []byte(b.GetMessage()), os.ModePerm) // #nosec G306
	}
	return b.GetMessage(), nil
}

func (d Downloader) handleGeneric(ctx context.Context, b *structpb.Struct, toFilePath string, writeToFile bool) (interface{}, error) {
	if writeToFile && b != nil {
		m := jsonpb.Marshaler{}
		writer, err := os.Create(toFilePath)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to open file at path %s", toFilePath)
		}
		defer func() {
			err := writer.Close()
			if err != nil {
				logger.Errorf(ctx, "failed to close File write stream. Error: %s", err)
			}
		}()
		return b, m.Marshal(writer, b)
	}
	return b, nil
}

// Returns the primitive value in Golang native format and if the filePath is not empty, then writes the value to the given file path.
func (d Downloader) handlePrimitive(primitive *core.Primitive, toFilePath string, writeToFile bool) (interface{}, error) {

	var toByteArray func() ([]byte, error)
	var v interface{}
	var err error

	switch primitive.GetValue().(type) {
	case *core.Primitive_StringValue:
		v = primitive.GetStringValue()
		toByteArray = func() ([]byte, error) {
			return []byte(primitive.GetStringValue()), nil
		}
	case *core.Primitive_Boolean:
		v = primitive.GetBoolean()
		toByteArray = func() ([]byte, error) {
			return []byte(strconv.FormatBool(primitive.GetBoolean())), nil
		}
	case *core.Primitive_Integer:
		v = primitive.GetInteger()
		toByteArray = func() ([]byte, error) {
			return []byte(strconv.FormatInt(primitive.GetInteger(), 10)), nil
		}
	case *core.Primitive_FloatValue:
		v = primitive.GetFloatValue()
		toByteArray = func() ([]byte, error) {
			return []byte(strconv.FormatFloat(primitive.GetFloatValue(), 'f', -1, 64)), nil
		}
	case *core.Primitive_Datetime:
		v = primitive.GetDatetime().AsTime()
		if err != nil {
			return nil, err
		}
		toByteArray = func() ([]byte, error) {
			return []byte(primitive.GetDatetime().AsTime().Format(time.RFC3339Nano)), nil
		}
	case *core.Primitive_Duration:
		v = primitive.GetDuration().AsDuration()
		if err != nil {
			return nil, err
		}
		toByteArray = func() ([]byte, error) {
			return []byte(primitive.GetDuration().AsDuration().String()), nil
		}
	default:
		v = nil
		toByteArray = func() ([]byte, error) {
			return []byte("null"), nil
		}
	}
	if writeToFile {
		b, err := toByteArray()
		if err != nil {
			return nil, err
		}
		return v, os.WriteFile(toFilePath, b, os.ModePerm) // #nosec G306
	}
	return v, nil
}

func (d Downloader) handleScalar(ctx context.Context, scalar *core.Scalar, toFilePath string, writeToFile bool) (interface{}, *core.Scalar, error) {
	switch scalar.GetValue().(type) {
	case *core.Scalar_Primitive:
		p := scalar.GetPrimitive()
		i, err := d.handlePrimitive(p, toFilePath, writeToFile)
		return i, scalar, err
	case *core.Scalar_Blob:
		b := scalar.GetBlob()
		i, err := d.handleBlob(ctx, b, toFilePath)
		return i, &core.Scalar{Value: &core.Scalar_Blob{Blob: &core.Blob{Metadata: b.GetMetadata(), Uri: toFilePath}}}, err
	case *core.Scalar_Schema:
		b := scalar.GetSchema()
		i, err := d.handleSchema(ctx, b, toFilePath)
		return i, &core.Scalar{Value: &core.Scalar_Schema{Schema: &core.Schema{Type: b.GetType(), Uri: toFilePath}}}, err
	case *core.Scalar_Binary:
		b := scalar.GetBinary()
		i, err := d.handleBinary(ctx, b, toFilePath, writeToFile)
		return i, scalar, err
	case *core.Scalar_Error:
		b := scalar.GetError()
		i, err := d.handleError(ctx, b, toFilePath, writeToFile)
		return i, scalar, err
	case *core.Scalar_Generic:
		b := scalar.GetGeneric()
		i, err := d.handleGeneric(ctx, b, toFilePath, writeToFile)
		return i, scalar, err
	case *core.Scalar_Union:
		b := scalar.GetUnion()
		i, lit, err := d.handleLiteral(ctx, b.GetValue(), toFilePath, writeToFile)
		return i, &core.Scalar{Value: &core.Scalar_Union{Union: &core.Union{Type: b.GetType(), Value: lit}}}, err
	case *core.Scalar_NoneType:
		if writeToFile {
			return nil, scalar, os.WriteFile(toFilePath, []byte("null"), os.ModePerm) // #nosec G306
		}
		return nil, scalar, nil
	default:
		return nil, nil, fmt.Errorf("unsupported scalar type [%v]", reflect.TypeOf(scalar.GetValue()))
	}
}

func (d Downloader) handleLiteral(ctx context.Context, lit *core.Literal, filePath string, writeToFile bool) (interface{}, *core.Literal, error) {
	switch lit.GetValue().(type) {
	case *core.Literal_Scalar:
		v, s, err := d.handleScalar(ctx, lit.GetScalar(), filePath, writeToFile)
		if err != nil {
			return nil, nil, err
		}
		return v, &core.Literal{Value: &core.Literal_Scalar{
			Scalar: s,
		}}, nil
	case *core.Literal_Collection:
		err := os.MkdirAll(filePath, os.ModePerm)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "failed to create directory [%s]", filePath)
		}
		v, c2, err := d.handleCollection(ctx, lit.GetCollection(), filePath, writeToFile)
		if err != nil {
			return nil, nil, err
		}
		return v, &core.Literal{Value: &core.Literal_Collection{
			Collection: c2,
		}}, nil
	case *core.Literal_Map:
		err := os.MkdirAll(filePath, os.ModePerm)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "failed to create directory [%s]", filePath)
		}
		v, m, err := d.RecursiveDownload(ctx, lit.GetMap(), filePath, writeToFile)
		if err != nil {
			return nil, nil, err
		}
		return v, &core.Literal{Value: &core.Literal_Map{
			Map: m,
		}}, nil
	default:
		return nil, nil, fmt.Errorf("unsupported literal type [%v]", reflect.TypeOf(lit.GetValue()))
	}
}

// singleBlob returns the Blob of a single-dimensional Blob literal, or nil if
// the literal is not a single Blob. A union literal (e.g. an Optional[File]
// input that is set) is unwrapped to its value, so it stages like a plain File.
func singleBlob(lit *core.Literal) *core.Blob {
	if u := lit.GetScalar().GetUnion(); u != nil {
		return singleBlob(u.GetValue())
	}
	b := lit.GetScalar().GetBlob()
	if b == nil || b.GetMetadata().GetType().GetDimensionality() != core.BlobType_SINGLE {
		return nil
	}
	return b
}

// Collection should be stored as a top level list file and may have accompanying files?
func (d Downloader) handleCollection(ctx context.Context, c *core.LiteralCollection, dir string, writePrimitiveToFile bool) ([]interface{}, *core.LiteralCollection, error) {
	if c == nil || len(c.GetLiterals()) == 0 {
		return []interface{}{}, c, nil
	}
	var collection []interface{}
	litCollection := &core.LiteralCollection{}
	// Under NAMED_DIR, list[File] elements keep their ORIGINAL basename (the blob
	// URI basename, which the SDK preserves on upload) so names round-trip
	// end-to-end (e.g. sample0.fastq.gz, not 0.gz). seen tracks basenames so a
	// collision (two inputs sharing a name) falls back to an index-prefixed name
	// rather than clobbering. DIRECT keeps the bare index, unchanged.
	seen := make(map[string]bool)
	for i, lit := range c.GetLiterals() {
		name := strconv.Itoa(i)
		if d.layout == core.DataLoadingConfig_NAMED_DIR {
			if b := singleBlob(lit); b != nil {
				base := path.Base(b.GetUri())
				if base == "" || base == "." || base == "/" || seen[base] {
					base = strconv.Itoa(i) + "_" + base
				}
				seen[base] = true
				name = base
			}
		}
		filePath := path.Join(dir, name)
		v, lit, err := d.handleLiteral(ctx, lit, filePath, writePrimitiveToFile)
		if err != nil {
			return nil, nil, err
		}
		collection = append(collection, v)
		litCollection.Literals = append(litCollection.Literals, lit)
	}
	return collection, litCollection, nil
}

type downloadedResult struct {
	lit *core.Literal
	v   interface{}
}

func (d Downloader) RecursiveDownload(ctx context.Context, inputs *core.LiteralMap, dir string, writePrimitiveToFile bool) (VarMap, *core.LiteralMap, error) {
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if inputs == nil || len(inputs.GetLiterals()) == 0 {
		return VarMap{}, nil, nil
	}
	f := make(FutureMap, len(inputs.GetLiterals()))
	for variable, literal := range inputs.GetLiterals() {
		if literal.GetOffloadedMetadata() != nil {
			offloadedMetadataURI := literal.GetOffloadedMetadata().GetUri()
			// literal will be overwritten with the contents of the offloaded data which contains the actual large literal.
			if err := d.store.ReadProtobuf(ctx, storage.DataReference(offloadedMetadataURI), literal); err != nil {
				errString := fmt.Sprintf("Failed to  read the object at location [%s] with error [%s]", offloadedMetadataURI, err)
				logger.Error(ctx, errString)
				return nil, nil, fmt.Errorf("%s", errString)
			}
			logger.Infof(ctx, "read object at location [%s]", offloadedMetadataURI)
		}
		varPath := path.Join(dir, variable)
		lit := literal
		f[variable] = futures.NewAsyncFuture(childCtx, func(ctx2 context.Context) (interface{}, error) {
			fp := varPath
			// Under NAMED_DIR, a single File is placed inside a per-input
			// directory under its original basename (preserving the extension),
			// mirroring list[File] so a glob over <var>/ finds it.
			if d.layout == core.DataLoadingConfig_NAMED_DIR {
				if b := singleBlob(lit); b != nil {
					if err := os.MkdirAll(varPath, os.ModePerm); err != nil {
						return nil, errors.Wrapf(err, "failed to create input dir [%s]", varPath)
					}
					fp = path.Join(varPath, path.Base(b.GetUri()))
				}
			}
			v, lit, err := d.handleLiteral(ctx2, lit, fp, writePrimitiveToFile)
			if err != nil {
				return nil, err
			}
			return downloadedResult{lit: lit, v: v}, nil
		})
	}

	m := &core.LiteralMap{
		Literals: make(map[string]*core.Literal),
	}
	vmap := make(VarMap, len(f))
	for variable, future := range f {
		logger.Infof(ctx, "Waiting for [%s] to be persisted", variable)
		v, err := future.Get(childCtx)
		if err != nil {
			logger.Errorf(ctx, "Failed to persist [%s], err %s", variable, err)
			if err == futures.ErrAsyncFutureCanceled {
				logger.Errorf(ctx, "Future was canceled, possibly Timeout!")
			}
			return nil, nil, errors.Wrapf(err, "variable [%s] download/store failed", variable)
		}
		dr := v.(downloadedResult)
		vmap[variable] = dr.v
		m.Literals[variable] = dr.lit
		logger.Infof(ctx, "Completed persisting [%s]", variable)
	}

	return vmap, m, nil
}

func (d Downloader) DownloadInputs(ctx context.Context, inputRef storage.DataReference, outputDir string) error {
	logger.Infof(ctx, "Downloading inputs from [%s]", inputRef)
	defer logger.Infof(ctx, "Exited downloading inputs from [%s]", inputRef)
	if err := os.MkdirAll(outputDir, os.ModePerm); err != nil {
		logger.Errorf(ctx, "Failed to create output directories, err: %s", err)
		return err
	}
	inputs := &core.LiteralMap{}
	err := d.store.ReadProtobuf(ctx, inputRef, inputs)
	if err != nil {
		logger.Errorf(ctx, "Failed to download inputs from [%s], err [%s]", inputRef, err)
		return errors.Wrapf(err, "failed to download input metadata message from remote store")
	}
	varMap, lMap, err := d.RecursiveDownload(ctx, inputs, outputDir, true)
	if err != nil {
		return errors.Wrapf(err, "failed to download input variable from remote store")
	}

	// We will always write the protobuf
	b, err := proto.Marshal(lMap)
	if err != nil {
		return err
	}
	// #nosec G306
	if err := os.WriteFile(path.Join(outputDir, "inputs.pb"), b, os.ModePerm); err != nil {
		return err
	}

	if d.format == core.DataLoadingConfig_JSON {
		m, err := json.Marshal(varMap)
		if err != nil {
			return errors.Wrapf(err, "failed to marshal out inputs")
		}
		return os.WriteFile(path.Join(outputDir, "inputs.json"), m, os.ModePerm) // #nosec G306
	}
	if d.format == core.DataLoadingConfig_YAML {
		m, err := yaml.Marshal(varMap)
		if err != nil {
			return errors.Wrapf(err, "failed to marshal out inputs")
		}
		return os.WriteFile(path.Join(outputDir, "inputs.yaml"), m, os.ModePerm) // #nosec G306
	}
	return nil
}

func NewDownloader(_ context.Context, store *storage.DataStore, format core.DataLoadingConfig_LiteralMapFormat, mode core.IOStrategy_DownloadMode, layout core.DataLoadingConfig_FileInputLayout) Downloader {
	return Downloader{
		format: format,
		store:  store,
		mode:   mode,
		layout: layout,
	}
}
