package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	flytemetrics "github.com/flyteorg/flyte/v2/flytestdlib/metrics"
)

func TestDataReference_New(t *testing.T) {
	scheme := "s3"
	container := "container"
	key := "path/to/file"
	dataReference := NewDataReference(scheme, container, key)
	assert.Equal(t, DataReference("s3://container/path/to/file"), dataReference)
}

func TestDataReference_Split(t *testing.T) {
	t.Run("S3 URL", func(t *testing.T) {
		input := DataReference("s3://container/path/to/file")
		scheme, container, key, err := input.Split()

		assert.NoError(t, err)
		assert.Equal(t, "s3", scheme)
		assert.Equal(t, "container", container)
		assert.Equal(t, "path/to/file", key)
	})

	t.Run("Azure ADLS Gen2 URL with storage account", func(t *testing.T) {
		input := DataReference("abfs://mycontainer@mystorageaccount.dfs.core.windows.net/path/to/file")
		scheme, container, key, err := input.Split()

		assert.NoError(t, err)
		assert.Equal(t, "abfs", scheme)
		assert.Equal(t, "mycontainer", container)
		assert.Equal(t, "path/to/file", key)
	})

	t.Run("Azure ADLS Gen2 URL without path", func(t *testing.T) {
		input := DataReference("abfs://mycontainer@mystorageaccount.dfs.core.windows.net")
		scheme, container, key, err := input.Split()

		assert.NoError(t, err)
		assert.Equal(t, "abfs", scheme)
		assert.Equal(t, "mycontainer", container)
		assert.Equal(t, "", key)
	})

	t.Run("GCS URL", func(t *testing.T) {
		input := DataReference("gs://bucket/path/to/object")
		scheme, container, key, err := input.Split()

		assert.NoError(t, err)
		assert.Equal(t, "gs", scheme)
		assert.Equal(t, "bucket", container)
		assert.Equal(t, "path/to/object", key)
	})

	t.Run("Azure ADLS Gen2 URL with abfss scheme", func(t *testing.T) {
		input := DataReference("abfss://mycontainer@mystorageaccount.dfs.core.windows.net/path/to/file")
		scheme, container, key, err := input.Split()

		assert.NoError(t, err)
		assert.Equal(t, "abfss", scheme)
		assert.Equal(t, "mycontainer", container)
		assert.Equal(t, "path/to/file", key)
	})

	t.Run("S3 URL with userinfo keeps host as container", func(t *testing.T) {
		input := DataReference("s3://accessKey:secret@bucket/path/to/file")
		scheme, container, key, err := input.Split()

		assert.NoError(t, err)
		assert.Equal(t, "s3", scheme)
		assert.Equal(t, "bucket", container)
		assert.Equal(t, "path/to/file", key)
	})
}

func ExampleNewDataStore() {
	testScope := flytemetrics.NewTestScope()
	ctx := context.Background()
	fmt.Println("Creating in memory data store.")
	store, err := NewDataStore(&Config{
		Type: TypeMemory,
	}, testScope.NewSubScope("exp_new"))

	if err != nil {
		fmt.Printf("Failed to create data store. Error: %v", err)
	}

	ref, err := store.ConstructReference(ctx, DataReference("root"), "subkey", "subkey2")
	if err != nil {
		fmt.Printf("Failed to construct data reference. Error: %v", err)
	}

	fmt.Printf("Constructed data reference [%v] and writing data to it.\n", ref)

	dataToStore := "hello world"
	err = store.WriteRaw(ctx, ref, int64(len(dataToStore)), Options{}, strings.NewReader(dataToStore))
	if err != nil {
		fmt.Printf("Failed to write data. Error: %v", err)
	}

	// Output:
	// Creating in memory data store.
	// Constructed data reference [/root/subkey/subkey2] and writing data to it.
}
